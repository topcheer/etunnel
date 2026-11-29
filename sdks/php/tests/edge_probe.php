<?php
// edge_probe.php - one PHP tunnel against the fake edge of
// sdks/testtools/edge-common.sh, printing what happens so tests/edge_probe.sh
// can drive the PROTOCOL.md 3a cases. Env: EDGE_WS (fixture ws url),
// EDGE_PROBE_INTERVAL (seconds, default 0.2).
//
//   php tests/edge_probe.php     # expect: TUNNEL_URL:, LOG: edge reachable: ..., then idle
error_reporting(E_ALL & ~E_DEPRECATED);
require __DIR__ . '/../etunnel.php';

$interval = getenv('EDGE_PROBE_INTERVAL');
$t = Etunnel::connect(getenv('EDGE_WS'), 9, null, null,
    function (string $u): void { echo "TUNNEL_URL: $u\n"; fflush(STDOUT); },
    null, null, null,
    $interval === false ? '0.2' : $interval,
    function (string $msg): void { echo "LOG: $msg\n"; fflush(STDOUT); });
echo 'CLOSED:' . ($t->closeReason ?? '') . "\n";
echo 'STATE:' . $t->edgeState . "\n";
