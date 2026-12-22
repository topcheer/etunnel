#!/bin/sh
# Host header parity with the Go SDK (sdk/stream.go): the server's
# X-Forwarded-Host becomes the Host header the local app sees (and
# X-Forwarded-Host itself is forwarded). Fixture: tests/hosthdr_server.py - a
# one-shot etunnel "server" that sends one req carrying X-Forwarded-Host plus
# an HTTP backend that echoes the Host it saw.
set -eu
cd "$(dirname "$0")/.."

echo "== build =="
make -s etunnel
echo "build ok"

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
    timeout 15 ./etunnel "$BACKEND" > /tmp/c_hosthdr.out 2> /tmp/c_hosthdr.err || true
for _ in $(seq 20); do grep -q '^HOSTHDR' "$FX" && break; sleep 0.2; done
grep '^HOSTHDR' "$FX" | sed 's/^/    /' || true

if grep -q '^HELLO ok' "$FX" \
    && grep -q '^HOSTHDR 200 host=pub.example.test xfh=pub.example.test cookie=a=1; b=2 auth=Bearer tok custom=v1,v2' "$FX"; then
    echo "PASS: c_host_header (Host/X-Forwarded-Host and every other request header forwarded)"
    exit 0
fi
echo "FAIL: local backend did not see Host/X-Forwarded-Host or the forwarded headers"
sed 's/^/    /' /tmp/c_hosthdr.err | head -5
exit 1
