#!/bin/sh
# X-Forwarded-Host parity (Go sdk/stream.go): the local app must see Host == public host.
# Cases live in tests/host_header.pl; loopback only, no fixture needed.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/.."
timeout 60 perl tests/host_header.pl
