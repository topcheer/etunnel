<?php
/**
 * etunnel SDK for PHP (implements RFC 6455 WebSocket by hand over streams —
 * no Composer or curl dependencies; only the openssl extension for wss).
 * Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
 *
 * Run:   php etunnel.php 3000
 *
 * Embed (connect() blocks, serving until the tunnel ends - the URL arrives
 * via the $onUrl callback, like the CLI below does):
 *   Etunnel::connect('wss://t.etun.uk/tunnel', 3000, null, null,
 *       function (string $url): void { echo "TUNNEL_URL: $url\n"; });
 */

const MAXP = 32768;

final class Etunnel
{
    /** SDK version reported in hello.version (stamped by scripts/bump-release.py). */
    public const VERSION = '1.7.56';

    /** Edge liveness probe (PROTOCOL.md §3a, Go sdk/edge.go parity): ping/pong only
     * proves the control socket is alive; the public hostname can stop routing while
     * the socket stays up. The SDK probes its own URL periodically and makes the
     * result observable ($tunnel->edgeState / Etunnel::$lastEdgeState, $onLog), closing
     * the tunnel only when the edge itself says it no longer knows the hostname. */
    public const EDGE_HEALTH_PATH = '/.well-known/etunnel-health';
    /** EDGE_HEADER marks a genuine edge answer (200 or 404). Anything without it - a
     * captive portal, a transparent proxy's error page - is "unreachable", not "lost". */
    public const EDGE_HEADER = 'X-Etunnel-Edge';
    public const EDGE_PROBE_INTERVAL = 60.0;      // $edgeProbeInterval in SECONDS, 0 = this
    public const EDGE_PROBE_TIMEOUT = 10.0;        // bounds one probe request
    public const EDGE_PROBE_FIRST_DELAY = 3.0;     // caps the wait before the very first probe
    public const EDGE_PROBE_FAIL_LOG_EVERY = 300.0; // "edge still unreachable" cadence after the transition line
    public const EDGE_LOST_THRESHOLD = 2;          // consecutive marked 404s that close the tunnel

    public readonly string $url;
    public readonly string $hostname;
    /** Server-signed token: pass back as $resume to reclaim the subdomain. */
    public static string $lastResumeToken = '';
    /** Last edge probe result of the newest tunnel: 'unknown' | 'ok' | 'unreachable'. */
    public string $edgeState = 'unknown';
    /** Mirror of the newest tunnel's edgeState (connect() blocks, so this is the
     *  static view an embedder can read from a $onLog callback or after return). */
    public static string $lastEdgeState = 'unknown';
    /** Why the tunnel ended (our close reason, the server's bye reason, 'read closed'). */
    public ?string $closeReason = null;
    private $sock;
    private string $edgeBase = '';
    private float $edgeInterval = self::EDGE_PROBE_INTERVAL;
    private ?float $nextProbe = null;
    private int $edgeLost = 0;
    private float $edgeLastFailLog = 0.0;
    private $onLog = null;

    private function __construct($sock, string $url, string $hostname)
    {
        $this->sock = $sock;
        $this->url = $url;
        $this->hostname = $hostname;
    }

    /** edgeProbeInterval: null/0/'' = EDGE_PROBE_INTERVAL, negative = disabled, otherwise seconds. */
    public static function edgeInterval($v): float
    {
        if ($v === null || $v === '' || !is_numeric($v)) {
            return self::EDGE_PROBE_INTERVAL;
        }
        $f = (float) $v;
        return (is_nan($f) || $f == 0.0) ? self::EDGE_PROBE_INTERVAL : $f;
    }

    /** Edge probe log: the $onLog sink when given, STDERR otherwise (state transitions only). */
    private static function log($onLog, string $msg): void
    {
        if ($onLog !== null) {
            try {
                $onLog($msg);
            } catch (Throwable $e) {
                // a broken sink must not kill the loop
            }
        } elseif (defined('STDERR')) { // CLI: stderr, like the CLI's own "etunnel: ..." lines
            fwrite(STDERR, "etunnel: $msg\n");
        } else { // non-CLI SAPI
            error_log("etunnel: $msg");
        }
    }

    private function initEdge(string $edgeBase, float $edgeInterval, $onLog): void
    {
        $this->edgeBase = $edgeBase;
        $this->edgeInterval = $edgeInterval;
        $this->onLog = $onLog;
        // First probe after min(interval, 3s); null = disabled.
        $this->nextProbe = $edgeInterval >= 0
            ? microtime(true) + min($edgeInterval, self::EDGE_PROBE_FIRST_DELAY) : null;
    }

    /**
     * Edge probe scheduler, called by connect()'s reader loop whenever the socket
     * poll slice expires. Returns true when the tunnel was closed ("edge lost tunnel").
     */
    public function edgeTick(): bool
    {
        if ($this->nextProbe === null || microtime(true) < $this->nextProbe) {
            return false;
        }
        $this->nextProbe = microtime(true) + $this->edgeInterval;
        [$state, $lost, $err] = self::probeEdge(
            ($this->edgeBase !== '' ? $this->edgeBase : $this->url) . self::EDGE_HEALTH_PATH,
            $this->hostname,
            $this->edgeBase !== ''
        );
        $this->edgeLost = $lost ? $this->edgeLost + 1 : 0;
        if ($state !== $this->edgeState) {
            $this->edgeState = $state;
            self::$lastEdgeState = $state;
            if ($state === 'ok') {
                self::log($this->onLog, "edge reachable: {$this->hostname} routes to this tunnel");
            } elseif ($state === 'unreachable') {
                self::log($this->onLog, "edge unreachable: $err (the public URL may not work from this host; tunnel kept)");
                $this->edgeLastFailLog = microtime(true);
            }
        } elseif ($state === 'unreachable' && microtime(true) - $this->edgeLastFailLog >= self::EDGE_PROBE_FAIL_LOG_EVERY) {
            self::log($this->onLog, "edge still unreachable: $err");
            $this->edgeLastFailLog = microtime(true);
        }
        if ($this->edgeLost >= self::EDGE_LOST_THRESHOLD) {
            self::log($this->onLog, "edge does not know this tunnel ({$this->edgeLost} consecutive probes): closing so a reconnect re-lands it");
            $this->close('edge lost tunnel');
            return true;
        }
        return false;
    }

    /**
     * One edge probe, classified per PROTOCOL.md 3a. Returns [state, lost, err];
     * lost is true only for a marked 404 from the edge. Uses curl when present
     * (libcurl honours http_proxy / https_proxy / no_proxy), else the http stream
     * wrapper with the same environment proxies - never the local-service path.
     *
     * @return array{0:string,1:bool,2:string}
     */
    public static function probeEdge(string $url, string $hostname, bool $override): array
    {
        $headers = ['Accept: application/json', 'Cache-Control: no-store', 'User-Agent: etunnel-edge-probe/' . self::VERSION];
        if ($override) {
            // Dial the override, but ask for the tunnel's own hostname: the edge
            // routes (and vouches) by Host, not by IP.
            $headers[] = 'Host: ' . $hostname;
        }
        [$status, $marked, $err] = self::httpGet($url, $headers);
        if ($err !== null) {
            return ['unreachable', false, "etunnel: edge probe: $err"];
        }
        if (!$marked) {
            return ['unreachable', false, sprintf('etunnel: edge probe: %s answered %d without %s (not an etunnel edge)', $hostname, $status, self::EDGE_HEADER)];
        }
        if ($status === 200) {
            return ['ok', false, ''];
        }
        if ($status === 404) {
            return ['unknown', true, "etunnel: edge probe: $hostname: edge reports no tunnel for this hostname"];
        }
        return ['unreachable', false, "etunnel: edge probe: $hostname: unexpected status $status"];
    }

    /** GET with the given header lines; returns [status, markerSeen, error]. */
    private static function httpGet(string $url, array $headers): array
    {
        if (function_exists('curl_init')) {
            $marked = false;
            $ch = curl_init($url);
            curl_setopt_array($ch, [
                CURLOPT_RETURNTRANSFER => true,
                CURLOPT_FOLLOWLOCATION => false,
                CURLOPT_HEADER => false,
                CURLOPT_CONNECTTIMEOUT => (int) self::EDGE_PROBE_TIMEOUT,
                CURLOPT_TIMEOUT => (int) self::EDGE_PROBE_TIMEOUT,
                CURLOPT_HTTPHEADER => $headers,
                // no CURLOPT_PROXY: libcurl then reads http_proxy/https_proxy/no_proxy itself
            ]);
            curl_setopt($ch, CURLOPT_HEADERFUNCTION, static function ($c, $line) use (&$marked): int {
                if (stripos($line, self::EDGE_HEADER . ':') === 0) {
                    $marked = true;
                }
                return strlen($line);
            });
            $body = curl_exec($ch);
            $status = (int) curl_getinfo($ch, CURLINFO_RESPONSE_CODE);
            $err = $body === false ? curl_error($ch) : null;
            unset($ch); // CurlHandle frees itself (curl_close() is deprecated since PHP 8.5)
            return [$status, $marked, $err];
        }
        $opts = ['http' => [
            'method' => 'GET',
            'header' => implode("\r\n", $headers),
            'timeout' => self::EDGE_PROBE_TIMEOUT,
            'ignore_errors' => true,
            'max_redirects' => 0,
        ]];
        $proxy = self::envProxy($url);
        if ($proxy !== null) {
            $opts['http']['proxy'] = $proxy;
        }
        $ctx = stream_context_create($opts);
        // PHP 8.4 deprecates the implicit magic local $http_response_header:
        // declare it first so file_get_contents assigns an existing variable.
        $http_response_header = null;
        $body = @file_get_contents($url, false, $ctx);
        if ($body === false || $http_response_header === null) {
            $e = error_get_last();
            return [0, false, $e['message'] ?? 'request failed'];
        }
        $status = 0;
        $marked = false;
        foreach ($http_response_header as $line) {
            if (preg_match('#^HTTP/[\d.]+\s+(\d+)#', $line, $m)) {
                $status = (int) $m[1];
                continue;
            }
            if (stripos($line, self::EDGE_HEADER . ':') === 0) {
                $marked = true;
            }
        }
        return [$status, $marked, null];
    }

    /** Proxy for $url from the environment (https_proxy/http_proxy/all_proxy, no_proxy honoured), or null. */
    private static function envProxy(string $url): ?string
    {
        $host = (string) parse_url($url, PHP_URL_HOST);
        foreach (preg_split('/\s*,\s*/', (string) getenv('no_proxy')) as $suffix) {
            if ($suffix !== '' && ($suffix === '*' || str_ends_with($host, $suffix))) {
                return null;
            }
        }
        $scheme = (string) parse_url($url, PHP_URL_SCHEME);
        $names = $scheme === 'https' ? ['https_proxy', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']
                                      : ['http_proxy', 'HTTP_PROXY', 'all_proxy', 'ALL_PROXY'];
        foreach ($names as $k) {
            $v = getenv($k);
            if ($v !== false && $v !== '') {
                return $v;
            }
        }
        return null;
    }

    /** Local route (PROTOCOL.md §2): path prefix -> local addr ("host:port"). */
    public static function normalizeRoutes(array $routes): array
    {
        $out = [];
        $seen = [];
        foreach ($routes as $i => $r) {
            $p = $r['prefix'] ?? '';
            if (!is_string($p) || $p === '') {
                throw new InvalidArgumentException("etunnel: route[$i]: prefix is required (use \"/\" for the fallback route)");
            }
            if (($r['addr'] ?? '') === '') {
                throw new InvalidArgumentException("etunnel: route[$i]: addr is required");
            }
            if ($p[0] !== '/') {
                throw new InvalidArgumentException("etunnel: route[$i]: prefix \"$p\" must start with '/'");
            }
            while (strlen($p) > 1 && substr($p, -1) === '/') {
                $p = substr($p, 0, -1);
            }
            if (isset($seen[$p])) {
                throw new InvalidArgumentException("etunnel: route[$i]: duplicate prefix \"$p\"");
            }
            $seen[$p] = true;
            $out[] = ['prefix' => $p, 'addr' => $r['addr'], 'strip' => !empty($r['strip'])];
        }
        usort($out, fn($a, $b) => strlen($b['prefix']) <=> strlen($a['prefix']));
        return $out;
    }

    /** Resolve "path?query": ['addr'=>..,'path'=>..] on hit, null otherwise. */
    public static function routeFor(array $routes, string $pathAndQuery): ?array
    {
        $qi = strpos($pathAndQuery, '?');
        $path = $qi === false ? $pathAndQuery : substr($pathAndQuery, 0, $qi);
        $query = $qi === false ? '' : substr($pathAndQuery, $qi);
        foreach ($routes as $r) {
            $p = $r['prefix'];
            if (!($p === '/' || $path === $p || str_starts_with($path, $p . '/'))) {
                continue;
            }
            $np = $path;
            if ($r['strip'] && $p !== '/') {
                $np = $path === $p ? '/' : substr($path, strlen($p));
            }
            return ['addr' => $r['addr'], 'path' => $np . $query];
        }
        return null;
    }

    public static function connect(string $server, $local, ?string $token = null, ?string $subdomain = null, ?callable $onUrl = null, ?string $resume = null, ?array $routes = null, ?string $edgeProbeUrl = null, $edgeProbeInterval = null, ?callable $onLog = null, ?string $policy = null): self
    {
        $routes = $routes !== null ? self::normalizeRoutes($routes) : null;
        $policyData = null;
        if ($policy !== null && $policy !== '') {
            $policyData = json_decode($policy, true);
            if (json_last_error() !== JSON_ERROR_NONE || !is_array($policyData)) {
                throw new InvalidArgumentException('etunnel: policy must be a JSON object');
            }
        }
        // $local may be null/'' when routes carry every path (the local=null +
        // routes convention of the other SDKs; #430). Without routes a missing
        // $local must not silently target 127.0.0.1:80 (#243 L5).
        if ($local === null || $local === '') {
            if ($routes === null) {
                throw new InvalidArgumentException('etunnel: local address is required (pass a port, or routes)');
            }
            $local = null;
        } elseif (is_numeric($local)) {
            $local = '127.0.0.1:' . $local;
        }
        if ($routes !== null && $routes === []) {
            throw new InvalidArgumentException('etunnel: routes must not be empty');
        }
        $p = parse_url($server);
        $tls = ($p['scheme'] ?? '') === 'wss';
        $host = $p['host'];
        $port = $p['port'] ?? ($tls ? 443 : 80);
        $path = ($p['path'] ?? '/') . (isset($p['query']) ? '?' . $p['query'] : '');

        $ctx = stream_context_create(['ssl' => ['verify_peer' => true, 'verify_peer_name' => true, 'SNI_enabled' => true]]);
        $remote = ($tls ? 'ssl://' : 'tcp://') . $host . ':' . $port;
        $sock = @stream_socket_client($remote, $errno, $errstr, 15, STREAM_CLIENT_CONNECT, $ctx);
        if (!$sock) {
            throw new RuntimeException("etunnel: connect: $errstr");
        }
        stream_set_timeout($sock, 3600);

        $key = base64_encode(random_bytes(16));
        $req = "GET $path HTTP/1.1\r\nHost: $host\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
            . "Sec-WebSocket-Key: $key\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: etunnel-v1\r\n\r\n";
        fwrite($sock, $req);
        $resp = '';
        while (substr($resp, -4) !== "\r\n\r\n") {
            $chunk = fgets($sock, 4096);
            if ($chunk === false) {
                throw new RuntimeException('etunnel: handshake failed');
            }
            $resp .= $chunk;
        }
        if (!str_starts_with($resp, 'HTTP/1.1 101')) {
            throw new RuntimeException('etunnel: websocket rejected');
        }

        $hello = ['type' => 'hello', 'proto' => 1, 'client' => 'etunnel-php/' . self::VERSION, 'version' => self::VERSION];
        if ($token) $hello['token'] = $token;
        if ($subdomain) $hello['subdomain'] = $subdomain;
        if ($resume !== null && $resume !== '') $hello['resume'] = $resume;
        if ($policyData !== null) $hello['policy'] = $policyData;
        self::sendText($sock, json_encode($hello));

        $streams = [];
        $url = null;
        $welcome = null;
        while (true) {
            [$opcode, $payload] = self::recv($sock);
            if ($opcode === 0x1) {
                $m = json_decode($payload, true);
                if (($m['type'] ?? '') === 'welcome') {
                    if (($m['proto'] ?? 1) > 1) {
                        throw new RuntimeException('etunnel: proto_version: server speaks protocol v'
                            . $m['proto'] . '; update the SDK');
                    }
                    $url = $m['url'];
                    $welcome = $m;
                    self::$lastResumeToken = (string)($m['resumeToken'] ?? '');
                    break;
                }
                if (($m['type'] ?? '') === 'error') {
                    throw new RuntimeException("etunnel: {$m['code']}: {$m['message']}");
                }
            }
        }

        $hostname = (string)($welcome['hostname'] ?? (parse_url((string)$url, PHP_URL_HOST) ?? ''));
        $t = new self($sock, $url, $hostname);
        self::$lastEdgeState = 'unknown';
        $t->initEdge($edgeProbeUrl !== null ? rtrim($edgeProbeUrl, '/') : '', self::edgeInterval($edgeProbeInterval), $onLog);
        // PHP is single-threaded: report the URL immediately, then serve.
        if ($onUrl !== null) {
            $onUrl($url);
        }
        // Reader loop (process-level; handle messages sequentially). The socket
        // poll slice (250 ms) lets the edge liveness probe run while the tunnel
        // is idle; a timed-out read keeps its partial bytes in $buf and resumes.
        $buf = '';
        stream_set_timeout($sock, 0, 250_000);
        while (true) {
            [$opcode, $payload] = self::recv($sock, $buf);
            if ($opcode === self::OP_TIMEOUT) {
                if ($t->edgeTick()) {
                    return $t; // "edge lost tunnel": closed above
                }
                continue;
            }
            if ($opcode === null) {
                $t->closeReason ??= 'read closed';
                return $t;
            }
            if ($opcode === 0x1) {
                $m = json_decode($payload, true);
                $type = $m['type'] ?? '';
                if ($type === 'req') {
                    $streams[$m['streamId']] = ['req' => $m, 'body' => ''];
                } elseif ($type === 'ping') {
                    self::sendText($sock, json_encode(['type' => 'pong', 'ts' => $m['ts'] ?? 0]));
                } elseif ($type === 'bye') {
                    $t->closeReason ??= (string)($m['reason'] ?? '');
                    return $t;
                }
            } elseif ($opcode === 0x2 && strlen($payload) >= 9) {
                $kind = ord($payload[0]);
                $sid = unpack('N', substr($payload, 1, 4))[1];
                $n = unpack('N', substr($payload, 5, 4))[1];
                $data = substr($payload, 9, $n);
                if (!isset($streams[$sid])) {
                    continue;
                }
                if ($kind === 0x01) {
                    $streams[$sid]['body'] .= $data;
                } elseif ($kind === 0x02) {
                    $st = $streams[$sid];
                    unset($streams[$sid]);
                    self::serve($sock, $st['req'], $st['body'], $sid, $local, $routes);
                } elseif ($kind === 0x03) {
                    unset($streams[$sid]);
                }
            }
        }
        return $t;
    }

    private static function serve($sock, array $req, string $body, int $sid, ?string $local, ?array $routes = null): void
    {
        $method = $req['method'] ?? 'GET';
        $path = $req['path'] ?? '/';
        $target = $local;
        if ($routes !== null) {
            $hit = self::routeFor($routes, $path);
            if ($hit === null) {
                self::sendText($sock, json_encode(['type' => 'res', 'streamId' => $sid, 'status' => 404,
                    'headers' => ['Content-Type' => ['text/plain; charset=utf-8']]]));
                self::sendBinary($sock, self::frame(0x01, $sid, "404 page not found (no route matches this path)\n"));
                self::sendBinary($sock, self::frame(0x02, $sid, ''));
                return;
            }
            $target = $hit['addr'];
            $path = $hit['path'];
        } elseif ($target === null || $target === '') {
            // Unreachable through connect() (it rejects null without routes);
            // kept as a clean 502 instead of a TypeError in serve().
            self::sendText($sock, json_encode(['type' => 'res', 'streamId' => $sid, 'status' => 502,
                'headers' => ['Content-Type' => ['text/html; charset=utf-8']]]));
            self::sendBinary($sock, self::frame(0x01, $sid, self::localErrorPage('no local target configured')));
            self::sendBinary($sock, self::frame(0x02, $sid, ''));
            return;
        }
        $headers = '';
        // Go parity (sdk/stream.go): the local app should see its public host. The
        // http stream wrapper takes a Host header, so the request's Host is the
        // X-Forwarded-Host the server attached (X-Forwarded-Host is kept too).
        $xfh = '';
        foreach (($req['headers'] ?? []) as $k => $vs) {
            if (strtolower((string)$k) === 'x-forwarded-host' && $xfh === '') {
                $v = is_array($vs) ? reset($vs) : $vs;
                $xfh = trim((string)$v);
            }
            if (in_array(strtolower((string)$k), ['connection', 'transfer-encoding', 'keep-alive', 'upgrade',
                'proxy-connection', 'te', 'trailer', 'content-length', 'host'], true)) {
                continue;
            }
            foreach ((array) $vs as $v) {
                $headers .= "$k: $v\r\n";
            }
        }
        if ($xfh !== '') {
            $headers = "Host: $xfh\r\n" . $headers;
        }
        $opts = ['http' => [
            'method' => $method,
            'header' => trim($headers),
            'ignore_errors' => true,
            'timeout' => 120,
        ]];
        if ($method !== 'GET' && $method !== 'HEAD' && $body !== '') {
            $opts['http']['content'] = $body;
        }
        $ctx = stream_context_create($opts);
        // PHP 8.4 deprecates the implicit magic local $http_response_header:
        // declare it first so file_get_contents assigns an existing variable.
        $http_response_header = null;
        $raw = @file_get_contents("http://{$target}{$path}", false, $ctx);
        if ($raw === false || $http_response_header === null) {
            self::sendText($sock, json_encode(['type' => 'res', 'streamId' => $sid, 'status' => 502,
                'headers' => ['Content-Type' => ['text/html; charset=utf-8']]]));
            self::sendBinary($sock, self::frame(0x01, $sid, self::localErrorPage('request failed')));
            self::sendBinary($sock, self::frame(0x02, $sid, ''));
            return;
        }
        $status = 502;
        $hdrs = [];
        foreach ($http_response_header as $line) {
            if (preg_match('#^HTTP/[\d.]+\s+(\d+)#', $line, $mm)) {
                $status = (int) $mm[1];
                continue;
            }
            [$k, $v] = array_pad(explode(':', $line, 2), 2, '');
            if ($k === '' || $v === '') {
                continue;
            }
            if (!in_array(strtolower($k), ['connection', 'transfer-encoding', 'content-length', 'keep-alive'], true)) {
                $hdrs[trim($k)][] = trim($v);
            }
        }
        $payloadOut = (string) $raw;
        self::sendText($sock, json_encode(['type' => 'res', 'streamId' => $sid, 'status' => $status, 'headers' => $hdrs]));
        for ($i = 0, $n = strlen($payloadOut); $i < $n; $i += MAXP) {
            self::sendBinary($sock, self::frame(0x01, $sid, substr($payloadOut, $i, MAXP)));
        }
        self::sendBinary($sock, self::frame(0x02, $sid, ''));
    }

    // Themed 502 page shown when the local app is down (same HTML as the other SDKs).
    private static function localErrorPage(string $msg): string
    {
        $esc = str_replace(['&', '<', '>'], ['&amp;', '&lt;', '&gt;'], $msg);
        $page = <<<'HTML'
<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>502 - local app down</title>
<style>
:root{--bg:#0b0e14;--panel:#0d1117;--line:#21262d;--fg:#e6edf3;--dim:#8b949e;--green:#3fb950}
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:var(--bg);color:var(--fg);
display:flex;min-height:100vh;align-items:center;justify-content:center;line-height:1.6}
main{max-width:600px;padding:2.5rem 1.5rem;width:100%}
.badge{display:inline-block;border:1px solid rgba(248,81,73,.4);color:#f85149;border-radius:99px;
padding:.2rem .8rem;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;margin-bottom:1.1rem}
h1{font-size:1.6rem;letter-spacing:-.01em;margin-bottom:.4rem}
h1 .g{color:var(--green)}
p{color:var(--dim);font-size:.9rem;margin-bottom:1.4rem}
.panel{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:1.1rem 1.3rem;margin-bottom:1.1rem}
.panel .k{color:var(--dim);font-size:.72rem;text-transform:uppercase;letter-spacing:.08em;margin-bottom:.3rem}
.panel .v{font-size:.9rem;word-break:break-all}
.err{color:#f85149}
.tip{border-left:3px solid var(--green);padding:.8rem 1rem;margin-top:1.2rem;font-size:.82rem;color:var(--dim)}
.tip b{color:var(--fg)}
footer{margin-top:2rem;font-size:.75rem;color:var(--dim)}
footer a{color:#58a6ff;text-decoration:none}
.pulse{display:inline-block;width:.55em;height:.55em;border-radius:50%;background:var(--green);
margin-right:.5em;animation:p 1.2s ease-in-out infinite}
@keyframes p{0%,100%{opacity:1}50%{opacity:.25}}
@media(prefers-reduced-motion:reduce){.pulse{animation:none}}
</style></head><body><main>
<span class="badge">502 local app down</span>
<h1>tunnel up, <span class="g">local app</span> is not</h1>
<p>The tunnel connection is alive, but nothing answered when we knocked.</p>
<div class="panel">
<div class="k">error</div><div class="v err"><!--MSG--></div>
</div>
<div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href="https://etun.uk">etunnel</a></footer>
</main></body></html>
HTML;
        return str_replace('<!--MSG-->', $esc, $page);
    }

    private static function frame(int $kind, int $sid, string $payload): string
    {
        return pack('C', $kind) . pack('N', $sid) . pack('N', strlen($payload)) . $payload;
    }

    private static function sendText($sock, string $s): void
    {
        self::sendFrame($sock, 0x1, $s);
    }

    private static function sendBinary($sock, string $s): void
    {
        self::sendFrame($sock, 0x2, $s);
    }

    private static function sendFrame($sock, int $opcode, string $payload): void
    {
        $mask = random_bytes(4);
        $masked = '';
        $n = strlen($payload);
        for ($i = 0; $i < $n; $i++) {
            $masked .= $payload[$i] ^ $mask[$i % 4];
        }
        $hdr = chr(0x80 | $opcode);
        if ($n < 126) {
            $hdr .= chr(0x80 | $n);
        } elseif ($n < 65536) {
            $hdr .= chr(0x80 | 126) . pack('n', $n);
        } else {
            $hdr .= chr(0x80 | 127) . pack('J', $n);
        }
        fwrite($sock, $hdr . $mask . $masked);
    }

    /** recv() result when the socket poll slice expired without a full frame. */
    private const OP_TIMEOUT = -1;

    /**
     * @return array{0:?int,1:?string} opcode+payload, [null,null] on close,
     *         [self::OP_TIMEOUT,null] when nothing arrived in the poll slice
     *         (partial bytes stay in $buf for the next call)
     */
    private static function recv($sock, ?string &$buf = null): array
    {
        $buf ??= '';
        $read = function (int $n) use ($sock, &$buf): ?string {
            while (strlen($buf) < $n) {
                $b = fread($sock, $n - strlen($buf));
                if ($b === false || $b === '') {
                    $meta = stream_get_meta_data($sock);
                    if (!empty($meta['timed_out'])) {
                        return null; // poll slice over: keep what we have, resume later
                    }
                    throw new RuntimeException('etunnel: eof');
                }
                $buf .= $b;
            }
            $out = substr($buf, 0, $n);
            $buf = substr($buf, $n);
            return $out;
        };
        try {
            $h = $read(2);
            if ($h === null) {
                return [self::OP_TIMEOUT, null];
            }
            $opcode = ord($h[0]) & 0x0F;
            $masked = (ord($h[1]) & 0x80) !== 0;
            $len = ord($h[1]) & 0x7F;
            if ($len === 126) {
                $b = $read(2);
                if ($b === null) {
                    return [self::OP_TIMEOUT, null];
                }
                $len = unpack('n', $b)[1];
            } elseif ($len === 127) {
                $b = $read(8);
                if ($b === null) {
                    return [self::OP_TIMEOUT, null];
                }
                $len = unpack('J', $b)[1];
            }
            $mask = '';
            if ($masked) {
                $mask = $read(4);
                if ($mask === null) {
                    return [self::OP_TIMEOUT, null];
                }
            }
            $payload = '';
            if ($len) {
                $payload = $read($len);
                if ($payload === null) {
                    return [self::OP_TIMEOUT, null];
                }
            }
            if ($masked) {
                $out = '';
                for ($i = 0; $i < $len; $i++) {
                    $out .= $payload[$i] ^ $mask[$i % 4];
                }
                $payload = $out;
            }
            if ($opcode === 0x8) {
                return [null, null];
            }
            if ($opcode === 0x9) { // ping -> pong
                self::sendFrame($sock, 0xA, $payload);
                return self::recv($sock, $buf);
            }
            if ($opcode === 0xA) { // pong
                return self::recv($sock, $buf);
            }
            return [$opcode, $payload];
        } catch (RuntimeException) {
            return [null, null];
        }
    }

    /** Sends `bye` with $reason and closes the socket (no-op once the tunnel ended). */
    public function close(string $reason = 'client closed'): void
    {
        if ($this->closeReason !== null) {
            return;
        }
        $this->closeReason = $reason;
        @self::sendText($this->sock, json_encode(['type' => 'bye', 'reason' => $reason]));
        @fclose($this->sock);
    }
}

// CLI entry. Two legitimate ways to run this file (and only these):
//   1. directly:  php etunnel.php 3000 / php vendor/ggcode/etunnel/sdks/php/etunnel.php
//   2. through Composer's bin proxy (vendor/bin/etunnel.php), which `include`s
//      this file after setting $GLOBALS['_composer_bin_dir'] (Composer's
//      documented contract for bins). $argv[0] is then the proxy path, not
//      this file - the old guard only compared realpath($argv[0]) with
//      __FILE__, so the proxy exited silently with status 0 (#430).
// Merely being autoloaded (composer autoload.files) into another program must
// never start the CLI: its $argv[0] is neither this file nor our proxy.
$argv0 = $argv[0] ?? '';
$runDirectly = PHP_SAPI === 'cli' && $argv0 !== '' && realpath($argv0) === __FILE__;
$runViaComposerBin = PHP_SAPI === 'cli' && $argv0 !== ''
    && isset($GLOBALS['_composer_bin_dir'])
    && realpath($argv0) === realpath($GLOBALS['_composer_bin_dir'] . DIRECTORY_SEPARATOR . basename(__FILE__));
if ($runDirectly || $runViaComposerBin) {
    $server = getenv('ETUNNEL_SERVER') ?: 'wss://t.etun.uk/tunnel';
    $local = $argv[1] ?? getenv('ETUNNEL_LOCAL') ?? '3000';
    $reconnect = getenv('ETUNNEL_RECONNECT') !== '0';

    // PHP is single-threaded and blocks inside connect()'s stream read, where a
    // pcntl handler is never dispatched (the EINTR that a signal causes is
    // swallowed by the read) - installing one would make SIGINT/SIGTERM
    // un-killable and the CLI would reconnect forever. Keep the default
    // disposition instead: the process terminates and does not reconnect.
    $attempt = 0;
    $resume = '';
    while (true) {
        try {
            // connect() reports the URL through $onUrl, then serves until the
            // connection ends (bye, close or EOF) and returns. Edge liveness probe
            // (PROTOCOL.md 3a): ETUNNEL_EDGE_PROBE_INTERVAL (seconds; 0 = 60,
            // negative = off) and ETUNNEL_EDGE_PROBE_URL, like the other ETUNNEL_* vars.
            $edgeInterval = getenv('ETUNNEL_EDGE_PROBE_INTERVAL');
            Etunnel::connect($server, $local, getenv('ETUNNEL_TOKEN') ?: null, getenv('ETUNNEL_SUBDOMAIN') ?: null,
                function (string $u): void {
                    fwrite(STDOUT, "TUNNEL_URL: {$u}\n");
                    fflush(STDOUT);
                }, $resume, null,
                getenv('ETUNNEL_EDGE_PROBE_URL') ?: null,
                $edgeInterval === false ? null : $edgeInterval,
                null, getenv('ETUNNEL_POLICY') ?: null);
            if (Etunnel::$lastResumeToken !== '') $resume = Etunnel::$lastResumeToken;
            $attempt = 0;
            if (!$reconnect) {
                break;
            }
            fwrite(STDERR, "etunnel: connection lost\n");
        } catch (RuntimeException $e) {
            fwrite(STDERR, $e->getMessage() . "\n");
            if (!$reconnect) {
                exit(1);
            }
        }

        // 500ms doubling, capped at 30s, +-20% jitter.
        $base = min(0.5 * (2 ** $attempt), 30.0);
        $delay = $base * (0.8 + (mt_rand() / mt_getrandmax()) * 0.4);
        $attempt++;
        fwrite(STDERR, sprintf("etunnel: reconnecting in %.1fs\n", $delay));
        usleep((int) round($delay * 1_000_000));
    }
}

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
//   $creds = Etunnel::login('https://t.etun.uk');   // opens the browser
//   // -> ['api_token'=>..., 'subdomains'=>[...], 'plan'=>..., 'expires_at'=>0]
// Binds a random 127.0.0.1 port, waits for the one-time code on /callback
// (10-minute budget), exchanges it. Persist the result and pass api_token
// as the $token argument of future Etunnel::connect calls.
final class EtunnelLogin {
    public static function login(string $server, ?callable $openBrowser = null, int $timeout = 600): array {
        $base = rtrim($server, '/');
        if ($base === '') throw new RuntimeException('etunnel: login: server required');

        $sock = @stream_socket_server('tcp://127.0.0.1:0', $errno, $errstr);
        if (!$sock) throw new RuntimeException("etunnel: login: bind loopback failed: $errstr");
        $name = stream_socket_get_name($sock, false);
        $port = (int)substr($name, strrpos($name, ':') + 1);

        // Fire the browser side first, then block on the single callback.
        $start = self::post($base . '/auth/cli/start', ['redirect_uri' => "http://127.0.0.1:{$port}/callback"]);
        if (empty($start['auth_url']) || empty($start['device_code'])) {
            fclose($sock);
            throw new RuntimeException('etunnel: login: empty start payload');
        }
        $open = $openBrowser ?: function (string $u): bool {
            $cmd = PHP_OS_FAMILY === 'Darwin' ? 'open' : (PHP_OS_FAMILY === 'Windows' ? 'start ""' : 'xdg-open');
            return (PHP_OS_FAMILY === 'Windows') ? pclose(popen("start \"\" " . escapeshellarg($u), 'r')) === 0
                                                 : (PHP_OS_FAMILY === 'Darwin' ? @system(escapeshellcmd('open') . ' ' . escapeshellarg($u) . ' >/dev/null 2>&1') !== false
                                                 : @system('xdg-open ' . escapeshellarg($u) . ' >/dev/null 2>&1') !== false);
        };
        $opened = false;
        try { $opened = (bool)$open($start['auth_url']); } catch (Throwable $t) { $opened = false; }
        if (!$opened) fwrite(STDERR, "etunnel: authorize in your browser: {$start['auth_url']}\n");

        $deadline = time() + $timeout;
        $code = '';
        while (time() < $deadline) {
            $client = @stream_socket_accept($sock, 1.0);
            if (!$client) continue;
            $req = fread($client, 4096);
            if (preg_match('#GET /callback\?[^\s]*code=([^&\s]+)#', $req, $m)) $code = urldecode($m[1]);
            $body = '<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>';
            fwrite($client, "HTTP/1.0 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: " . strlen($body) . "\r\nConnection: close\r\n\r\n" . $body);
            fclose($client);
            if ($code !== '') break;
        }
        fclose($sock);
        if ($code === '') throw new RuntimeException('etunnel: login timed out');

        $creds = self::post($base . '/auth/cli/exchange', ['device_code' => $start['device_code'], 'code' => $code]);
        if (empty($creds['api_token'])) throw new RuntimeException('etunnel: login: no api_token in exchange response');
        return $creds;
    }

    private static function post(string $url, array $payload): array {
        $ctx = stream_context_create(['http' => [
            'method' => 'POST', 'header' => "Content-Type: application/json\r\n",
            'content' => json_encode($payload), 'timeout' => 30, 'ignore_errors' => true,
        ]]);
        $raw = @file_get_contents($url, false, $ctx);
        if ($raw === false) throw new RuntimeException("etunnel: login: request to $url failed");
        $j = json_decode($raw, true);
        if (!is_array($j)) throw new RuntimeException("etunnel: login: bad response from $url: " . substr($raw, 0, 200));
        return $j;
    }
}
