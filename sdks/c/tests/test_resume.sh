#!/bin/sh
# Regression: the C SDK's hello format string omitted the closing quote of the
# resume value, so every reconnect after a drop sent invalid JSON and was
# rejected with bad_message. The second connection must carry the token intact.
set -eu
cd "$(dirname "$0")/.."

echo "== build =="
make -s etunnel
echo "build ok"

echo "== fixture =="
FX=$(mktemp)
python3 tests/resume_server.py > "$FX" 2>/dev/null &
FPID=$!
trap 'kill $FPID 2>/dev/null || true' EXIT
for _ in $(seq 40); do grep -q '^WS ' "$FX" && break; sleep 0.1; done
WS=$(sed -n 's/^WS //p' "$FX")
[ -n "$WS" ] || { echo "FAIL: fixture did not start"; cat "$FX"; exit 1; }

echo "== run =="
ETUNNEL_SERVER="ws://127.0.0.1:$WS/tunnel" ETUNNEL_EDGE_PROBE_INTERVAL=-1 \
    timeout 20 ./etunnel 9 > /tmp/c_resume.out 2> /tmp/c_resume.err || true
for _ in $(seq 50); do grep -q '^RESUME' "$FX" && break; sleep 0.2; done
grep -E '^(HELLO1|RESUME)' "$FX" | sed 's/^/    /' || true

if grep -q '^HELLO1 ok' "$FX" && grep -q '^RESUME ok' "$FX"; then
    echo "PASS: c_resume (hello valid; reconnect replayed the resume token)"
    exit 0
fi
echo "FAIL: hello/resume token did not survive"
sed 's/^/    /' /tmp/c_resume.err | head -5
exit 1
