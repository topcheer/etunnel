#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) against the shared -edge fixture
# (sdks/testtools/edge-common.sh). The cases are XCTest methods in
# Tests/EtunnelTests/EdgeProbeTests.swift, env-gated; this script starts the
# fixture and runs each case on its own so every one prints PASS/FAIL.
#
# Run from sdks/swift:  ./tests/edge_probe.sh
set -eu
cd "$(dirname "$0")/.."
. ../testtools/edge-common.sh
edge_start
trap 'edge_stop' EXIT
export EDGE_WS EDGE_CTRL EDGE_HITS
LOG=$(mktemp /tmp/swift-edge-probe.XXXXXX)

run_case() {  # $1 = test method, $2 = label
  if swift test --filter "EdgeProbeTests/$1" >"$LOG" 2>&1; then
    echo "PASS: $2"
  else
    echo "FAIL: $2"
    grep -E 'error:|XCTAssert|failed|Skipped' "$LOG" | head -10
    exit 1
  fi
}

run_case testDefaultAnswerBecomesOk "case 1: default answer -> edgeState ok, tunnel open, edge_hits >= 1"
run_case testMarked404TwiceClosesWithEdgeLostTunnel "case 2: marked 404 twice -> closed with reason 'edge lost tunnel'"
run_case testUnreachableKeepsTunnelAndRecovers "case 3: unmarked -> unreachable (tunnel kept), then ok"
echo "PASS: swift edge_probe"
