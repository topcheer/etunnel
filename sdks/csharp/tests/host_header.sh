#!/usr/bin/env bash
# Host-header parity (Go sdk/stream.go): the SDK sets the local request's Host
# to the X-Forwarded-Host value (keeping X-Forwarded-Host) so the local app sees
# its public host. host_fixture.py welcomes the client, sends one req carrying
# X-Forwarded-Host: pub.example, and its recorder backend logs the Host it saw.
#
# Run from sdks/csharp:  ./tests/host_header.sh
set -eu
cd "$(dirname "$0")/.."
T=$(mktemp -d /tmp/cs-host.XXXXXX)
trap 'kill ${CLI:-} ${FX:-} 2>/dev/null || true; rm -rf "$T"' EXIT

dotnet build tests/edge_probe -v q 2>&1 | grep -E 'error|Build succeeded' | head -3
DLL=$(ls tests/edge_probe/bin/Debug/net*/EdgeProbe.dll | head -1)
[ -n "$DLL" ] || { echo "FAIL: harness not built"; exit 1; }

python3 tests/host_fixture.py "$T/hosts" "$T/ports" >"$T/fixture.log" 2>&1 &
FX=$!
for _ in $(seq 50); do [ -s "$T/ports" ] && break; sleep 0.1; done
[ -s "$T/ports" ] || { echo "FAIL: fixture did not start"; cat "$T/fixture.log"; exit 1; }
read -r WS_PORT LOCAL_PORT < "$T/ports"

ETUNNEL_SERVER="ws://127.0.0.1:$WS_PORT/tunnel" ETUNNEL_LOCAL="$LOCAL_PORT" \
  dotnet "$DLL" host >"$T/cli.log" 2>&1 &
CLI=$!
for _ in $(seq 100); do [ -s "$T/hosts" ] && break; sleep 0.2; done

SEEN=$(head -1 "$T/hosts" 2>/dev/null || true)
if [ "$SEEN" = "pub.example" ]; then
  echo "PASS: local backend saw Host == pub.example (from X-Forwarded-Host)"
else
  echo "FAIL: local backend saw Host='$SEEN' (want pub.example)"
  echo "--- cli log ---"; tail -20 "$T/cli.log"; exit 1
fi
echo "PASS: csharp host_header"
