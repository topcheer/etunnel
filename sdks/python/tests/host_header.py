#!/usr/bin/env python3
"""host_header.py - X-Forwarded-Host parity with the Go SDK (sdk/stream.go).

The Go SDK sets the local request's Host to the visitor's X-Forwarded-Host so
the local app sees its public host (absolute URLs, Origin checks). This pins
the Python SDK to the same behaviour, through the real connect()/handle() path:
a fake websocket (as test_proto_gate.py does) delivers welcome + one req with
X-Forwarded-Host, a local http.server records what arrived.

  python3 tests/host_header.py        # expect: PASS
"""
import json
import os
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import websocket as _ws  # noqa: E402  (after path insert)

PUBLIC = "pub.example.test"
seen: dict = {}


class Backend(BaseHTTPRequestHandler):
    def log_message(self, *a):  # silence the default stderr chatter
        pass

    def do_GET(self):
        seen["host"] = self.headers.get("Host")
        seen["xfh"] = self.headers.get("X-Forwarded-Host")
        body = b"ok"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


srv = HTTPServer(("127.0.0.1", 0), Backend)
PORT = srv.server_address[1]
threading.Thread(target=srv.serve_forever, daemon=True).start()


def fin_frame(sid: int) -> bytes:
    return bytes([0x02]) + sid.to_bytes(4, "big") + (0).to_bytes(4, "big")


class FakeConn:
    """websocket-client stand-in: welcome + one req on hello, records the relay."""

    def __init__(self, headers: dict):
        self.cv = threading.Condition()
        self.q = []
        self.res_frames: list = []
        self.headers = headers

    def send(self, s, opcode=None):
        if opcode is not None:
            return None  # the WS close frame close() emits
        m = json.loads(s)
        t = m.get("type")
        if t == "hello":
            with self.cv:
                self.q.append(json.dumps({"type": "welcome", "proto": 1, "url": "https://f.t.test",
                                          "hostname": "f.t.test", "subdomain": "f"}))
                self.q.append(json.dumps({"type": "req", "streamId": 1, "method": "GET", "path": "/",
                                          "headers": self.headers}))
                self.q.append(fin_frame(1))
                self.cv.notify_all()
        elif t == "res":
            self.res_frames.append(("res", m))
        elif t == "bye":
            with self.cv:  # the server's bye echo ends the reader thread
                self.q.append(json.dumps({"type": "bye", "reason": "read closed"}))
                self.cv.notify_all()

    def send_binary(self, b):
        self.res_frames.append(("bin", b))

    def recv(self):
        with self.cv:
            while not self.q:
                self.cv.wait()
            m = self.q.pop(0)
        return m  # str text frames, bytes (raw FIN) binary frames - like the real socket

    def settimeout(self, _t):
        return None

    def close(self):
        return None

    def shutdown(self):
        return None


def run_case(name: str, headers: dict, want_host: str) -> bool:
    seen.clear()
    fake = FakeConn(headers)
    _ws.create_connection = lambda *a, **k: fake
    import etunnel  # noqa: E402
    t = etunnel.connect("wss://fake/tunnel", PORT, {"edge_probe_interval": -1})
    deadline = time.time() + 5
    while time.time() < deadline and not any(k == "bin" and b[0] == 0x02 for k, b in fake.res_frames):
        time.sleep(0.02)
    t["close"]()
    res = [m for k, m in fake.res_frames if k == "res"]
    ok = (seen.get("host") == want_host and res and res[0].get("status") == 200)
    detail = f"host={seen.get('host')!r} xfh={seen.get('xfh')!r} res={res}"
    print(("PASS: " if ok else "FAIL: ") + name + ("" if ok else f" [{detail}]"))
    return ok


fails = 0
if not run_case(f"X-Forwarded-Host present -> local backend saw Host == {PUBLIC} (header kept), request relayed",
                {"X-Forwarded-Host": [PUBLIC], "User-Agent": ["host-header-test"]}, PUBLIC):
    fails += 1
if not run_case("no X-Forwarded-Host -> local backend saw the dialled Host (unchanged behaviour)",
                {"User-Agent": ["host-header-test"]}, f"127.0.0.1:{PORT}"):
    fails += 1

print("PASS: host header parity (python): all cases passed" if not fails else f"FAIL: host header parity (python): {fails} case(s) failed")
sys.exit(1 if fails else 0)
