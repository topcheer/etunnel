# Host-header parity fixture (PROTOCOL.md 2 / Go sdk/stream.go): a WebSocket
# "server" that welcomes a tunnel and immediately sends one req carrying
# X-Forwarded-Host: pub.example, plus a recorder backend that logs the Host
# header it saw. Zero dependencies (RFC 6455 handshake by hand).
#
#   python3 host_fixture.py <hosts-file> <ports-file>
#   -> <ports-file>: "<ws-port> <backend-port>"
#   -> <hosts-file>:  one Host header per request the backend received
import base64
import hashlib
import http.server
import json
import os
import socket
import struct
import sys
import threading
import time

HOSTS_FILE = sys.argv[1]
PORTS_FILE = sys.argv[2]


class Recorder(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(HOSTS_FILE, "a") as f:
            f.write(self.headers.get("Host", "") + "\n")
        body = b"host-ok"
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


backend = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Recorder)
threading.Thread(target=backend.serve_forever, daemon=True).start()


def ws_frame(opcode, payload):
    n = len(payload)
    head = bytes([0x80 | opcode])
    if n < 126:
        head += bytes([n])
    elif n < 65536:
        head += bytes([126, n >> 8, n & 0xFF])
    else:
        head += bytes([127]) + struct.pack(">Q", n)
    return head + payload


def handle(conn):
    data = b""
    while b"\r\n\r\n" not in data:
        chunk = conn.recv(4096)
        if not chunk:
            return
        data += chunk
    lines = data.decode("latin1").split("\r\n")
    key = next(l.split(":", 1)[1].strip() for l in lines if l.lower().startswith("sec-websocket-key"))
    accept = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
    conn.sendall((
        "HTTP/1.1 101 Switching Protocols\r\n"
        "Upgrade: websocket\r\n"
        "Connection: Upgrade\r\n"
        f"Sec-WebSocket-Accept: {accept}\r\n"
        "Sec-WebSocket-Protocol: etunnel-v1\r\n\r\n"
    ).encode())
    conn.settimeout(5)
    try:
        conn.recv(65536)  # the client's hello; content is irrelevant here
    except OSError:
        pass
    # The welcome's public URL is the shared fixture's fake name (http://fake.t.test,
    # never resolvable): only its req path matters here, and the SDK's edge probe
    # (3s after welcome) never fires before the test has its answer.
    conn.sendall(ws_frame(1, json.dumps({
        "type": "welcome", "url": "http://fake.t.test", "hostname": "fake.t.test",
        "subdomain": "fake", "resumeToken": "tok",
    }).encode()))
    # FIN frame (0x02) for stream 1 with an empty body, right after the req.
    # req is a control (text) frame; the FIN that follows is a binary stream frame.
    conn.sendall(ws_frame(1, json.dumps({
        "type": "req", "streamId": 1, "method": "GET", "path": "/",
        "headers": {"X-Forwarded-Host": ["pub.example"]},
    }).encode()))
    conn.sendall(ws_frame(2, bytes([0x02, 0, 0, 0, 1, 0, 0, 0, 0])))
    conn.settimeout(None)
    try:
        while conn.recv(65536):  # keep the tunnel up until the client goes away
            pass
    except OSError:
        pass


srv = socket.socket()
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", 0))
srv.listen(8)


def accept_loop():
    while True:
        c, _ = srv.accept()
        threading.Thread(target=handle, args=(c,), daemon=True).start()


threading.Thread(target=accept_loop, daemon=True).start()
with open(PORTS_FILE, "w") as f:
    f.write(f"{srv.getsockname()[1]} {backend.server_port}\n")
while True:
    time.sleep(3600)
