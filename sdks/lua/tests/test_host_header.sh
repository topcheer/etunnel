#!/bin/sh
# Host header parity with the Go SDK (sdk/stream.go): the server's
# X-Forwarded-Host becomes the Host header the local app sees (and
# X-Forwarded-Host itself is forwarded). Fixture: tests/hosthdr_server.py - a
# one-shot etunnel "server" that sends one req carrying X-Forwarded-Host plus
# an HTTP backend that echoes the Host it saw.
set -eu
cd "$(dirname "$0")/.."
LUA=${LUA:-lua}

echo "== syntax =="
luac -p etunnel.lua
echo "luac ok"

echo "== fixture =="
FX=$(mktemp)
python3 tests/hosthdr_server.py > "$FX" 2>/dev/null &
FPID=$!
trap 'kill $FPID 2>/dev/null || true' EXIT
for _ in $(seq 40); do grep -q '^WS ' "$FX" && break; sleep 0.1; done
BACKEND=$(sed -n 's/^BACKEND //p' "$FX")
WS=$(sed -n 's/^WS //p' "$FX")
[ -n "$BACKEND" ] && [ -n "$WS" ] || { echo "FAIL: fixture did not start"; cat "$FX"; exit 1; }

echo "== run =="
ETUNNEL_SERVER="ws://127.0.0.1:$WS/tunnel" ETUNNEL_RECONNECT=0 ETUNNEL_EDGE_PROBE_INTERVAL=-1 \
    timeout 20 "$LUA" etunnel.lua "$BACKEND" > /tmp/lua_hosthdr.out 2> /tmp/lua_hosthdr.err || true
for _ in $(seq 20); do grep -q '^HOSTHDR' "$FX" && break; sleep 0.2; done
grep '^HOSTHDR' "$FX" | sed 's/^/    /' || true

if grep -q '^HOSTHDR 200 host=pub.example.test xfh=pub.example.test' "$FX"; then
    echo "PASS: lua_host_header (local backend saw Host == X-Forwarded-Host)"
    exit 0
fi
echo "FAIL: local backend did not see Host == pub.example.test"
sed 's/^/    /' /tmp/lua_hosthdr.err | head -5
exit 1
