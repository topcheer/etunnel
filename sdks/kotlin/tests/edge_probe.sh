#!/bin/sh
# Edge liveness probe (kotlin) against the wssserver -edge fixture (PROTOCOL.md
# 3a; checklist sdks/testtools/EDGE_PROBE.md). Offline: the fixture's welcome
# url points at its own fake edge, so no edgeProbeUrl override is needed.
set -eu
REPO=$(cd "$(dirname "$0")/../../.." && pwd)
. "$REPO/sdks/testtools/edge-common.sh"
cd "$REPO/sdks/kotlin"
echo "== build =="
rm -rf /tmp/edge-kt.jar
kotlinc Etunnel.kt tests/EdgeProbeTest.kt -include-runtime -d /tmp/edge-kt.jar 2>&1 | grep -E 'error:' && exit 1 || true
[ -f /tmp/edge-kt.jar ] || { echo "FAIL: kotlinc produced no jar"; exit 1; }
IV=200   # probe every 200ms (first probe after 200ms); production default is 60s
FAILS=0
PID=""
fail() { echo "FAIL: $1"; FAILS=$((FAILS + 1)); }
# wait_for <file> <ERE> <seconds>: poll the driver's output for a line
wait_for() {
  i=0
  while [ "$i" -lt $(($3 * 10)) ]; do
    grep -qE "$2" "$1" 2>/dev/null && return 0
    sleep 0.1; i=$((i + 1))
  done
  return 1
}
# start_probe <logfile>: runs the driver in the background -> $PID, log in $OUT
start_probe() {
  OUT="$1"; : > "$OUT"
  java -cp /tmp/edge-kt.jar dev.ggcode.etunnel.EdgeProbeTestKt "$EDGE_WS" 3000 "$IV" > "$OUT" 2>&1 &
  PID=$!
  wait_for "$OUT" 'TUNNEL_URL:' 20 || { fail "driver did not connect"; cat "$OUT"; }
}
stop_probe() { [ -n "$PID" ] && { kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true; }; }
alive() { kill -0 "$PID" 2>/dev/null; }

edge_start
trap 'stop_probe; edge_stop' EXIT

echo "== case 1: marked 200 -> state ok, tunnel open =="
: > "$EDGE_CTRL"; : > "$EDGE_HITS"
start_probe /tmp/edge-kt.1
wait_for "$OUT" 'STATE ok' 5 || fail "state never became ok: $(cat "$OUT")"
alive || fail "tunnel closed on a healthy edge"
if grep -q CLOSED "$OUT"; then fail "driver reported a close on a healthy edge"; fi
[ "$(edge_hits)" -ge 1 ] || fail "edge_hits=$(edge_hits), want >= 1"
stop_probe
echo "case 1: ok (edge_hits=$(edge_hits))"

echo "== case 2: marked 404 twice -> close with reason 'edge lost tunnel' =="
echo "status=404" > "$EDGE_CTRL"; : > "$EDGE_HITS"
start_probe /tmp/edge-kt.2
wait_for "$OUT" 'CLOSED edge lost tunnel' 5 || fail "no close within 5s: $(cat "$OUT")"
grep -q 'edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it' "$OUT" \
  || fail "missing pre-close log line"
[ "$(edge_hits)" -ge 2 ] || fail "edge_hits=$(edge_hits), want >= 2"
stop_probe
echo "case 2: ok (edge_hits=$(edge_hits))"

echo "== case 3: unmarked answer -> unreachable, tunnel kept; then recovery -> ok =="
echo "mark=0" > "$EDGE_CTRL"; : > "$EDGE_HITS"
start_probe /tmp/edge-kt.3
wait_for "$OUT" 'STATE unreachable' 5 || fail "state never became unreachable: $(cat "$OUT")"
sleep 1
alive || fail "tunnel closed while the edge was unreachable"
grep -q 'edge unreachable: ' "$OUT" && grep -q '(the public URL may not work from this host; tunnel kept)' "$OUT" \
  || fail "missing unreachable log line"
[ "$(edge_hits)" -ge 2 ] || fail "edge_hits=$(edge_hits), want >= 2"
echo "mark=1" > "$EDGE_CTRL"
wait_for "$OUT" 'STATE ok' 5 || fail "state did not recover to ok: $(cat "$OUT")"
grep -qE 'edge reachable: .* routes to this tunnel' "$OUT" || fail "missing reachable log line"
alive || fail "tunnel closed after recovery"
stop_probe
echo "case 3: ok (edge_hits=$(edge_hits))"

echo "== case 4 (optional): listener down -> unreachable, tunnel kept =="
echo "down=1" > "$EDGE_CTRL"; : > "$EDGE_HITS"
start_probe /tmp/edge-kt.4
wait_for "$OUT" 'STATE unreachable' 5 && alive || fail "down listener: $(cat "$OUT")"
stop_probe
echo "case 4: ok"

if [ "$FAILS" -eq 0 ]; then echo "PASS: kotlin edge probe (cases 1-4)"
else echo "kotlin edge probe: FAIL ($FAILS)"; exit 1; fi
