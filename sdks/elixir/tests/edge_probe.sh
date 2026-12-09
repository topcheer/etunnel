#!/bin/sh
# Edge liveness probe (PROTOCOL.md 3a) for sdks/elixir: cases 1-4 of
# sdks/testtools/EDGE_PROBE.md run as test/edge_probe_test.exs (tag :edge_probe,
# excluded from a plain `mix test`) against the shared fake-edge fixture
# started by sdks/testtools/edge-common.sh. Offline only (127.0.0.1): needs go
# (builds sdks/testtools/wssserver), elixir/mix and the vendored deps/
# (mix deps.get is attempted only when deps/ is missing). Also the compile
# gate: `mix compile` must pass.
set -u
cd "$(dirname "$0")"                     # sdks/elixir/tests
# edge-common.sh uses BASH_SOURCE; re-run under bash when invoked with sh
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
. ../../testtools/edge-common.sh         # edge_start/edge_stop are cwd-independent
edge_start
# edge_stop ends the fixture itself: EDGE_PID is the wssserver binary, not a
# subshell, and edge_kill checks its command line before signalling.
trap 'edge_stop' EXIT
cd ..                                    # sdks/elixir
export EDGE_WS EDGE_URL EDGE_CTRL EDGE_HITS

FAIL=0
[ -d deps/websockex ] || mix deps.get >/dev/null 2>&1 || true

echo "== compile gate: mix compile =="
if mix compile > /tmp/et-elixir-compile.log 2>&1; then
  echo "PASS: mix compiles sdks/elixir"
else
  echo "FAIL: mix compile"; tail -20 /tmp/et-elixir-compile.log; exit 1
fi

echo "== run test/edge_probe_test.exs (tag :edge_probe) against the fake edge $EDGE_URL =="
LOG=$(mktemp /tmp/et-elixir-edge.XXXXXX)
mix test --only edge_probe test/edge_probe_test.exs > "$LOG" 2>&1
rc=$?
grep -E "PASS: edge probe case|FAIL|Tests run|tests?,|failures?|\*\*|edge does not know|AssertionError|expected" "$LOG" | grep -v "single-quoted\|mix format" | sed 's/^ *//' | head -40
n=$(grep -c "PASS: edge probe case " "$LOG" 2>/dev/null || echo 0)
if grep -q "edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it" "$LOG"; then
  echo "PASS: log line before closing: edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it"
else
  echo "FAIL: the 'edge does not know this tunnel (2 consecutive probes)' log line was not emitted"; FAIL=1
fi
if [ "$rc" -eq 0 ] && [ "$n" -eq 4 ]; then
  echo "PASS: sdks/elixir edge probe: mix compile gate + cases 1-4 ($n/4)"
else
  echo "FAIL: sdks/elixir edge probe: mix test exit=$rc, PASS cases=$n/4"; FAIL=1
fi
exit "$FAIL"
