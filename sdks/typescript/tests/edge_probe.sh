#!/bin/sh
# Edge liveness probe (PROTOCOL.md 3a) for sdks/typescript/etunnel.ts, against
# the shared fake-edge fixture. Cases 1-5 of tests/edge_probe.ts follow
# sdks/testtools/EDGE_PROBE.md (4 = optional "edge down" on a fresh fixture,
# 5 = edgeProbeUrl override + request headers). Offline only (127.0.0.1);
# needs go (builds sdks/testtools/wssserver) and Node >= 22 (type stripping).
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
. "$HERE/../../testtools/edge-common.sh"
export EDGE_WS EDGE_URL EDGE_CTRL EDGE_HITS
RUNNER="node $HERE/edge_probe.ts"
# timeout(1) is not everywhere (macOS ships none); the runner has its own watchdog.
if command -v timeout >/dev/null 2>&1; then RUNNER="timeout 120 $RUNNER"; fi

edge_start
trap 'edge_stop' EXIT
$RUNNER main || { echo "FAIL: main phase"; exit 1; }

# Case 4 needs an edge listener that is down before the first probe (fetch
# reuses pooled keep-alive connections, which survive a listener close), so
# it gets a fixture of its own.
edge_stop
edge_start
$RUNNER down || { echo "FAIL: down phase"; exit 1; }

echo "PASS: ts edge probe (cases 1-5)"
