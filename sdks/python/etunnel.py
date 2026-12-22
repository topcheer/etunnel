"""etunnel SDK for Python (uses the `websocket-client` package).

Buffer-based protocol client: request/response bodies are buffered per stream
(WebSocket upgrades are not forwarded — use the Go SDK for those).

    from etunnel import connect
    t = connect("wss://t.etun.uk/tunnel", 3000)
    print(t["url"])
"""

from __future__ import annotations

import json
import os
import random
import signal
import struct
import sys
import threading
import time
import urllib.request
import urllib.error
from typing import Any, Optional

import websocket  # pip install websocket-client

# Package version - kept identical to pyproject.toml by the release stamp
# chain (scripts/bump-release.py), so hello.client never drifts from the
# published package version (#419).
__version__ = "1.7.56"

MAXP = 32768

# #243 M2: Go-parity resource limits (sdk/stream.go: maxClientStreams=256,
# SetReadLimit(128KiB)). A hostile or buggy server must not be able to OOM
# the client: refuse streams over the cap with an RST, RST a stream whose
# buffered request body passes MAX_STREAM_BODY, drop the socket on a message
# above the read limit.
MAX_STREAMS = 256
MAX_STREAM_BODY = 16 * 1024 * 1024
MAX_WS_MSG = 128 * 1024
# #243 M3: client-side keepalive (Go pingLoop parity) - ping every 30s and
# drop the tunnel when neither pongs nor traffic arrive for 150s; without it
# a NAT blackhole keeps the client believing the tunnel is alive.
PING_INTERVAL = 30.0
PING_DEADLINE = 150.0

# Edge liveness probe (PROTOCOL.md §3a, Go sdk/edge.go parity): ping/pong only
# proves the control socket is alive; the public hostname can stop routing while
# the socket stays up. The SDK probes its own URL periodically and makes the
# result observable (tunnel["edge_state"], on_log), closing the tunnel only when
# the edge itself says it no longer knows the hostname (a reconnect re-lands it).
EDGE_HEALTH_PATH = "/.well-known/etunnel-health"
# EDGE_HEADER marks a genuine edge answer (200 or 404). Anything without it - a
# captive portal, a transparent proxy's error page - is "unreachable", not "lost".
EDGE_HEADER = "X-Etunnel-Edge"
EDGE_PROBE_INTERVAL = 60.0      # opts["edge_probe_interval"] in SECONDS, 0 = this
EDGE_PROBE_TIMEOUT = 10.0       # bounds one probe request
EDGE_PROBE_FIRST_DELAY = 3.0    # caps the wait before the very first probe: min(interval, this)
EDGE_PROBE_FAIL_LOG_EVERY = 300.0  # "edge still unreachable" cadence after the transition line
EDGE_LOST_THRESHOLD = 2         # consecutive marked 404s that close the tunnel


def _opt(opts: dict, *names: str, default=None):
    """First present option among names (snake_case, then camelCase alias)."""
    for n in names:
        if n in opts and opts[n] is not None:
            return opts[n]
    return default


def _edge_interval(opts: dict) -> float:
    """opts["edge_probe_interval"] (alias edgeProbeInterval) in seconds.
    0 / absent = EDGE_PROBE_INTERVAL, negative = disabled."""
    v = _opt(opts, "edge_probe_interval", "edgeProbeInterval")
    try:
        v = float(v) if v is not None else 0.0
    except (TypeError, ValueError):
        return 0.0
    if v != v:  # NaN
        return 0.0
    return v


class Tunnel(dict):
    """The dict connect() returns (url, hostname, close, ...) plus the live
    edge probe state: ``tunnel.edge_state`` / ``tunnel["edge_state"]`` is the
    string 'unknown' | 'ok' | 'unreachable' at the time of the read."""

    def __init__(self, fields: dict, state: dict):
        super().__init__(fields)
        self._state = state

    @property
    def edge_state(self) -> str:
        return self._state["edge_state"]

    def __missing__(self, key):
        if key == "edge_state":
            return self._state["edge_state"]
        raise KeyError(key)

HOP = {
    "connection", "proxy-connection", "keep-alive", "proxy-authenticate",
    "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade",
}

KIND_DATA, KIND_FIN, KIND_RST = 0x01, 0x02, 0x03

# Themed 502 page shown when the local app is down (same HTML as the other SDKs).
_ERR_PAGE_A = """<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>502 - local app down</title>
<style>
:root{--bg:#0b0e14;--panel:#0d1117;--line:#21262d;--fg:#e6edf3;--dim:#8b949e;--green:#3fb950}
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:var(--bg);color:var(--fg);
display:flex;min-height:100vh;align-items:center;justify-content:center;line-height:1.6}
main{max-width:600px;padding:2.5rem 1.5rem;width:100%}
.badge{display:inline-block;border:1px solid rgba(248,81,73,.4);color:#f85149;border-radius:99px;
padding:.2rem .8rem;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;margin-bottom:1.1rem}
h1{font-size:1.6rem;letter-spacing:-.01em;margin-bottom:.4rem}
h1 .g{color:var(--green)}
p{color:var(--dim);font-size:.9rem;margin-bottom:1.4rem}
.panel{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:1.1rem 1.3rem;margin-bottom:1.1rem}
.panel .k{color:var(--dim);font-size:.72rem;text-transform:uppercase;letter-spacing:.08em;margin-bottom:.3rem}
.panel .v{font-size:.9rem;word-break:break-all}
.err{color:#f85149}
.tip{border-left:3px solid var(--green);padding:.8rem 1rem;margin-top:1.2rem;font-size:.82rem;color:var(--dim)}
.tip b{color:var(--fg)}
footer{margin-top:2rem;font-size:.75rem;color:var(--dim)}
footer a{color:#58a6ff;text-decoration:none}
.pulse{display:inline-block;width:.55em;height:.55em;border-radius:50%;background:var(--green);
margin-right:.5em;animation:p 1.2s ease-in-out infinite}
@keyframes p{0%,100%{opacity:1}50%{opacity:.25}}
@media(prefers-reduced-motion:reduce){.pulse{animation:none}}
</style></head><body><main>
<span class="badge">502 local app down</span>
<h1>tunnel up, <span class="g">local app</span> is not</h1>
<p>The tunnel connection is alive, but nothing answered when we knocked.</p>
<div class="panel">
<div class="k">error</div><div class="v err">"""

_ERR_PAGE_B = """</div>
</div>
<div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href="https://etun.uk">etunnel</a></footer>
</main></body></html>"""


def _local_error_page(msg: object) -> str:
    esc = str(msg).replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
    return _ERR_PAGE_A + esc + _ERR_PAGE_B


def _frame(kind: int, sid: int, payload: bytes = b"") -> bytes:
    return bytes([kind]) + sid.to_bytes(4, "big") + len(payload).to_bytes(4, "big") + payload


def _parse_frame(buf: bytes):
    kind = buf[0]
    sid = int.from_bytes(buf[1:5], "big")
    n = int.from_bytes(buf[5:9], "big")
    return kind, sid, buf[9:9 + n]



# --- Multi-target local routing (mirrors sdk/route.go semantics) --------
def _normalize_routes(routes):
    """Validate a list of {"prefix","addr","strip"} dicts; returns the
    normalized table sorted longest-prefix-first. Raises ValueError."""
    out, seen = [], set()
    for i, r in enumerate(routes):
        prefix = (r.get("prefix") or "").strip()
        addr = (r.get("addr") or "").strip()
        if not prefix:
            raise ValueError(f'etunnel: route[{i}]: PathPrefix is required (use "/" for the fallback route)')
        if not addr:
            raise ValueError(f"etunnel: route[{i}]: Addr is required")
        if not prefix.startswith("/"):
            raise ValueError(f"etunnel: route[{i}]: PathPrefix {prefix!r} must start with '/'")
        while len(prefix) > 1 and prefix.endswith("/"):
            prefix = prefix[:-1]
        if prefix in seen:
            raise ValueError(f'etunnel: route[{i}]: duplicate PathPrefix "{prefix}"')
        seen.add(prefix)
        out.append({"prefix": prefix, "addr": addr, "strip": bool(r.get("strip"))})
    out.sort(key=lambda r: len(r["prefix"]), reverse=True)
    return out


def _route_for(routes, path_and_query):
    """Resolve "path?query" -> (addr, path) or None. Query is preserved
    byte-for-byte; stripping touches only the path part."""
    qi = path_and_query.find("?")
    path = path_and_query if qi < 0 else path_and_query[:qi]
    query = "" if qi < 0 else path_and_query[qi:]
    for r in routes:
        pre = r["prefix"]
        if not (pre == "/" or path == pre or path.startswith(pre + "/")):
            continue
        p = path
        if r["strip"] and pre != "/":
            p = "/" if path == pre else path[len(pre):]
        return r["addr"], p + query
    return None

def _parse_policy(v):
    """policy is a JSON-object string or a dict; the wire carries the object."""
    if isinstance(v, str):
        v = json.loads(v)
    if not isinstance(v, dict):
        raise ValueError("etunnel: policy must be a JSON object")
    return v


def connect(server: str, local, opts: Optional[dict] = None) -> dict:
    """Connect to an etunnel server exposing the local service.

    local: port number or "host:port".
    opts: {token, subdomain, client, on_close, on_log, routes, resume,
           policy, edge_probe_url, edge_probe_interval}.
    Returns a Tunnel dict {url, hostname, subdomain, plan, close, edge_state}:
    edge_state ("unknown" | "ok" | "unreachable") is the last edge probe result
    (tunnel["edge_state"] / tunnel.edge_state - always the current value).
    """
    opts = opts or {}
    routes = _normalize_routes(opts["routes"]) if opts.get("routes") else None
    if local is None and not routes:
        raise ValueError("etunnel: local address is required")
    if isinstance(local, int):
        local = f"127.0.0.1:{local}"
    elif local is not None and ":" not in str(local):
        local = f"127.0.0.1:{local}"
    if local is None:
        local = "127.0.0.1:80"  # unused in routed mode

    # #417-E15 (P0): websocket-client sends an Origin header by default, and
    # the server rejects browser-origin tunnel upgrades with 403 "browser-
    # origin tunnels are not supported; use the SDK". suppress_origin=True
    # omits the header; the SDK identifies itself via hello.client instead.
    ws = websocket.create_connection(server, subprotocols=["etunnel-v1"], timeout=15,
                                     suppress_origin=True)
    ws.send(json.dumps({
        "type": "hello", "proto": 1,
        **({"resume": opts["resume"]} if opts.get("resume") else {}),
        **({"policy": _parse_policy(opts["policy"])} if opts.get("policy") else {}),
        "subdomain": opts.get("subdomain"),
        "token": opts.get("token"),
        "client": opts.get("client", f"etunnel-python/{__version__}"),  # #419: was a stale hardcoded /1.0
        "version": __version__,  # hello.version: lets the server flag client_outdated
    }))

    # #243 M4: a handshake timeout/transport error must not leave a zombie
    # socket behind; #243 M1: malformed text frames are ignored (Go parity).
    try:
        while True:
            try:
                m = json.loads(ws.recv())
            except ValueError:
                continue
            if m.get("type") == "welcome":
                # #322-6: reject newer protocol versions loudly (PROTOCOL.md
                # §3) - decoding v2 traffic as v1 produces silent garbage.
                if m.get("proto", 1) > 1:
                    ws.close()
                    raise RuntimeError(
                        f"etunnel: server speaks protocol v{m['proto']}; update the SDK")
                info = m
                break
            if m.get("type") == "error":
                ws.close()
                raise RuntimeError(f"etunnel: {m.get('code')}: {m.get('message', '')}")
    except Exception:
        ws.close()
        raise

    # The 15s connect timeout above stays on the socket after the handshake
    # (#241): the server pings every 30s, so an idle tunnel always hit the
    # 15s socket timeout first and dropped with "read closed" every 15-45s of
    # quiet. Liveness is the protocol's job (ping/150s server-side), so clear
    # the socket timeout once the welcome exchange is done.
    ws.settimeout(None)

    state = {"closed": False, "edge_state": "unknown"}
    streams: dict[int, dict] = {}
    lock = threading.Lock()
    # MAX_STREAMS bounds unfinished streams; a finished stream's handler also
    # occupies a thread, so a server that sends many Req+FIN pairs must not be
    # able to spawn unbounded handler threads.
    slots = threading.BoundedSemaphore(MAX_STREAMS)
    stop = threading.Event()  # set once the tunnel ends: stops the edge probe loop

    def run_handled(req: dict, body: bytes, sid: int) -> None:
        try:
            handle(req, body, sid)
        finally:
            slots.release()

    def log(msg: str) -> None:
        # Same sink shape as the other SDKs: an on_log callback when given,
        # stderr otherwise (only state transitions are logged, never every probe).
        sink = opts.get("on_log")
        if sink:
            try:
                sink(msg)
            except Exception:  # noqa: BLE001 - a broken sink must not kill the loop
                pass
        else:
            print("etunnel: " + msg, file=sys.stderr, flush=True)

    def handle(req: dict, body: bytes, sid: int) -> None:
        headers = {k: ", ".join(vs) for k, vs in (req.get("headers") or {}).items()
                   if k.lower() not in HOP}
        # Go parity (sdk/stream.go): the local app should see its public host.
        # urllib lets the caller set Host, so the request's Host is the
        # X-Forwarded-Host the server attached (X-Forwarded-Host is kept too).
        xfh = next((v for k, v in headers.items() if k.lower() == "x-forwarded-host"), "")
        if xfh:
            headers = {k: v for k, v in headers.items() if k.lower() != "host"}
            headers["Host"] = xfh
        method = req.get("method", "GET")
        data = body if method not in ("GET", "HEAD") else None
        target, dial_path = local, req.get('path', '/')
        if routes:
            hit = _route_for(routes, dial_path)
            if hit is None:
                ws.send(json.dumps({"type": "res", "streamId": sid, "status": 404,
                                    "headers": {"Content-Type": ["text/plain; charset=utf-8"]}}))
                ws.send(_frame(0x01, sid, b"404 page not found (no route matches this path)\n"))
                ws.send(_frame(0x02, sid, b""))
                return
            target, dial_path = hit
        r = urllib.request.Request(f"http://{target}{dial_path}", data=data,
                                   headers=headers, method=method)
        try:
            with urllib.request.urlopen(r, timeout=60) as resp:
                status = resp.status
                rh: dict[str, list[str]] = {}
                for k, v in resp.getheaders():  # #243 M6: aggregate - a dict comp drops duplicate keys (Set-Cookie)
                    if k.lower() in HOP:
                        continue
                    rh.setdefault(k, []).append(v)
                payload = resp.read()
        except urllib.error.HTTPError as e:
            status = e.code
            rh = {}
            for k, v in e.headers.items():  # #243 M6: items() yields every header line
                if k.lower() in HOP:
                    continue
                rh.setdefault(k, []).append(v)
            payload = e.read()
        except Exception as e:  # noqa: BLE001
            with lock:
                ws.send(json.dumps({"type": "res", "streamId": sid, "status": 502,
                                    "headers": {"Content-Type": ["text/html; charset=utf-8"]}}))
                ws.send_binary(_frame(KIND_DATA, sid, _local_error_page(e).encode()))
                ws.send_binary(_frame(KIND_FIN, sid))
            return
        with lock:
            ws.send(json.dumps({"type": "res", "streamId": sid, "status": status, "headers": rh}))
            for i in range(0, len(payload), MAXP):
                ws.send_binary(_frame(KIND_DATA, sid, payload[i:i + MAXP]))
            ws.send_binary(_frame(KIND_FIN, sid))

    def close(reason: str = "client closed") -> None:
        if state["closed"]:
            return
        state["closed"] = True
        stop.set()
        try:
            with lock:
                ws.send(json.dumps({"type": "bye", "reason": reason}))
        except Exception:
            pass
        # Not ws.close(): websocket-client's close() waits for the peer's close
        # frame under the frame-buffer lock, which the reader thread holds for
        # as long as it blocks in recv() - from any other thread (the edge
        # probe, a supervisor) that deadlocks. Send the WS close frame without
        # waiting, then drop the socket; the reader wakes with a read error.
        try:
            ws.send(struct.pack("!H", 1000), websocket.ABNF.OPCODE_CLOSE)
        except Exception:
            pass
        try:
            ws.shutdown()
        except Exception:
            pass
        if opts.get("on_close"):
            opts["on_close"](reason)

    # --- edge liveness probe (PROTOCOL.md §3a) ------------------------------
    edge_base = str(_opt(opts, "edge_probe_url", "edgeProbeUrl") or "").rstrip("/")
    hostname = info.get("hostname", "")

    def probe_edge():
        """One probe, classified per EDGE_PROBE.md. Returns (state, lost, err);
        lost is True only for a marked 404 from the edge."""
        url = (edge_base or info["url"]) + EDGE_HEALTH_PATH
        req = urllib.request.Request(url, method="GET", headers={
            "Accept": "application/json", "Cache-Control": "no-store",
            "User-Agent": f"etunnel-edge-probe/{__version__}",
        })
        if edge_base:
            # Dial the override, but ask for the tunnel's own hostname: the
            # edge routes (and vouches) by Host, not by IP.
            req.add_header("Host", hostname)
        try:
            # urllib's default opener honours the environment proxies.
            with urllib.request.urlopen(req, timeout=EDGE_PROBE_TIMEOUT) as resp:
                status, marked = resp.status, bool(resp.headers.get(EDGE_HEADER))
        except urllib.error.HTTPError as e:  # 4xx/5xx raise; still an edge answer
            status, marked = e.code, bool(e.headers.get(EDGE_HEADER))
            e.close()
        except Exception as e:  # noqa: BLE001
            return "unreachable", False, f"etunnel: edge probe: {e}"
        if not marked:
            return ("unreachable", False,
                    f"etunnel: edge probe: {hostname} answered {status} without "
                    f"{EDGE_HEADER} (not an etunnel edge)")
        if status == 200:
            return "ok", False, ""
        if status == 404:
            return "unknown", True, f"etunnel: edge probe: {hostname}: edge reports no tunnel for this hostname"
        return "unreachable", False, f"etunnel: edge probe: {hostname}: unexpected status {status}"

    def edge_prober() -> None:
        # Own thread (like the reader and the pinger): a slow probe - up to
        # EDGE_PROBE_TIMEOUT - must never delay a request or a pong.
        interval = _edge_interval(opts) or EDGE_PROBE_INTERVAL
        delay = min(interval, EDGE_PROBE_FIRST_DELAY)
        lost = 0
        last_fail_log = 0.0
        while not stop.is_set():
            if stop.wait(delay):
                return
            delay = interval
            new_state, lost_now, err = probe_edge()
            if stop.is_set():  # torn down while the probe was in flight
                return
            lost = lost + 1 if lost_now else 0
            if new_state != state["edge_state"]:
                state["edge_state"] = new_state
                if new_state == "ok":
                    log(f"edge reachable: {hostname} routes to this tunnel")
                elif new_state == "unreachable":
                    log(f"edge unreachable: {err} (the public URL may not work from this host; tunnel kept)")
                    last_fail_log = time.monotonic()
            elif new_state == "unreachable" and time.monotonic() - last_fail_log >= EDGE_PROBE_FAIL_LOG_EVERY:
                log(f"edge still unreachable: {err}")
                last_fail_log = time.monotonic()
            if lost >= EDGE_LOST_THRESHOLD:
                log(f"edge does not know this tunnel ({lost} consecutive probes): "
                    "closing so a reconnect re-lands it")
                close("edge lost tunnel")
                return

    def reader() -> None:
        try:
            while True:
                m = ws.recv()
                state["last_activity"] = time.monotonic()  # #243 M3
                if isinstance(m, str):
                    if len(m) > MAX_WS_MSG:  # #243 M2: 128KiB read limit
                        close("read limit exceeded")
                        return
                    try:  # #243 M1 + #322-2 converged: unknown control types are ignored; malformed KNOWN frames are fatal server-side (PROTOCOL.md §3) - the client stays alive by skipping
                        msg = json.loads(m)
                    except ValueError:
                        continue
                    t = msg.get("type")
                    if t == "req":
                        sid = msg.get("streamId")
                        # #243 M2: refuse a replayed live id or a stream beyond
                        # the cap (Go registerClientStream parity) with an RST.
                        if sid in streams or len(streams) >= MAX_STREAMS:
                            with lock:
                                ws.send_binary(_frame(KIND_RST, sid))
                            continue
                        streams[sid] = {"req": msg, "body": [], "size": 0}
                    elif t == "ping":
                        with lock:
                            ws.send(json.dumps({"type": "pong", "ts": msg.get("ts", 0)}))
                    elif t == "pong":
                        state["last_pong"] = time.monotonic()  # #243 M3
                    elif t == "bye":
                        # Server-initiated bye: fire once with the server's
                        # reason - unless close() already ended the tunnel and
                        # fired the user callback with the caller's reason.
                        # #419: the server answers our bye with its own bye
                        # (reason = its session-close cause, e.g. "read
                        # closed"), and this branch used to fire on_close a
                        # SECOND time -> ['read closed', 'my reason'].
                        already = state["closed"]
                        state["closed"] = True
                        stop.set()
                        if opts.get("on_close") and not already:
                            opts["on_close"](msg.get("reason", ""))
                        ws.close()
                        return
                else:
                    if len(m) > MAX_WS_MSG:  # #243 M2: 128KiB read limit
                        close("read limit exceeded")
                        return
                    kind, sid, payload = _parse_frame(m)
                    st = streams.get(sid)
                    if not st:
                        continue
                    if kind == KIND_DATA:
                        # #243 M2: bound the buffered request body; over the
                        # limit the stream is refused with an RST instead of
                        # buffering the server into our RAM.
                        st["size"] += len(payload)
                        if st["size"] > MAX_STREAM_BODY:
                            streams.pop(sid, None)
                            with lock:
                                ws.send_binary(_frame(KIND_RST, sid))
                            continue
                        st["body"].append(payload)
                    elif kind == KIND_FIN:
                        streams.pop(sid, None)
                        body = b"".join(st["body"])
                        if slots.acquire(blocking=False):
                            threading.Thread(target=run_handled,
                                             args=(st["req"], body, sid), daemon=True).start()
                        else:
                            # At the concurrency cap: refuse this stream instead
                            # of growing the thread pool without bound.
                            with lock:
                                ws.send_binary(_frame(KIND_RST, sid))
                    elif kind == KIND_RST:
                        streams.pop(sid, None)
        except Exception:
            # #267: close() (or a server bye) may already have ended the
            # tunnel and fired the user callback with the real reason; this
            # except branch must not double-fire with a contradicting
            # "read closed" (supervisors would double-spawn reconnects).
            if state["closed"]:
                return
            state["closed"] = True
            stop.set()
            if opts.get("on_close"):
                opts["on_close"]("read closed")

    def pinger() -> None:
        # #243 M3: keepalive loop - ping every 30s; when neither a pong nor
        # any traffic has been seen for 150s the tunnel is dead (NAT
        # blackhole) and the socket is torn down so the supervisor reconnects.
        while not state["closed"]:
            time.sleep(PING_INTERVAL)
            if state["closed"]:
                return
            try:
                with lock:
                    ws.send(json.dumps({"type": "ping", "ts": int(time.time())}))
            except Exception:
                return
            now = time.monotonic()
            if (now - state["last_pong"] > PING_DEADLINE
                    and now - state["last_activity"] > PING_DEADLINE):
                close("ping timeout")
                return

    state["last_pong"] = time.monotonic()
    state["last_activity"] = time.monotonic()
    threading.Thread(target=reader, daemon=True).start()
    threading.Thread(target=pinger, daemon=True).start()
    if _edge_interval(opts) >= 0:  # negative edge_probe_interval disables the probe
        threading.Thread(target=edge_prober, daemon=True).start()

    return Tunnel({
        "url": info["url"],
        "hostname": info["hostname"],
        "subdomain": info["subdomain"],
        "resumeToken": info.get("resumeToken", ""),
        "plan": info.get("plan", ""),
        "close": close,
    }, state)


def _main() -> None:
    server = os.environ.get("ETUNNEL_SERVER", "wss://t.etun.uk/tunnel")
    local = os.environ.get("ETUNNEL_LOCAL") or (sys.argv[1] if len(sys.argv) > 1 else "3000")
    opts = {
        "token": os.environ.get("ETUNNEL_TOKEN"),
        "subdomain": os.environ.get("ETUNNEL_SUBDOMAIN"),
        # Edge liveness probe (PROTOCOL.md §3a): seconds; 0/absent = 60, negative = off.
        "edge_probe_url": os.environ.get("ETUNNEL_EDGE_PROBE_URL"),
        "edge_probe_interval": os.environ.get("ETUNNEL_EDGE_PROBE_INTERVAL"),
    }
    reconnect = os.environ.get("ETUNNEL_RECONNECT", "1") != "0"
    stopped = threading.Event()

    def on_signal(*_args: Any) -> None:
        stopped.set()

    def backoff(attempt: int) -> float:
        # 500ms doubling, capped at 30s, +-20% jitter.
        return min(0.5 * (2 ** attempt), 30.0) * (0.8 + random.random() * 0.4)

    def nap(seconds: float) -> None:
        deadline = time.monotonic() + seconds
        while not stopped.is_set() and time.monotonic() < deadline:
            stopped.wait(0.25)

    signal.signal(signal.SIGINT, on_signal)
    signal.signal(signal.SIGTERM, on_signal)

    attempt = 0
    resume = ""  # server-signed token: reclaim the same subdomain on reconnect
    while not stopped.is_set():
        lost = threading.Event()
        try:
            t = connect(server, local, dict(opts, resume=resume, on_close=lambda _reason: lost.set()))
        except Exception as e:  # noqa: BLE001
            print(f"etunnel: {e}", file=sys.stderr, flush=True)
            if not reconnect:
                sys.exit(1)
        else:
            resume = t.get("resumeToken") or resume
            print("TUNNEL_URL:", t["url"], flush=True)
            attempt = 0
            if not reconnect:
                while not stopped.is_set():
                    stopped.wait(0.5)
                try:
                    t["close"]()
                except Exception:  # noqa: BLE001
                    pass
                return
            while not stopped.is_set() and not lost.wait(0.25):
                pass
            if stopped.is_set():
                try:
                    t["close"]()
                except Exception:  # noqa: BLE001
                    pass
                return
            print("etunnel: connection lost", file=sys.stderr, flush=True)
        delay = backoff(attempt)
        attempt += 1
        if stopped.is_set():
            break
        print(f"etunnel: reconnecting in {delay:.1f}s", file=sys.stderr, flush=True)
        nap(delay)


if __name__ == "__main__":
    _main()


# ---------------------------------------------------------------------------
# CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints).
#
#   creds = etunnel.login("https://t.etun.uk")   # opens the browser
#   # -> {"api_token": ..., "subdomains": [...], "plan": ..., "expires_at": 0}
#
# Binds a random 127.0.0.1 port, asks the server for an auth URL, waits for
# the one-time code on /callback (10-minute budget), exchanges it. Persist
# the result and pass api_token as opts["token"] on future connect() calls.
# ---------------------------------------------------------------------------
def login(server: str, opts: Optional[dict] = None) -> dict:
    import threading
    import urllib.request
    import webbrowser
    from http.server import BaseHTTPRequestHandler, HTTPServer

    o = opts or {}
    timeout = float(o.get("timeout", 10 * 60))
    base = str(server or "").rstrip("/")
    if not base:
        raise ValueError("etunnel: login: server required")

    got = {}

    class _CB(BaseHTTPRequestHandler):
        def log_message(self, *a):  # silence the default stderr chatter
            pass

        def do_GET(self):
            from urllib.parse import urlparse, parse_qs
            u = urlparse(self.path)
            if u.path != "/callback":
                self.send_response(404); self.end_headers(); return
            code = (parse_qs(u.query).get("code") or [""])[0]
            if code:
                got["code"] = code
                self.send_response(200)
                self.send_header("Content-Type", "text/html; charset=utf-8")
                self.end_headers()
                self.wfile.write(b"<p>Authorized. You can close this tab and return to the terminal.</p>")
            else:
                self.send_response(400); self.end_headers()

    srv = HTTPServer(("127.0.0.1", 0), _CB)
    port = srv.server_address[1]
    threading.Thread(target=srv.handle_request, daemon=True).start()  # exactly one callback

    def _post(path, payload):
        req = urllib.request.Request(
            base + path,
            data=json.dumps(payload).encode(),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.loads(r.read().decode())

    try:
        start = _post("/auth/cli/start", {"redirect_uri": "http://127.0.0.1:%d/callback" % port})
    except Exception as e:
        srv.server_close()
        raise RuntimeError("etunnel: login start failed: %s" % e) from e
    if not start.get("auth_url") or not start.get("device_code"):
        srv.server_close()
        raise RuntimeError("etunnel: login: empty start payload")

    open_browser = o.get("open_browser", webbrowser.open)
    try:
        opened = open_browser(start["auth_url"])
    except Exception:
        opened = False
    if not opened:
        sys.stderr.write("etunnel: authorize in your browser: %s\n" % start["auth_url"])

    deadline = time.time() + timeout
    while "code" not in got:
        if time.time() > deadline:
            srv.server_close()
            raise TimeoutError("etunnel: login timed out")
        time.sleep(0.1)
    srv.server_close()

    try:
        creds = _post("/auth/cli/exchange", {"device_code": start["device_code"], "code": got["code"]})
    except Exception as e:
        raise RuntimeError("etunnel: login exchange failed: %s" % e) from e
    if not creds.get("api_token"):
        raise RuntimeError("etunnel: login: no api_token in exchange response")
    return creds
