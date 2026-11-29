#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) for the Rust SDK, cases 1-3 of
# sdks/testtools/EDGE_PROBE.md, against the shared Go fixture via
# sdks/testtools/edge-common.sh (wssserver -edge: welcome.url points at a
# fake edge whose answers a control file flips while the tunnel is up).
#
# The assertions live in tests/edge_probe.rs (in-process, so edge_state() and
# the close reason are checked directly); this script provides the fixture and
# prints PASS/FAIL per case, failing on any FAIL.
#
#   bash tests/edge_probe.sh
set -u
cd "$(dirname "$0")/.."
. ../testtools/edge-common.sh

echo "== build =="
cargo build -q --tests 2>&1 | grep -E '^error' -A6 || true
cargo build -q --tests 2>/dev/null || { echo "FAIL: cargo build --tests"; exit 1; }

edge_start
trap 'edge_stop' EXIT

run_case() {  # $1 = test filter (case_N...); prints the PASS line or FAIL
    out=$(EDGE_WS="$EDGE_WS" EDGE_URL="$EDGE_URL" EDGE_CTRL="$EDGE_CTRL" EDGE_HITS="$EDGE_HITS" \
        timeout 180 cargo test -q --test edge_probe -- --nocapture --test-threads=1 "$1" 2>&1)
    if echo "$out" | grep -q "^PASS: $1"; then
        echo "$out" | grep -E "^PASS: $1"
        return 0
    fi
    echo "FAIL: $1"
    echo "$out" | grep -v '^\s*Compiling\|^\s*Finished\|^\s*Running' | tail -25
    return 1
}

fail=0
run_case case_1_default_answer_is_ok_and_tunnel_stays_open || fail=1
run_case case_2_marked_404_twice_closes_with_edge_lost_tunnel || fail=1
run_case case_3_unreachable_then_recovery || fail=1
edge_stop

if [ "$fail" -eq 0 ]; then
    echo "PASS: rust_edge_probe (edge hits: $(edge_hits))"
else
    echo "FAIL: rust_edge_probe"
    exit 1
fi
