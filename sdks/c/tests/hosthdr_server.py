#!/usr/bin/env python3
"""Host-header parity fixture for the etunnel SDK tests (Go sdk/stream.go
parity: the local app must see its public host as Host).

Runs, in one process:
  * an HTTP backend on 127.0.0.1 that answers every GET with a body of
    "host=<Host header> xfh=<X-Forwarded-Host header or ->"
  * a one-shot etunnel "server": accepts a WebSocket (plain ws://, or TLS when
    a cert/key pair is given), answers hello with a welcome, sends one req
    carrying X-Forwarded-Host: pub.example.test + FIN, reads the client's
    res/DATA/FIN and prints the result.

stdout protocol (flushed, one line each):
  BACKEND <port>
  WS <port>
  HOSTHDR <status> host=<...> xfh=<...>

usage: hosthdr_server.py [cert.pem key.pem]
"""
import base64
import hashlib
import http.server
import json
import socket
import ssl
import struct
import sys
import threading

PUB_HOST = "pub.example.test"


def compact(obj):
    """encoding/json-style compact JSON: the SDKs match "type":"welcome" literally."""
    return json.dumps(obj, separators=(",", ":")).encode()


class Echo(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = ("host=%s xfh=%s cookie=%s auth=%s custom=%s" % (
            self.headers.get("Host", "-"),
            self.headers.get("X-Forwarded-Host", "-"),
            self.headers.get("Cookie", "-"),
            self.headers.get("Authorization", "-"),
            ",".join(self.headers.get_all("X-Custom", []) or ["-"]))).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def recv_exact(c, n):
    buf = b""
    while len(buf) < n:
        chunk = c.recv(n - len(buf))
        if not chunk:
            raise EOFError("eof")
        buf += chunk
    return buf


def read_frame(c):
    b1, b2 = recv_exact(c, 2)
    op = b1 & 0x0F
    masked = b2 & 0x80
    n = b2 & 0x7F
    if n == 126:
        n = struct.unpack(">H", recv_exact(c, 2))[0]
    elif n == 127:
        n = struct.unpack(">Q", recv_exact(c, 8))[0]
    mask = recv_exact(c, 4) if masked else None
    payload = recv_exact(c, n) if n else b""
    if mask:
        payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
    return op, payload


def send_frame(c, op, payload):
    n = len(payload)
    head = bytes([0x80 | op])
    if n < 126:
        head += bytes([n])
    elif n < 65536:
        head += bytes([126]) + struct.pack(">H", n)
    else:
        head += bytes([127]) + struct.pack(">Q", n)
    c.sendall(head + payload)


def serve_ws(conn):
    try:
        req = b""
        while b"\r\n\r\n" not in req:
            chunk = conn.recv(4096)
            if not chunk:
                return
            req += chunk
        key = [ln.split(b":", 1)[1].strip() for ln in req.split(b"\r\n")
               if ln.lower().startswith(b"sec-websocket-key")][0]
        accept = base64.b64encode(
            hashlib.sha1(key + b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest()).decode()
        conn.sendall(("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n"
                      "Connection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n"
                      "Sec-WebSocket-Protocol: etunnel-v1\r\n\r\n" % accept).encode())
        # Every request header must survive into the local request, not just
        # Host/X-Forwarded-Host (the C SDK used to forward only those two).
        try:
            json.loads(read_frame(conn)[1].decode())
            print("HELLO ok", flush=True)
        except (ValueError, UnicodeDecodeError):
            print("HELLO bad", flush=True)
        send_frame(conn, 0x1, compact({"type": "welcome", "url": "http://fake.t.test",
                                          "hostname": "fake.t.test", "resumeToken": "tok"}))
        send_frame(conn, 0x1, compact({"type": "req", "streamId": 7, "method": "GET", "path": "/",
                                       "headers": {"Accept": ["*/*"],
                                                   "X-Forwarded-Host": [PUB_HOST],
                                                   "Cookie": ["a=1; b=2"],
                                                   "Authorization": ["Bearer tok"],
                                                   "X-Custom": ["v1", "v2"]}}))
        send_frame(conn, 0x2, bytes([0x02]) + struct.pack(">II", 7, 0))  # FIN
        status, body = "?", b""
        while True:
            op, payload = read_frame(conn)
            if op == 0x8:
                break
            if op == 0x1:
                try:
                    status = json.loads(payload.decode()).get("status", "?")
                except ValueError:
                    pass
            elif op == 0x2 and len(payload) >= 9:
                kind = payload[0]
                if kind == 0x01:
                    body += payload[9:]
                else:
                    break
        print("HOSTHDR %s %s" % (status, body.decode(errors="replace").strip()), flush=True)
    except (EOFError, OSError, IndexError, ssl.SSLError) as e:
        print("ws error: %r" % (e,), file=sys.stderr, flush=True)
    finally:
        try:
            conn.close()
        except OSError:
            pass


def main():
    cert = sys.argv[1] if len(sys.argv) > 2 else ""
    key = sys.argv[2] if len(sys.argv) > 2 else ""
    httpd = http.server.HTTPServer(("127.0.0.1", 0), Echo)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    print("BACKEND %d" % httpd.server_address[1], flush=True)
    srv = socket.socket()
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    srv.listen(4)
    print("WS %d" % srv.getsockname()[1], flush=True)
    while True:
        conn, _ = srv.accept()
        if cert:
            ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            ctx.load_cert_chain(cert, key)
            conn = ctx.wrap_socket(conn, server_side=True)
        threading.Thread(target=serve_ws, args=(conn,), daemon=True).start()


main()
