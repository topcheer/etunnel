#!/bin/sh
# E2E: edge liveness probe (PROTOCOL.md 3a) for sdks/ruby against the fake edge
# of sdks/testtools/edge-common.sh; the cases live in tests/edge_probe.rb.
#
#   sh tests/edge_probe.sh            # RUBY=<path> picks another interpreter
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/.."
. "$HERE/../../testtools/edge-common.sh"
# the probe must reach the loopback fixture directly, never through a proxy
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy 2>/dev/null || true
edge_start
trap 'edge_stop; rm -rf "$EDGE_TMP"' EXIT
export EDGE_WS EDGE_URL EDGE_CTRL EDGE_HITS  # the harness sets plain shell vars
RUBY=${RUBY:-ruby}
timeout 120 "$RUBY" -Ilib tests/edge_probe.rb
