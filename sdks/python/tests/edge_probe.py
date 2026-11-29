#!/usr/bin/env python3
"""edge_probe.py - edge liveness probe (PROTOCOL.md 3a) against the fake edge.

Driven by tests/edge_probe.sh, which starts the wssserver -edge fixture via
sdks/testtools/edge-common.sh and exports EDGE_WS / EDGE_CTRL / EDGE_HITS.
Every case prints PASS/FAIL; the exit code is non-zero on any FAIL.

  sh tests/edge_probe.sh
"""
import os
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

import etunnel  # noqa: E402  (after path insert)

WS = os.environ["EDGE_WS"]
CTRL = os.environ["EDGE_CTRL"]
HITS = os.environ["EDGE_HITS"]
HOSTNAME = "fake.t.test"  # the fixture's welcome hostname
INTERVAL = float(os.environ.get("EDGE_PROBE_INTERVAL", "0.2"))  # seconds
LOST_LOG = "edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it"

fails = 0


def case(name: str, ok: bool, detail: str = "") -> None:
    global fails
    print(("PASS: " if ok else "FAIL: ") + name + ("" if ok or not detail else f" [{detail}]"))
    if not ok:
        fails += 1


def ctrl(**kv) -> None:
    with open(CTRL, "w") as f:
        for k, v in kv.items():
            f.write(f"{k}={v}\n")


def hits() -> int:
    try:
        with open(HITS) as f:
            return sum(1 for _ in f)
    except OSError:
        return 0


def wait_for(pred, timeout: float) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if pred():
            return True
        time.sleep(0.05)
    return pred()


def connect(**extra):
    """Fresh tunnel against the fixture; returns (tunnel, closes, logs)."""
    closes: list = []
    logs: list = []
    opts = {"edge_probe_interval": INTERVAL, "on_close": closes.append, "on_log": logs.append}
    opts.update(extra)
    t = etunnel.connect(WS, 9, opts)  # port 9: nothing dials it, the tunnel just idles
    return t, closes, logs


# 1. default answer (200 + marker): state becomes ok, tunnel still open, hits >= 1
ctrl()
h0 = hits()
t, closes, logs = connect()
ok = wait_for(lambda: t["edge_state"] == "ok", 5)
ok = ok and wait_for(lambda: hits() >= h0 + 1, 2)
case("1. default answer -> edge_state ok, tunnel open, edge_hits >= 1",
     ok and not closes and t.edge_state == "ok",
     f"state={t['edge_state']} closes={closes} hits={hits() - h0}")
case("1b. recovery line 'edge reachable: <hostname> routes to this tunnel' logged",
     f"edge reachable: {HOSTNAME} routes to this tunnel" in logs, str(logs))

# 2. status=404: tunnel closes within 5s with reason exactly 'edge lost tunnel'
ctrl(status=404)
closed = wait_for(lambda: bool(closes), 5)
reason = closes[0] if closes else ""
case("2. marked 404 twice -> tunnel closes with reason 'edge lost tunnel'",
     closed and reason == "edge lost tunnel", f"closes={closes}")
case("2b. 'edge does not know this tunnel (2 consecutive probes)...' logged before closing",
     LOST_LOG in logs, str(logs))
if not closes:
    t["close"]()

# 3. fresh tunnel, mark=0: unreachable after >= 2 hits, tunnel stays open 1s;
#    then mark=1: state returns to ok
ctrl(mark=0)
h0 = hits()
t, closes, logs = connect()
ok = wait_for(lambda: t["edge_state"] == "unreachable" and hits() >= h0 + 2, 5)
case("3. mark=0 -> edge_state unreachable after >= 2 hits",
     ok, f"state={t['edge_state']} hits={hits() - h0}")
case("3b. transition log 'edge unreachable: ... (the public URL may not work from this host; tunnel kept)'",
     any(l.startswith("edge unreachable: ") and l.endswith("(the public URL may not work from this host; tunnel kept)")
         for l in logs), str(logs))
time.sleep(1.0)
case("3c. tunnel stays open while the edge is unreachable", not closes, f"closes={closes}")
ctrl(mark=1)
ok = wait_for(lambda: t["edge_state"] == "ok", 5)
case("3d. mark=1 -> edge_state back to ok + 'edge reachable' logged",
     ok and f"edge reachable: {HOSTNAME} routes to this tunnel" in logs,
     f"state={t['edge_state']} logs={logs}")
t["close"]()
case("3e. close() fires on_close once with the caller's reason", closes == ["client closed"], str(closes))

# 5. edge_probe_interval < 0 disables the probe: state stays unknown, no hits
h0 = hits()
t, closes, logs = connect(edge_probe_interval=-1)
time.sleep(1.0)
case("5. edge_probe_interval < 0 disables the probe (state unknown, no hits)",
     t["edge_state"] == "unknown" and hits() == h0 and not logs,
     f"state={t['edge_state']} hits={hits() - h0} logs={logs}")
t["close"]()

# 4. down=1 (listener closes) -> unreachable, tunnel open. Last: the fixture cannot
#    re-open its edge listener, so every later case would be "unreachable" too.
ctrl(down=1)
time.sleep(0.4)  # the fixture polls the control file every 100ms
t, closes, logs = connect()
ok = wait_for(lambda: t["edge_state"] == "unreachable", 8)
case("4. down=1 -> edge_state unreachable", ok, f"state={t['edge_state']} logs={logs}")
time.sleep(0.5)
case("4b. tunnel stays open when the edge is down", not closes, f"closes={closes}")
t["close"]()

print("PASS: edge probe (python): all cases passed" if not fails else f"FAIL: edge probe (python): {fails} case(s) failed")
sys.exit(1 if fails else 0)
