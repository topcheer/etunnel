#!/usr/bin/env bash
# Edge liveness probe (PROTOCOL.md 3a) for sdks/harmonyos (ArkTS).
#
#  1. structure checks on Etunnel.ets (always run): constants, options,
#     Tunnel.edgeState(), timer cleared in closeTunnel, Host parity, probe
#     through @ohos.net.http
#  2. compile gate + behaviour (needs node >= 22 + tsc + go, no DevEco): the
#     real Etunnel.ets is compiled with tsc against types/ohos-stub.d.ts (as
#     tests/run.sh and scripts/pack-harmonyos.sh do) and tests/edge_probe.test.js
#     runs cases 1-4 of sdks/testtools/EDGE_PROBE.md against the shared fake
#     edge (sdks/testtools/edge-common.sh). Offline only (127.0.0.1).
# Without node/tsc the behaviour part is skipped (structure checks still gate)
# - manual command:  sh sdks/harmonyos/tests/edge_probe.sh
set -u
cd "$(dirname "$0")"                  # sdks/harmonyos/tests
. ../../testtools/edge-common.sh      # edge_start/edge_stop are cwd-independent
edge_start
# edge_stop ends the fixture itself: EDGE_PID is the wssserver binary, not a
# subshell, and edge_kill checks its command line before signalling.
trap 'edge_stop' EXIT
cd ..                                 # sdks/harmonyos
export EDGE_WS EDGE_URL EDGE_CTRL EDGE_HITS

FAIL=0
check() { # check <label> <ERE that must be present in Etunnel.ets>
  if grep -q -- "$2" Etunnel.ets; then echo "PASS: structure: $1"; else echo "FAIL: structure: $1 (grep '$2')"; FAIL=1; fi
}
check "EDGE_HEALTH_PATH constant" "^export const EDGE_HEALTH_PATH = '/.well-known/etunnel-health';"
check "EDGE_HEADER constant" "^export const EDGE_HEADER = 'X-Etunnel-Edge';"
check "Options.edgeProbeUrl / edgeProbeInterval" "edgeProbeInterval?: number;"
check "Tunnel.edgeState()" "edgeState(): EdgeState;"
check "closeTunnel clears the probe timer" "stopEdgeProbe();"
check "Host parity: X-Forwarded-Host -> Host of the local replay" "headerObj\['Host'\] = xfh;"
check "probe through @ohos.net.http (createHttp + destroy)" "const resp = await client.request(edgeProbeBase() + EDGE_HEALTH_PATH"

NODE_MAJOR=$(node -e 'console.log(process.versions.node.split(".")[0])' 2>/dev/null || echo 0)
if [ "$NODE_MAJOR" -ge 22 ] && command -v tsc >/dev/null 2>&1; then
  T=$(mktemp -d)
  mkdir -p "$T/out" "$T/node_modules/@ohos.net.websocket" "$T/node_modules/@ohos.net.http"
  cp tests/stubs/@ohos.net.websocket/index.js "$T/node_modules/@ohos.net.websocket/"
  cp tests/stubs/@ohos.net.http/index.js "$T/node_modules/@ohos.net.http/"
  cp Etunnel.ets "$T/Etunnel.ts"
  cp types/ohos-stub.d.ts "$T/ohos-stub.d.ts"
  echo "== compile gate: tsc --strict Etunnel.ets (types/ohos-stub.d.ts) =="
  if tsc --strict --target ES2020 --module node16 --moduleResolution node16 --lib ES2020,DOM \
      --outDir "$T/out" "$T/Etunnel.ts" "$T/ohos-stub.d.ts" && [ -f "$T/out/Etunnel.js" ]; then
    echo "PASS: tsc --strict compiles Etunnel.ets"
  else
    echo "FAIL: tsc cannot compile Etunnel.ets"; exit 1
  fi
  echo "== run cases 1-4 against the fake edge $EDGE_URL =="
  SDK_JS="$T/out/Etunnel.js" node tests/edge_probe.test.js > "$T/run.log" 2>&1
  rc=$?
  cat "$T/run.log"
  n=$(grep -c 'PASS: edge probe case ' "$T/run.log" 2>/dev/null || echo 0)
  if [ "$rc" -eq 0 ] && [ "$n" -eq 4 ]; then
    echo "PASS: sdks/harmonyos edge probe: tsc compile gate + cases 1-4 ($n/4)"
  else
    echo "FAIL: sdks/harmonyos edge probe behaviour: exit=$rc, PASS cases=$n/4"; FAIL=1
  fi
else
  echo "SKIP: behavioural cases need node >= 22 + tsc (have node $NODE_MAJOR); structure checks ran."
  echo "      manual: sh sdks/harmonyos/tests/edge_probe.sh   (or on a device: connect() with"
  echo "      edgeProbeInterval: 1000 and watch console.warn / tunnel.edgeState())"
  [ "$FAIL" -eq 0 ] && echo "PASS: sdks/harmonyos edge probe structure (behaviour skipped: no node/tsc)"
fi
exit "$FAIL"
