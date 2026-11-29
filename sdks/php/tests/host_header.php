<?php
// host_header.php - X-Forwarded-Host parity with the Go SDK (sdk/stream.go).
//
// The Go SDK sets the local request's Host to the visitor's X-Forwarded-Host so
// the local app sees its public host (absolute URLs, Origin checks). This pins
// the PHP SDK to the same behaviour through the real connect()/serve() path:
// a loopback fake websocket (welcome + one req carrying X-Forwarded-Host) and a
// loopback HTTP backend that records the request it received. PHP is single
// threaded, so both helpers run as child processes of this script (modes below).
//
//   php tests/host_header.php            # expect: PASS
//   php tests/host_header.php ws <outfile> <headers-json>   # fake websocket server
//   php tests/host_header.php backend <outfile>             # recording HTTP backend
error_reporting(E_ALL & ~E_DEPRECATED);
require __DIR__ . '/../etunnel.php';

$PUBLIC = 'pub.example.test';

function wsFrame(int $opcode, string $payload): string
{
    $n = strlen($payload);
    if ($n < 126) {
        return chr(0x80 | $opcode) . chr($n) . $payload;
    }
    if ($n < 65536) {
        return chr(0x80 | $opcode) . chr(126) . pack('n', $n) . $payload;
    }
    return chr(0x80 | $opcode) . chr(127) . pack('J', $n) . $payload;
}

if (($argv[1] ?? '') === 'ws') {
    // Fake etunnel server: handshake, welcome, one req with the given headers + FIN,
    // then record whatever the SDK relays until it stops / the deadline passes.
    [, , $outFile, $headersJson] = $argv;
    $srv = stream_socket_server('tcp://127.0.0.1:0', $errno, $errstr) or die("ws listen: $errstr\n");
    fwrite(STDOUT, stream_socket_get_name($srv, false) . "\n");
    fflush(STDOUT);
    $c = stream_socket_accept($srv, 15) or die("ws accept failed\n");
    $req = '';
    while (strpos($req, "\r\n\r\n") === false) {
        $req .= fread($c, 4096);
    }
    preg_match('/Sec-WebSocket-Key: (.*)\r/', $req, $m);
    $accept = base64_encode(sha1(trim($m[1]) . '258EAFA5-E914-47DA-95CA-C5AB0DC85B11', true));
    fwrite($c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: $accept\r\n\r\n");
    stream_set_timeout($c, 0, 500000);
    fread($c, 65536); // the client's hello (masked) - content irrelevant here
    fwrite($c, wsFrame(0x1, json_encode(['type' => 'welcome', 'proto' => 1, 'url' => 'https://f.t.test',
        'hostname' => 'f.t.test', 'subdomain' => 'f', 'resumeToken' => 'tok'])));
    fwrite($c, wsFrame(0x1, json_encode(['type' => 'req', 'streamId' => 1, 'method' => 'GET', 'path' => '/',
        'headers' => json_decode($headersJson, true)])));
    fwrite($c, wsFrame(0x2, chr(0x02) . pack('N', 1) . pack('N', 0))); // FIN for stream 1
    $relayed = '';
    $deadline = microtime(true) + 3;
    while (microtime(true) < $deadline) {
        $b = fread($c, 65536);
        if ($b === false || $b === '') {
            if (feof($c)) {
                break;
            }
            usleep(20000);
            continue;
        }
        $relayed .= $b;
        // the SDK's masked FIN frame (binary, 9 payload bytes) ends the exchange
        if (strpos($relayed, "\x82\x89") !== false) {
            break;
        }
    }
    file_put_contents($outFile, (string)strlen($relayed));
    fclose($c);
    fclose($srv);
    exit(0);
}

if (($argv[1] ?? '') === 'backend') {
    // Recording HTTP backend: one request, raw request bytes -> outfile, then 200 ok.
    [, , $outFile] = $argv;
    $srv = stream_socket_server('tcp://127.0.0.1:0', $errno, $errstr) or die("backend listen: $errstr\n");
    fwrite(STDOUT, stream_socket_get_name($srv, false) . "\n");
    fflush(STDOUT);
    $c = stream_socket_accept($srv, 15) or die("backend accept failed\n");
    $req = '';
    while (strpos($req, "\r\n\r\n") === false) {
        $req .= fread($c, 4096);
    }
    file_put_contents($outFile, $req);
    fwrite($c, "HTTP/1.0 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok");
    fclose($c);
    fclose($srv);
    exit(0);
}

// --- driver ---------------------------------------------------------------
function spawn(array $cmd): array {
    $p = proc_open($cmd, [1 => ['pipe', 'w'], 2 => ['pipe', 'w']], $pipes);
    if (!is_resource($p)) {
        die("spawn failed\n");
    }
    $addr = trim(fgets($pipes[1]) ?? ''); // first stdout line = bound address
    return [$p, $pipes, $addr];
}

function stop(array $proc): void {
    [, $pipes] = $proc;
    proc_terminate($proc[0]);
    fclose($pipes[1]);
    fclose($pipes[2]);
    proc_close($proc[0]);
}

function headerOf(string $raw, string $name): string {
    if (preg_match('/^' . preg_quote($name, '/') . ':\s*(.*?)\r?$/mi', $raw, $m)) {
        return trim($m[1]);
    }
    return '';
}

$fails = 0;
foreach ([['with X-Forwarded-Host', ['X-Forwarded-Host' => ['pub.example.test'], 'User-Agent' => ['host-header-test']], $PUBLIC],
          ['without X-Forwarded-Host', ['User-Agent' => ['host-header-test']], null]] as [$label, $headers, $wantHost]) {
    $tmp = sys_get_temp_dir() . '/et-php-host-' . getmypid() . '-' . count($headers);
    @unlink("$tmp.backend");
    @unlink("$tmp.ws");
    $backend = spawn(['php', __FILE__, 'backend', "$tmp.backend"]);
    $ws = spawn(['php', __FILE__, 'ws', "$tmp.ws", json_encode($headers)]);
    [$bp, , $baddr] = $backend;
    [, , $waddr] = $ws;
    $wantHost ??= $baddr; // no X-Forwarded-Host: the dialled host:port, as before
    $t = Etunnel::connect("ws://$waddr/tunnel", $baddr, null, null, null, null, null, null, -1);
    stop($ws);
    stop($backend);
    $raw = (string)@file_get_contents("$tmp.backend");
    $relayed = (int)@file_get_contents("$tmp.ws");
    @unlink("$tmp.backend");
    @unlink("$tmp.ws");
    $host = headerOf($raw, 'Host');
    $xfh = headerOf($raw, 'X-Forwarded-Host');
    $hostLines = preg_match_all('/^Host:/mi', $raw); // the wrapper must not add a second Host
    $ok = $host === $wantHost && $hostLines === 1 && $raw !== '' && $relayed > 0;
    echo ($ok ? 'PASS: ' : 'FAIL: ') . "$label -> local backend saw Host == $wantHost"
        . (isset($headers['X-Forwarded-Host']) ? ' (X-Forwarded-Host kept: ' . ($xfh === $PUBLIC ? 'yes' : 'NO') . ')' : '')
        . ($ok ? '' : " [host=" . var_export($host, true) . " hostLines=$hostLines xfh=" . var_export($xfh, true) . " relayed=$relayed]") . "\n";
    $fails += $ok ? 0 : 1;
}
echo $fails === 0 ? "PASS: host header parity (php): all cases passed\n" : "FAIL: host header parity (php): $fails case(s) failed\n";
exit($fails === 0 ? 0 : 1);
