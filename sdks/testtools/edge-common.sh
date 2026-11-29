# shared helper for the SDK edge-probe tests (PROTOCOL.md 3a).
# Source it, then:
#   edge_start            builds + starts the wssserver fixture with -edge
#   $EDGE_WS              ws:// URL of the fixture's tunnel endpoint
#   $EDGE_URL             base URL of the fixture's fake edge (the probe target)
#   $EDGE_CTRL            control file: echo "status=404" > "$EDGE_CTRL"
#                         keys: status=200|404  mark=1|0  down=1
#   $EDGE_HITS            file that receives one line per probe hit
#   edge_stop             stops the fixture
EDGE_REPO=$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/../.." && pwd)
EDGE_TMP=$(mktemp -d /tmp/et-edge.XXXXXX)
EDGE_CTRL="$EDGE_TMP/ctrl"; EDGE_HITS="$EDGE_TMP/hits"; : > "$EDGE_CTRL"; : > "$EDGE_HITS"
edge_start() {
  (cd "$EDGE_REPO" && go build -o "$EDGE_TMP/wssH" ./sdks/testtools/wssserver) || { echo "FAIL: fixture build"; exit 1; }
  # Run the binary directly (not inside a subshell) so $! is the fixture pid
  # and edge_stop actually kills it - a subshell pid left 140+ fixtures alive
  # after one test run.
  ETUNNEL_FIXTURE_EDGE_CTRL="$EDGE_CTRL" ETUNNEL_FIXTURE_EDGE_HITS="$EDGE_HITS" "$EDGE_TMP/wssH" -listen 127.0.0.1:0 -plain -edge > "$EDGE_TMP/out" 2>/dev/null &
  EDGE_PID=$!
  for _ in $(seq 40); do [ "$(wc -l < "$EDGE_TMP/out" 2>/dev/null || echo 0)" -ge 2 ] && break; sleep 0.25; done
  EDGE_WS="ws://$(sed -n 1p "$EDGE_TMP/out")"
  EDGE_URL=$(sed -n 2p "$EDGE_TMP/out" | awk '{print $2}')
  [ -n "$EDGE_WS" ] && [ -n "$EDGE_URL" ] || { echo "FAIL: fixture did not start"; edge_stop; exit 1; }
}
edge_stop() { kill "${EDGE_PID:-0}" 2>/dev/null || true; }
edge_hits() { wc -l < "$EDGE_HITS" | tr -d ' '; }
