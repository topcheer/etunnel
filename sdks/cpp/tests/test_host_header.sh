#!/bin/sh
# Host header parity with the Go SDK (sdk/stream.go): the server's
# X-Forwarded-Host becomes the Host header the local app sees (and
# X-Forwarded-Host itself is forwarded). Fixture: tests/hosthdr_server.py - a
# one-shot etunnel "server" that sends one req carrying X-Forwarded-Host plus
# an HTTP backend that echoes the Host it saw. This SDK is wss-only, so the
# fixture listens behind a throwaway certificate (ETUNNEL_CA_FILE).
set -eu
cd "$(dirname "$0")/.."

WPP_INC="$(brew --prefix websocketpp 2>/dev/null || echo /usr/local)/include"
ASIO_DIR="${ASIO_DIR:-/tmp/et-cpp-tests/asio-asio-1-13-0/asio/include}"
if [ ! -f "$ASIO_DIR/asio.hpp" ]; then
    mkdir -p /tmp/et-cpp-tests
    curl -sSL --max-time 120 -o /tmp/et-cpp-tests/asio113.tar.gz \
        https://github.com/chriskohlhoff/asio/archive/refs/tags/asio-1-13-0.tar.gz
    tar xzf /tmp/et-cpp-tests/asio113.tar.gz -C /tmp/et-cpp-tests
fi
if [ -d /opt/homebrew/opt/openssl@3 ]; then
    OPENSSL_ROOT=/opt/homebrew/opt/openssl@3
else
    OPENSSL_ROOT="$(brew --prefix openssl 2>/dev/null || echo /usr)"
fi

echo "== build =="
g++ -std=c++17 -DASIO_STANDALONE -I"$WPP_INC" -I"$ASIO_DIR" -I"$OPENSSL_ROOT/include" \
    etunnel.cpp -o /tmp/etunnel-cpp-hosthdr -L"$OPENSSL_ROOT/lib" -lcurl -lssl -lcrypto -pthread
echo "build ok"

echo "== fixture =="
D=$(mktemp -d)
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$D/key.pem" -out "$D/cert.pem" \
    -days 1 -subj "/CN=localhost" -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" >/dev/null 2>&1
FX="$D/fx"
python3 tests/hosthdr_server.py "$D/cert.pem" "$D/key.pem" > "$FX" 2>/dev/null &
FPID=$!
trap 'kill $FPID 2>/dev/null || true' EXIT
for _ in $(seq 40); do grep -q '^WS ' "$FX" && break; sleep 0.1; done
BACKEND=$(sed -n 's/^BACKEND //p' "$FX")
WS=$(sed -n 's/^WS //p' "$FX")
[ -n "$BACKEND" ] && [ -n "$WS" ] || { echo "FAIL: fixture did not start"; cat "$FX"; exit 1; }

echo "== run =="
ETUNNEL_SERVER="wss://127.0.0.1:$WS/tunnel" ETUNNEL_RECONNECT=0 ETUNNEL_CA_FILE="$D/cert.pem" \
    ETUNNEL_EDGE_PROBE_INTERVAL=-1 \
    timeout 20 /tmp/etunnel-cpp-hosthdr "$BACKEND" > /tmp/cpp_hosthdr.out 2> /tmp/cpp_hosthdr.err || true
for _ in $(seq 20); do grep -q '^HOSTHDR' "$FX" && break; sleep 0.2; done
grep '^HOSTHDR' "$FX" | sed 's/^/    /' || true

if grep -q '^HOSTHDR 200 host=pub.example.test xfh=pub.example.test' "$FX"; then
    echo "PASS: cpp_host_header (local backend saw Host == X-Forwarded-Host)"
    exit 0
fi
echo "FAIL: local backend did not see Host == pub.example.test"
grep -v '^\[' /tmp/cpp_hosthdr.err | sed 's/^/    /' | head -5
exit 1
