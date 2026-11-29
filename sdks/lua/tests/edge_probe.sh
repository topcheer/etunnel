#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) for the Lua SDK, cases 1-4 of
# sdks/testtools/EDGE_PROBE.md, against the shared Go fixture via
# sdks/testtools/edge-common.sh (wssserver -edge: welcome.url points at a fake
# edge whose answers a control file flips while the tunnel is up).
#
# The harness is etunnel.lua + tests/edge_probe_main.lua (the embedding style
# the README documents), which relays the SDK's log lines and every
# t.edge_state transition to stdout, so both the observable logs and the state
# field are asserted.
#
#   bash tests/edge_probe.sh
set -u
cd "$(dirname "$0")/.."
. ../testtools/edge-common.sh
LUA=${LUA:-lua}

echo "== build (syntax + harness) =="
luac -p etunnel.lua || { echo "FAIL: luac -p etunnel.lua"; exit 1; }
HARNESS="$EDGE_TMP/edge_probe_run.lua"
cat etunnel.lua tests/edge_probe_main.lua > "$HARNESS" || { echo "FAIL: harness"; exit 1; }
luac -p "$HARNESS" || { echo "FAIL: luac -p harness"; exit 1; }

edge_start
trap 'edge_stop; [ -n "${CLIENT_PID:-}" ] && kill "$CLIENT_PID" 2>/dev/null' EXIT

LOG="$EDGE_TMP/client.log"
CLIENT_PID=""
start_client() {  # fresh harness run against the fixture
    : > "$LOG"
    EDGE_WS="$EDGE_WS" ETUNNEL_SERVER="$EDGE_WS/tunnel" ETUNNEL_LOCAL=9 "$LUA" "$HARNESS" 9 > "$LOG" 2>&1 &
    CLIENT_PID=$!
}
stop_client() { kill "$CLIENT_PID" 2>/dev/null || true; wait "$CLIENT_PID" 2>/dev/null || true; CLIENT_PID=""; }
alive() { kill -0 "$CLIENT_PID" 2>/dev/null; }
wait_for() {  # $1 = grep pattern, $2 = seconds; 0 once it is in the log
    local i=0
    while [ "$i" -lt $(($2 * 10)) ]; do
        grep -q -- "$1" "$LOG" && return 0
        sleep 0.1; i=$((i + 1))
    done
    return 1
}
wait_exit() {  # $1 = seconds; 0 once the client exited on its own
    local i=0
    while alive && [ "$i" -lt $(($1 * 10)) ]; do sleep 0.1; i=$((i + 1)); done
    alive && return 1
    return 0
}
dump() { grep -v '^\s*$' "$LOG" | sed 's/^/    /' | head -12; }
not_grep() { ! grep -q -- "$1" "$2"; }
wait_hits() {  # $1 = minimum hits, $2 = seconds
    local i=0
    while [ "$(edge_hits)" -lt "$1" ] && [ "$i" -lt $(($2 * 10)) ]; do sleep 0.1; i=$((i + 1)); done
    [ "$(edge_hits)" -ge "$1" ]
}
check() {  # $1 = description, rest = command; prints FAIL once per case
    local what=$1; shift
    if "$@"; then return 0; fi
    echo "FAIL: $what"; cfail=1
}
verdict() {  # $1 = case name, $2 = PASS text
    if [ "$cfail" -eq 0 ]; then echo "PASS: $2"; else echo "FAIL: $1"; dump; fail=1; fi
}
fail=0

echo "== case 1: default answer (200 + marker) -> edge_state ok, tunnel open, hits >= 1 =="
cfail=0
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
before=$(edge_hits)
start_client
wait_for "^EDGE_STATE ok" 6 || { echo "FAIL: case 1: edge_state never became ok"; dump; cfail=1; }
sleep 1
check "case 1: tunnel closed on a healthy edge" alive
check "case 1: no probe hits" [ "$(edge_hits)" -ge $((before + 1)) ]
check "case 1: no TUNNEL_URL" grep -q '^TUNNEL_URL http://' "$LOG"
check "case 1: reachable log missing" grep -q "edge reachable: fake.t.test routes to this tunnel" "$LOG"
stop_client
verdict "case 1" "case 1 default answer -> edge_state ok, tunnel open (hits=$(( $(edge_hits) - before )))"

echo "== case 2: status=404 twice in a row -> closes within 5 s with reason 'edge lost tunnel' =="
cfail=0
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
before=$(edge_hits)
start_client
wait_for "^EDGE_STATE ok" 6 || { echo "FAIL: case 2: edge_state never became ok"; dump; cfail=1; }
printf 'status=404\nmark=1\n' > "$EDGE_CTRL"
wait_for "^CLOSE edge lost tunnel" 5 || { echo "FAIL: case 2: tunnel still open 5 s after the edge lost it"; dump; cfail=1; }
wait_exit 3 || { echo "FAIL: case 2: harness kept running after the close"; cfail=1; }
check "case 2: explanation line missing" grep -q "edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it" "$LOG"
check "case 2: a marked 404 was classified unreachable" not_grep "edge unreachable" "$LOG"
check "case 2: lost threshold not honoured" [ "$(edge_hits)" -ge $((before + 2)) ]
check "case 2: a marked 404 flipped the state" not_grep "^EDGE_STATE unreachable" "$LOG"
stop_client
verdict "case 2" "case 2 marked 404 x2 -> closed with 'edge lost tunnel' (hits=$(( $(edge_hits) - before )))"

echo "== case 3: mark=0 -> unreachable after >= 2 hits, tunnel kept; mark=1 -> ok again =="
cfail=0
printf 'status=200\nmark=0\n' > "$EDGE_CTRL"
before=$(edge_hits)
start_client
wait_for "^EDGE_STATE unreachable" 6 || { echo "FAIL: case 3: edge_state never became unreachable"; dump; cfail=1; }
wait_hits $((before + 2)) 6 || { echo "FAIL: case 3: fewer than 2 probes"; cfail=1; }
sleep 1
check "case 3: tunnel closed while the edge was merely unreachable" alive
check "case 3: missing marker counted as 'lost'" not_grep "edge does not know this tunnel" "$LOG"
check "case 3: unreachable log missing" grep -q "edge unreachable: " "$LOG"
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
wait_for "^EDGE_STATE ok" 6 || { echo "FAIL: case 3: edge_state never recovered to ok"; dump; cfail=1; }
check "case 3: tunnel closed after recovery" alive
stop_client
verdict "case 3" "case 3 unreachable -> tunnel kept -> ok again (hits=$(( $(edge_hits) - before )))"

echo "== case 4 (optional): down=1 (edge listener gone) -> unreachable, tunnel open =="
cfail=0
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
start_client
wait_for "^EDGE_STATE ok" 6 || { echo "FAIL: case 4: edge_state never became ok"; dump; cfail=1; }
printf 'down=1\n' > "$EDGE_CTRL"
wait_for "^EDGE_STATE unreachable" 8 || { echo "FAIL: case 4: a dead edge not reported unreachable"; dump; cfail=1; }
sleep 1
check "case 4: tunnel closed while the edge is down" alive
check "case 4: a dead edge counted as 'lost'" not_grep "edge does not know this tunnel" "$LOG"
stop_client
verdict "case 4" "case 4 edge down -> unreachable, tunnel kept"

edge_stop
if [ "$fail" -eq 0 ]; then
    echo "PASS: lua_edge_probe"
else
    echo "FAIL: lua_edge_probe"
    exit 1
fi
