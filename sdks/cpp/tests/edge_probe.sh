#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) for the C++ client, cases 1-4 of
# sdks/testtools/EDGE_PROBE.md, against the shared Go fixture via
# sdks/testtools/edge-common.sh (wssserver -edge: welcome.url points at a fake
# edge whose answers a control file flips while the tunnel is up).
#
# This SDK is wss-only (#152), so edge_start's plaintext fixture is replaced by
# the same fixture in its default TLS mode (a throwaway self-signed cert it
# generates itself); the client is pointed at it with ETUNNEL_INSECURE_TLS=1,
# like tests/test_uaf_disconnect_asan.sh - TLS verification is covered by
# test_tls_*.sh, not here. edge-common.sh still owns the control/hit files and
# the fixture build. The C++ SDK is a CLI, so the observable surface is stderr:
# every state transition is logged ("edge reachable: ...", "edge unreachable:
# ...") and the lost-tunnel close ("edge does not know this tunnel (2
# consecutive probes): closing so a reconnect re-lands it", then "connection
# closed (edge lost tunnel)"). et_edge_state() is covered by edge_state_test.
#
#   bash tests/edge_probe.sh
set -u
cd "$(dirname "$0")/.."
. ../testtools/edge-common.sh

WPP_INC="$(brew --prefix websocketpp 2>/dev/null || echo /usr/local)/include"
ASIO_DIR="${ASIO_DIR:-/tmp/et-cpp-tests/asio-asio-1-13-0/asio/include}"
if [ ! -f "$ASIO_DIR/asio.hpp" ]; then
    mkdir -p /tmp/et-cpp-tests
    curl -sSL --max-time 120 -o /tmp/et-cpp-tests/asio113.tar.gz \
        https://github.com/chriskohlhoff/asio/archive/refs/tags/asio-1-13-0.tar.gz
    tar xzf /tmp/et-cpp-tests/asio113.tar.gz -C /tmp/et-cpp-tests
fi
if [ -d /opt/homebrew/opt/openssl@3 ]; then
    OPENSSL_ROOT=/opt/homebrew/opt/openssl@3
else
    OPENSSL_ROOT="$(brew --prefix openssl 2>/dev/null || echo /usr)"
fi

echo "== build =="
g++ -std=c++17 -DASIO_STANDALONE -I"$WPP_INC" -I"$ASIO_DIR" -I"$OPENSSL_ROOT/include" \
    etunnel.cpp -o "$EDGE_TMP/etunnel-cpp" -L"$OPENSSL_ROOT/lib" -lcurl -lssl -lcrypto -pthread \
    2> "$EDGE_TMP/build.err" || { echo "FAIL: build"; cat "$EDGE_TMP/build.err"; exit 1; }
# et_edge_state() getter unit test (etunnel.cpp with its main renamed)
g++ -std=c++17 -DASIO_STANDALONE -Dmain=etunnel_cli_main -I"$WPP_INC" -I"$ASIO_DIR" -I"$OPENSSL_ROOT/include" \
    -c etunnel.cpp -o "$EDGE_TMP/etunnel-lib.o" 2>/dev/null \
    && g++ -std=c++17 tests/edge_state_test.cpp "$EDGE_TMP/etunnel-lib.o" -o "$EDGE_TMP/et-edge-state" \
        -L"$OPENSSL_ROOT/lib" -lcurl -lssl -lcrypto -pthread \
    && "$EDGE_TMP/et-edge-state" || { echo "FAIL: cpp_edge_state"; exit 1; }

echo "== fixture: wss (self-signed) + fake edge =="
(cd "$EDGE_REPO" && go build -o "$EDGE_TMP/wssH" ./sdks/testtools/wssserver) || { echo "FAIL: fixture build"; exit 1; }
ETUNNEL_FIXTURE_EDGE_CTRL="$EDGE_CTRL" ETUNNEL_FIXTURE_EDGE_HITS="$EDGE_HITS" \
    "$EDGE_TMP/wssH" -listen 127.0.0.1:0 -edge > "$EDGE_TMP/out" 2>/dev/null &
EDGE_PID=$!
for _ in $(seq 40); do [ "$(wc -l < "$EDGE_TMP/out" 2>/dev/null || echo 0)" -ge 2 ] && break; sleep 0.25; done
EDGE_WS="wss://$(sed -n 1p "$EDGE_TMP/out")"
EDGE_URL=$(sed -n 2p "$EDGE_TMP/out" | awk '{print $2}')
[ -n "$EDGE_WS" ] && [ -n "$EDGE_URL" ] || { echo "FAIL: fixture did not start"; edge_stop; exit 1; }
trap 'edge_stop; edge_kill "${CLIENT_PID:-}" "$EDGE_TMP/etunnel-cpp"' EXIT

LOG="$EDGE_TMP/client.log"; OUT="$EDGE_TMP/client.out"
CLIENT_PID=""
start_client() {  # $1 = ETUNNEL_RECONNECT value; fresh client against the fixture
    : > "$LOG"; : > "$OUT"
    ETUNNEL_SERVER="$EDGE_WS/tunnel" ETUNNEL_LOCAL=9 ETUNNEL_RECONNECT="$1" ETUNNEL_INSECURE_TLS=1 \
        ETUNNEL_EDGE_PROBE_INTERVAL=0.3 "$EDGE_TMP/etunnel-cpp" 9 > "$OUT" 2> "$LOG" &
    CLIENT_PID=$!
}
stop_client() { edge_kill "$CLIENT_PID" "$EDGE_TMP/etunnel-cpp"; wait "$CLIENT_PID" 2>/dev/null || true; CLIENT_PID=""; }
alive() { kill -0 "$CLIENT_PID" 2>/dev/null; }
wait_for() {  # $1 = grep pattern, $2 = seconds; 0 once it is in the log
    local i=0
    while [ "$i" -lt $(($2 * 10)) ]; do
        grep -q -- "$1" "$LOG" && return 0
        sleep 0.1; i=$((i + 1))
    done
    return 1
}
wait_count() {  # $1 = pattern, $2 = file, $3 = min count, $4 = seconds
    local i=0
    while [ "$i" -lt $(($4 * 10)) ]; do
        [ "$(grep -c -- "$1" "$2")" -ge "$3" ] && return 0
        sleep 0.1; i=$((i + 1))
    done
    return 1
}
dump() { grep -v '^\s*$\|^\[connect\]\|^\[frame_header\]\|^\[.*trace' "$LOG" | sed 's/^/    /' | head -12; }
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

echo "== case 1: default answer (200 + marker) -> state ok, tunnel open, hits >= 1 =="
cfail=0
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
before=$(edge_hits)
start_client 0
wait_for "edge reachable: fake.t.test routes to this tunnel" 6 || { echo "FAIL: case 1: never reached ok"; dump; cfail=1; }
sleep 1
check "case 1: tunnel closed on a healthy edge" alive
check "case 1: no probe hits" [ "$(edge_hits)" -ge $((before + 1)) ]
check "case 1: no TUNNEL_URL" grep -q '^TUNNEL_URL: http://' "$OUT"
stop_client
verdict "case 1" "case 1 default answer -> state ok, tunnel open (hits=$(( $(edge_hits) - before )))"

echo "== case 2: status=404 twice in a row -> closes within 5 s, reason 'edge lost tunnel', supervisor re-lands =="
cfail=0
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
before=$(edge_hits)
start_client 1
wait_for "edge reachable: fake.t.test routes to this tunnel" 6 || { echo "FAIL: case 2: never reached ok"; dump; cfail=1; }
printf 'status=404\nmark=1\n' > "$EDGE_CTRL"
wait_for "connection closed (edge lost tunnel)" 5 || { echo "FAIL: case 2: tunnel still open 5 s after the edge lost it"; dump; cfail=1; }
check "case 2: explanation line missing" grep -q "edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it" "$LOG"
check "case 2: a marked 404 was classified unreachable" not_grep "edge unreachable" "$LOG"
check "case 2: lost threshold not honoured" [ "$(edge_hits)" -ge $((before + 2)) ]
wait_count '^TUNNEL_URL:' "$OUT" 2 6 || { echo "FAIL: case 2: supervisor did not reconnect"; cfail=1; }
stop_client
verdict "case 2" "case 2 marked 404 x2 -> closed with 'edge lost tunnel', reconnected (hits=$(( $(edge_hits) - before )))"

echo "== case 3: mark=0 -> unreachable after >= 2 hits, tunnel kept; mark=1 -> ok again =="
cfail=0
printf 'status=200\nmark=0\n' > "$EDGE_CTRL"
before=$(edge_hits)
start_client 0
wait_for "edge unreachable: " 6 || { echo "FAIL: case 3: never reported unreachable"; dump; cfail=1; }
wait_hits $((before + 2)) 6 || { echo "FAIL: case 3: fewer than 2 probes"; cfail=1; }
sleep 1
check "case 3: tunnel closed while the edge was merely unreachable" alive
check "case 3: missing marker counted as 'lost'" not_grep "edge does not know this tunnel" "$LOG"
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
wait_for "edge reachable: fake.t.test routes to this tunnel" 6 || { echo "FAIL: case 3: never recovered"; dump; cfail=1; }
check "case 3: tunnel closed after recovery" alive
stop_client
verdict "case 3" "case 3 unreachable -> tunnel kept -> reachable again (hits=$(( $(edge_hits) - before )))"

echo "== case 4 (optional): down=1 (edge listener gone) -> unreachable, tunnel open =="
cfail=0
printf 'status=200\nmark=1\n' > "$EDGE_CTRL"
start_client 0
wait_for "edge reachable: fake.t.test routes to this tunnel" 6 || { echo "FAIL: case 4: never reached ok"; dump; cfail=1; }
printf 'down=1\n' > "$EDGE_CTRL"
wait_for "edge unreachable: " 8 || { echo "FAIL: case 4: a dead edge not reported unreachable"; dump; cfail=1; }
sleep 1
check "case 4: tunnel closed while the edge is down" alive
check "case 4: a dead edge counted as 'lost'" not_grep "edge does not know this tunnel" "$LOG"
stop_client
verdict "case 4" "case 4 edge down -> unreachable, tunnel kept"

edge_stop
if [ "$fail" -eq 0 ]; then
    echo "PASS: cpp_edge_probe"
else
    echo "FAIL: cpp_edge_probe"
    exit 1
fi
