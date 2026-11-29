#!/bin/sh
# X-Forwarded-Host parity (Go sdk/stream.go): the local app must see Host == public host.
# Cases live in tests/host_header.rb; loopback only, no fixture needed.
#
#   sh tests/host_header.sh            # RUBY=<path> picks another interpreter
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/.."
RUBY=${RUBY:-ruby}
timeout 60 "$RUBY" -Ilib tests/host_header.rb
