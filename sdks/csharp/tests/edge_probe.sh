#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) against the shared -edge fixture
# (sdks/testtools/edge-common.sh); the cases live in tests/edge_probe/Program.cs,
# which prints PASS/FAIL per case and exits 1 on any FAIL. The SDK's own probe
# log lines (stderr) are asserted afterwards.
#
# Run from sdks/csharp:  ./tests/edge_probe.sh
set -eu
cd "$(dirname "$0")/.."
. ../testtools/edge-common.sh
edge_start
trap 'edge_stop' EXIT
export EDGE_WS EDGE_CTRL EDGE_HITS
LOG=$(mktemp /tmp/cs-edge-probe.XXXXXX)

dotnet build tests/edge_probe -v q 2>&1 | grep -E 'error|Build succeeded' | head -3
dotnet run --no-build --project tests/edge_probe >"$LOG.out" 2>"$LOG.err" || true
cat "$LOG.out"
grep -q '^PASS: csharp edge_probe$' "$LOG.out" || { echo "FAIL: a case failed (see above)"; tail -20 "$LOG.err"; exit 1; }
grep -q 'edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it' "$LOG.err" \
  && echo "PASS: 'edge does not know this tunnel (2 consecutive probes)' logged before closing" \
  || { echo "FAIL: closing log line missing"; cat "$LOG.err"; exit 1; }
grep -q 'edge unreachable: .* (the public URL may not work from this host; tunnel kept)' "$LOG.err" \
  && echo "PASS: 'edge unreachable: ... (tunnel kept)' logged on transition" \
  || { echo "FAIL: unreachable log line missing"; cat "$LOG.err"; exit 1; }
grep -q 'edge reachable: fake.t.test routes to this tunnel' "$LOG.err" \
  && echo "PASS: 'edge reachable: fake.t.test routes to this tunnel' logged on ok" \
  || { echo "FAIL: reachable log line missing"; cat "$LOG.err"; exit 1; }
