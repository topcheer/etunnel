#!/bin/sh
# X-Forwarded-Host parity (Go sdk/stream.go): the local app must see Host == public host.
# Cases live in tests/host_header.php; loopback only, no fixture needed.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/.."
timeout 60 php tests/host_header.php
