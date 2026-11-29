#!/bin/sh
# E2E: edge liveness probe (PROTOCOL.md 3a) for sdks/php against the fake edge of
# sdks/testtools/edge-common.sh. connect() blocks in PHP, so each case runs its own
# tunnel process (tests/edge_probe.php, or the CLI for the env-var cases) and this
# script reads its output while flipping the fixture's control file.
#
#   sh tests/edge_probe.sh
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/.."
. "$HERE/../../testtools/edge-common.sh"
# the probe must reach the loopback fixture directly, never through a proxy
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy 2>/dev/null || true
edge_start
export EDGE_WS EDGE_URL EDGE_CTRL EDGE_HITS  # the harness sets plain shell vars
export EDGE_PROBE_INTERVAL=0.2               # seconds: a fast probe for the test
HOST=fake.t.test                             # the fixture's welcome hostname
PID=""
OUT=""
FAILS=0

stop_tunnel() { [ -n "$PID" ] && kill "$PID" 2>/dev/null; wait "$PID" 2>/dev/null; PID=""; }
trap 'stop_tunnel; edge_stop; rm -rf "$EDGE_TMP"' EXIT
fail_exit() { echo "FAIL: $1"; cat "$OUT" 2>/dev/null; exit 1; }
case_check() { if [ "$2" = 1 ]; then echo "PASS: $1"; else echo "FAIL: $1${3:+ [$3]}"; FAILS=$((FAILS + 1)); fi; }
ctrl() { : > "$EDGE_CTRL"; for kv in "$@"; do echo "$kv" >> "$EDGE_CTRL"; done; }
hits() { wc -l < "$EDGE_HITS" | tr -d ' '; }
alive() { kill -0 "$PID" 2>/dev/null; }
# start_tunnel <command...>: runs it in the background, waits for TUNNEL_URL, sets OUT/PID
start_tunnel() {
  OUT=$(mktemp /tmp/et-php-edge.XXXXXX)
  "$@" > "$OUT" 2>&1 &
  PID=$!
  i=0
  while ! grep -q "TUNNEL_URL:" "$OUT" 2>/dev/null && [ $i -lt 60 ]; do sleep 0.1; i=$((i + 1)); done
  grep -q "TUNNEL_URL:" "$OUT" || fail_exit "tunnel did not start: $*"
}
# wait_grep <pattern> <timeout s>: 1 when the pattern shows up in OUT in time, else 0
wait_grep() {
  i=0; n=$(($2 * 10))
  while [ $i -lt $n ]; do grep -q -- "$1" "$OUT" && return 1; sleep 0.1; i=$((i + 1)); done
  grep -q -- "$1" "$OUT" && return 1
  return 0
}
# wait_hits <n> <timeout s>: 1 once the fixture saw at least n probes in time, else 0
wait_hits() {
  i=0; n=$(($2 * 10))
  while [ $i -lt $n ]; do [ "$(hits)" -ge "$1" ] && return 1; sleep 0.1; i=$((i + 1)); done
  [ "$(hits)" -ge "$1" ] && return 1
  return 0
}
DRIVER="php tests/edge_probe.php"

# 1. default answer (200 + marker): state becomes ok, tunnel still open, hits >= 1
ctrl
H0=$(hits)
start_tunnel $DRIVER
wait_grep "edge reachable: $HOST routes to this tunnel" 5; ok=$?
sleep 0.2
if [ $ok = 1 ] && alive && [ "$(hits)" -ge $((H0 + 1)) ]; then r=1; else r=0; fi
case_check "1. default answer -> edge reachable logged, tunnel open, edge_hits >= 1" $r "hits=$(( $(hits) - H0 )) alive=$(alive && echo y || echo n)"
stop_tunnel

# 2. status=404: tunnel closes within 5s with reason exactly 'edge lost tunnel'
ctrl status=404
start_tunnel $DRIVER
wait_grep "CLOSED:edge lost tunnel" 5; ok=$?
wait $PID 2>/dev/null; PID=""
case_check "2. marked 404 twice -> tunnel closes with reason 'edge lost tunnel'" $ok "$(grep '^CLOSED:' "$OUT")"
case_check "2b. 'edge does not know this tunnel (2 consecutive probes)...' logged before closing" \
  "$(grep -q 'edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it' "$OUT" && echo 1 || echo 0)"
stop_tunnel

# 3. fresh tunnel, mark=0: unreachable after >= 2 hits, tunnel stays open 1s;
#    then mark=1: state returns to ok
ctrl mark=0
H0=$(hits)
start_tunnel $DRIVER
wait_grep "edge unreachable: " 5; ok=$?
wait_hits $((H0 + 2)) 3; okh=$?
if [ $ok = 1 ] && [ $okh = 1 ]; then r=1; else r=0; fi
case_check "3. mark=0 -> edge unreachable logged after >= 2 hits" $r "hits=$(( $(hits) - H0 ))"
case_check "3b. transition log '... (the public URL may not work from this host; tunnel kept)'" \
  "$(grep -q 'edge unreachable: .* (the public URL may not work from this host; tunnel kept)' "$OUT" && echo 1 || echo 0)"
sleep 1.0
case_check "3c. tunnel stays open while the edge is unreachable" "$(alive && echo 1 || echo 0)"
ctrl mark=1
wait_grep "edge reachable: $HOST routes to this tunnel" 5; ok=$?
case_check "3d. mark=1 -> 'edge reachable: <hostname> routes to this tunnel' logged again" $ok
stop_tunnel

# 5. CLI + env: ETUNNEL_EDGE_PROBE_INTERVAL=-1 disables the probe (no hits, no edge lines)
ctrl
H0=$(hits)
start_tunnel env ETUNNEL_SERVER="$EDGE_WS" ETUNNEL_LOCAL=9 ETUNNEL_RECONNECT=0 ETUNNEL_EDGE_PROBE_INTERVAL=-1 php etunnel.php
sleep 1.0
if alive && [ "$(hits)" = "$H0" ] && ! grep -q "edge " "$OUT"; then r=1; else r=0; fi
case_check "5. CLI: ETUNNEL_EDGE_PROBE_INTERVAL=-1 disables the probe (no hits, no edge log)" $r "hits=$(( $(hits) - H0 ))"
stop_tunnel

# 5b. CLI + env: ETUNNEL_EDGE_PROBE_INTERVAL=0.3 (seconds) is honoured
start_tunnel env ETUNNEL_SERVER="$EDGE_WS" ETUNNEL_LOCAL=9 ETUNNEL_RECONNECT=0 ETUNNEL_EDGE_PROBE_INTERVAL=0.3 php etunnel.php
wait_grep "etunnel: edge reachable: $HOST routes to this tunnel" 5; ok=$?
case_check "5b. CLI: ETUNNEL_EDGE_PROBE_INTERVAL=0.3 (seconds) honoured, probe logged to stderr" $ok "$(head -c 400 "$OUT")"
stop_tunnel

# 4. down=1 (listener closes) -> unreachable, tunnel open. Last: the fixture cannot
#    re-open its edge listener, so every later case would be "unreachable" too.
ctrl down=1
sleep 0.4 # the fixture polls the control file every 100ms
start_tunnel $DRIVER
wait_grep "edge unreachable: " 8; ok=$?
case_check "4. down=1 -> edge unreachable logged" $ok
sleep 0.5
case_check "4b. tunnel stays open when the edge is down" "$(alive && echo 1 || echo 0)"
stop_tunnel

if [ "$FAILS" = 0 ]; then echo "PASS: edge probe (php): all cases passed"; else echo "FAIL: edge probe (php): $FAILS case(s) failed"; fi
exit $((FAILS > 0))
