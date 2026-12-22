#!/usr/bin/env python3
"""Resume-token fixture for the C SDK.

Connection 1: validates the hello JSON, answers a welcome carrying
resumeToken=resume-123, then drops the socket.
Connection 2: requires hello.resume == "resume-123" (the reconnect must replay
the token intact) and prints RESUME ok.

stdout protocol (flushed, one line each):
  WS <port>
  HELLO1 ok|bad
  RESUME ok|bad
"""
import base64
import hashlib
import json
import socket
import struct
import sys
import threading
import time

TOKEN = "resume-123"


def compact(obj):
    return json.dumps(obj, separators=(",", ":")).encode()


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


def handshake(c):
    req = b""
    while b"\r\n\r\n" not in req:
        chunk = c.recv(4096)
        if not chunk:
            return False
        req += chunk
    key = [ln.split(b":", 1)[1].strip() for ln in req.split(b"\r\n")
           if ln.lower().startswith(b"sec-websocket-key")][0]
    accept = base64.b64encode(
        hashlib.sha1(key + b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest()).decode()
    c.sendall(("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n"
               "Connection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n"
               "Sec-WebSocket-Protocol: etunnel-v1\r\n\r\n" % accept).encode())
    return True


def read_hello(c):
    while True:
        op, payload = read_frame(c)
        if op == 0x1:
            return json.loads(payload.decode())
        if op == 0x8:
            raise EOFError("closed before hello")


def serve(conn, n):
    try:
        if not handshake(conn):
            return
        hello = read_hello(conn)
        if n == 1:
            ok = hello.get("type") == "hello" and hello.get("proto") == 1 and hello.get("version")
            print("HELLO1 %s" % ("ok" if ok else "bad"), flush=True)
            send_frame(conn, 0x1, compact({
                "type": "welcome", "url": "http://fake.t.test",
                "hostname": "fake.t.test", "resumeToken": TOKEN,
            }))
            time.sleep(0.3)  # let the welcome flush, then force a reconnect
            return
        ok = hello.get("resume") == TOKEN
        print("RESUME %s" % ("ok" if ok else "bad"), flush=True)
        if ok:
            send_frame(conn, 0x1, compact({
                "type": "welcome", "url": "http://fake.t.test",
                "hostname": "fake.t.test", "resumeToken": TOKEN,
            }))
        time.sleep(3)
    except (EOFError, OSError, ValueError) as e:
        print("ws error: %r" % (e,), file=sys.stderr, flush=True)
    finally:
        try:
            conn.close()
        except OSError:
            pass


def main():
    srv = socket.socket()
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    srv.listen(4)
    print("WS %d" % srv.getsockname()[1], flush=True)
    n = 0
    while n < 2:
        conn, _ = srv.accept()
        n += 1
        threading.Thread(target=serve, args=(conn, n), daemon=True).start()
    time.sleep(4)


main()
