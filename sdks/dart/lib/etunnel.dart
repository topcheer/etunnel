/// etunnel SDK for Dart: expose a local service through an etunnel server.
///
/// Embed: `final t = await Etunnel.connect(...)` (see README "Embed");
/// CLI: `dart run etunnel.dart 3000` (root wrapper) or `dart run etunnel`.
// etunnel SDK for Dart (dart:io only, zero dependencies).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
//
// Run: dart run etunnel.dart 3000
import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

/// SDK version reported in hello.version (stamped by scripts/bump-release.py).
const String version = '1.7.57';

const int MAXP = 32768;

// #243 M2: Go-parity resource limits (sdk/stream.go: maxClientStreams=256,
// SetReadLimit(128KiB)). A hostile or buggy server must not be able to OOM
// the client: refuse streams over the cap with an RST, RST a stream whose
// buffered request body passes maxStreamBody, drop the socket on a message
// above the read limit.
const int maxStreams = 256;
const int maxStreamBody = 16 * 1024 * 1024;
const int maxWsMsg = 128 * 1024;
// #243 M3: client-side keepalive (Go pingLoop parity) - ping every 30s and
// drop the tunnel when neither pongs nor traffic arrive for 150s; without it
// a NAT blackhole keeps the client believing the tunnel is alive.
const Duration pingInterval = Duration(seconds: 30);
const Duration pingDeadline = Duration(seconds: 150);
// PROTOCOL.md 3a: edge liveness probe (Go sdk/edge.go parity). ping/pong only
// proves the control socket is alive; the public hostname can stop routing
// while the socket stays up. The tunnel probes its own URL periodically and
// publishes edgeState; only the edge itself saying "no tunnel for this
// hostname" twice in a row closes the tunnel (reason 'edge lost tunnel') so a
// supervisor re-lands it. An unreachable edge keeps the tunnel.
const String edgeHealthPath = '/.well-known/etunnel-health';
const String edgeHeader = 'X-Etunnel-Edge';
const Duration defaultEdgeProbeInterval = Duration(seconds: 60);
const Duration edgeProbeTimeout = Duration(seconds: 10);
const Duration edgeProbeFirstDelay = Duration(seconds: 3);
const Duration edgeProbeFailLogEvery = Duration(minutes: 5);
const int edgeLostThreshold = 2;

/// What the last edge probe established about the public hostname.
enum EdgeState {
  /// No probe has completed yet (fresh tunnel, or probes disabled).
  unknown,
  /// The edge answered for this tunnel's hostname.
  ok,
  /// The probe did not reach an etunnel edge from this host (offline, DNS,
  /// captive portal, proxy). Visitors may still be fine - the tunnel stays up.
  unreachable,
}

Uint8List frame(int kind, int id, List<int> payload) {
  final b = BytesBuilder();
  b.addByte(kind);
  b.add([
    (id >> 24) & 0xFF, (id >> 16) & 0xFF, (id >> 8) & 0xFF, id & 0xFF,
    (payload.length >> 24) & 0xFF, (payload.length >> 16) & 0xFF,
    (payload.length >> 8) & 0xFF, payload.length & 0xFF,
  ]);
  b.add(payload);
  return b.toBytes();
}

const HOP = {'connection', 'proxy-connection', 'keep-alive', 'proxy-authenticate',
  'proxy-authorization', 'te', 'trailer', 'transfer-encoding', 'upgrade',
  'content-length', 'host'};

/// Local route (PROTOCOL.md §2): path prefix -> local addr ("host:port").
class Route {
  final String prefix, addr;
  final bool strip;
  const Route(this.prefix, this.addr, {this.strip = false});
}

class Etunnel {
  final WebSocket ws;
  final HttpClient http = HttpClient();
  final String? host; // null when routes are used exclusively
  final int port;
  final List<Route>? routes;
  final _streams = <int, _StreamBuf>{};
  final _url = Completer<String>();
  bool _closed = false;
  DateTime _lastPong = DateTime.now(); // #243 M3: last pong from the server
  DateTime _lastActivity = DateTime.now(); // #243 M3: last inbound ws message
  Timer? _pinger; // #243 M3: keepalive timer
  // PROTOCOL.md 3a: edge liveness probe.
  /// Probe base URL override (null/'' = the public `url` from welcome). When
  /// set, it is dialled but the request still carries Host: <hostname>.
  final String? edgeProbeUrl;
  /// Probe cadence: zero = 60s default, negative = disabled.
  final Duration edgeProbeInterval;
  // The platform's default HTTP path (dart:io HttpClient), not the
  // local-service client: the probe must see what a local browser would see.
  final HttpClient _edgeHttp = HttpClient();
  EdgeState _edgeState = EdgeState.unknown;
  /// Result of the most recent edge probe.
  EdgeState get edgeState => _edgeState;
  String? hostname; // from welcome: the Host the edge routes by
  /// Why the tunnel was closed: our own close(reason) or the server's bye.
  String closeReason = '';

  Etunnel._(this.ws, this.host, this.port, this.routes,
      {this.edgeProbeUrl, this.edgeProbeInterval = Duration.zero}) {
    // onError: a decode/desync failure used to surface as an unhandled async
    // error and kill the isolate; log it and drop the connection instead
    // (#53 LOW).
    ws.listen(_onMessage, onDone: () {
      _closed = true;
      _pinger?.cancel();
      _edgeHttp.close(); // the probe client must not outlive the tunnel
    }, onError: (Object e) {
      stderr.writeln('etunnel: connection error: $e');
      _closed = true;
      _pinger?.cancel();
      try {
        ws.close();
      } catch (_) {/* already closed */}
    });
    // #243 M3: keepalive loop - ping every 30s; when neither a pong nor any
    // traffic has been seen for 150s the tunnel is dead (NAT blackhole) and
    // the socket is torn down so the supervisor can reconnect.
    _pinger = Timer.periodic(pingInterval, (_) {
      if (_closed) {
        _pinger?.cancel();
        return;
      }
      _send(jsonEncode({'type': 'ping', 'ts': DateTime.now().millisecondsSinceEpoch ~/ 1000}));
      final now = DateTime.now();
      if (now.difference(_lastPong) > pingDeadline &&
          now.difference(_lastActivity) > pingDeadline) {
        stderr.writeln('etunnel: ping timeout');
        close('ping timeout');
      }
    });
  }

  /// Validate + compile a route table: trims trailing slashes ("/" stays),
  /// rejects duplicates and malformed prefixes, sorts longest-first.
  static List<Route> normalizeRoutes(List<Route> routes) {
    final out = <Route>[];
    final seen = <String>{};
    for (var i = 0; i < routes.length; i++) {
      final r = routes[i];
      if (r.prefix.isEmpty) {
        throw ArgumentError('etunnel: route[$i]: prefix is required (use "/" for the fallback route)');
      }
      if (r.addr.isEmpty) throw ArgumentError('etunnel: route[$i]: addr is required');
      if (!r.prefix.startsWith('/')) {
        throw ArgumentError("etunnel: route[$i]: prefix \"${r.prefix}\" must start with '/'");
      }
      var p = r.prefix;
      while (p.length > 1 && p.endsWith('/')) p = p.substring(0, p.length - 1);
      if (seen.contains(p)) throw ArgumentError('etunnel: route[$i]: duplicate prefix "$p"');
      seen.add(p);
      out.add(Route(p, r.addr, strip: r.strip));
    }
    out.sort((a, b) => b.prefix.length - a.prefix.length);
    return out;
  }

  /// Resolve "path?query" (segment boundaries; strip keeps the query
  /// byte-for-byte). null when nothing matches.
  static ({String addr, String path})? routeFor(List<Route> routes, String pathAndQuery) {
    final qi = pathAndQuery.indexOf('?');
    final path = qi >= 0 ? pathAndQuery.substring(0, qi) : pathAndQuery;
    final query = qi >= 0 ? pathAndQuery.substring(qi) : '';
    for (final r in routes) {
      if (!(r.prefix == '/' || path == r.prefix || path.startsWith('${r.prefix}/'))) continue;
      var p = path;
      if (r.strip && r.prefix != '/') p = path == r.prefix ? '/' : path.substring(r.prefix.length);
      return (addr: r.addr, path: p + query);
    }
    return null;
  }

  static Future<Etunnel> connect(String server, String? local,
      {String? token, String? subdomain, String? resume, String? policy, List<Route>? routes,
      String? edgeProbeUrl, Duration edgeProbeInterval = Duration.zero}) async {
    final norm = routes != null ? normalizeRoutes(routes) : null;
    Map<String, dynamic>? policyObj;
    if (policy != null && policy.isNotEmpty) {
      final v = jsonDecode(policy);
      if (v is! Map<String, dynamic>) {
        throw ArgumentError('etunnel: policy must be a JSON object');
      }
      policyObj = v;
    }
    if (norm != null && norm.isEmpty) {
      throw ArgumentError('etunnel: routes must not be empty');
    }
    final (host, port) = local != null ? _parseLocal(local) : (null, 0);
    final ws = await WebSocket.connect(server, protocols: ['etunnel-v1']);
    final et = Etunnel._(ws, host, port, norm,
        edgeProbeUrl: edgeProbeUrl, edgeProbeInterval: edgeProbeInterval);
    ws.add(jsonEncode({
      'type': 'hello', 'proto': 1, 'version': version,
      if (subdomain != null) 'subdomain': subdomain,
      if (token != null) 'token': token,
      if (resume != null && resume.isNotEmpty) 'resume': resume,
      if (policyObj != null) 'policy': policyObj,
      'client': 'etunnel-dart/$version',
    }));
    // #243 M4: a failed handshake must not leave a zombie socket behind:
    // the listener is already installed, so an unclosed ws keeps serving
    // a tunnel the caller believes failed.
    try {
      await et._url.future.timeout(const Duration(seconds: 15));
    } catch (e) {
      try { await ws.close(); } catch (_) {}
      rethrow;
    }
    return et;
  }

  static (String, int) _parseLocal(String local) {
    if (RegExp(r'^\d+$').hasMatch(local)) return ('127.0.0.1', int.parse(local));
    final i = local.lastIndexOf(':');
    return (local.substring(0, i), int.parse(local.substring(i + 1)));
  }

  String? url;
  /// True once the tunnel is closed (socket gone, bye, or close()).
  bool get closed => _closed;
  /// Server-signed token from the welcome message; feeding it back on the next
  /// connect keeps the same subdomain instead of a fresh random one.
  String? resumeToken;

  void _onMessage(Object? msg) {
    _lastActivity = DateTime.now(); // #243 M3
    if (msg is String) {
      // #243 M2: 128KiB read limit - control JSON is small and frames cap at
      // 32KiB, so a bigger ws message is a protocol violation (Go tears the
      // socket down via SetReadLimit).
      if (msg.length > maxWsMsg) {
        stderr.writeln('etunnel: read limit exceeded, dropping connection');
        _closed = true;
        _pinger?.cancel();
        ws.close();
        return;
      }
      // #243 M1: malformed text frames are ignored (Go parity), never
      // crash the isolate with an unhandled jsonDecode error.
      final Map<String, dynamic> m;
      try {
        m = jsonDecode(msg) as Map<String, dynamic>;
      } catch (_) {
        return;
      }
      switch (m['type']) {
        case 'welcome':
          // #338: PROTOCOL.md section 3 both-sides version gate - reject
          // newer protocols loudly; missing proto = v1.
          final pv = (m['proto'] as num?) ?? 1;
          if (pv > 1) {
            try { ws.close(); } catch (_) {}
            if (!_url.isCompleted) {
              _url.completeError(Exception('etunnel: proto_version: server speaks protocol v$pv; update the SDK'));
            }
            return; // sync handler: no await here (close is fire-and-forget)
          }
          url = m['url'] as String;
          hostname = (m['hostname'] as String?) ?? Uri.tryParse(url!)?.host ?? '';
          resumeToken = (m['resumeToken'] as String?) ?? resumeToken;
          // #243 M4: a late welcome after a timeout used to hit an already
          // completed completer and throw StateError.
          if (!_url.isCompleted) _url.complete(url!);
          _startEdgeProbe(); // PROTOCOL.md 3a: first probe ~3s after welcome
        case 'error':
          if (!_url.isCompleted) {
            _url.completeError('etunnel: ${m['code']}: ${m['message'] ?? ''}');
          }
        case 'req':
          final sid = m['streamId'] as int;
          // #243 M2: refuse a replayed live id or a stream beyond the cap
          // (Go registerClientStream parity) and tell the server with an RST.
          if (_streams.containsKey(sid) || _streams.length >= maxStreams) {
            _send(frame(0x03, sid, []));
            return;
          }
          _streams[sid] = _StreamBuf(m);
        case 'ping':
          _send(jsonEncode({'type': 'pong', 'ts': m['ts'] ?? 0}));
        case 'pong':
          _lastPong = DateTime.now(); // #243 M3
        case 'bye':
          _closed = true;
          closeReason = (m['reason'] as String?) ?? 'server closed';
          _pinger?.cancel();
          ws.close();
      }
      return;
    }
    final b = msg is List<int> ? Uint8List.fromList(msg) : msg as Uint8List;
    // #243 M2: 128KiB read limit (see the text-frame branch above).
    if (b.length > maxWsMsg) {
      stderr.writeln('etunnel: read limit exceeded, dropping connection');
      _closed = true;
      _pinger?.cancel();
      ws.close();
      return;
    }
    if (b.length < 9) return;
    final kind = b[0];
    final sid = (b[1] << 24) | (b[2] << 16) | (b[3] << 8) | b[4];
    final n = (b[5] << 24) | (b[6] << 16) | (b[7] << 8) | b[8];
    // A truncated frame (n beyond the actual payload) used to raise an
    // unhandled RangeError here (#53 MED); clamp like the C#/Elixir SDKs.
    final payloadEnd = 9 + n > b.length ? b.length : 9 + n;
    final payload = b.sublist(9, payloadEnd);
    final st = _streams[sid];
    if (st == null) return;
    switch (kind) {
      case 0x01:
        // #243 M2: bound the buffered request body; over the limit the
        // stream is refused with an RST instead of buffering the server
        // into our RAM.
        st.size += payload.length;
        if (st.size > maxStreamBody) {
          _streams.remove(sid);
          _send(frame(0x03, sid, []));
          return;
        }
        st.body.add(payload);
      case 0x02:
        _streams.remove(sid);
        _serve(st, sid);
      case 0x03: _streams.remove(sid);
    }
  }

  /// ws.add on a closed sink throws StateError; every outbound send goes
  /// through here so a drop mid-serve cannot kill the isolate (#53 LOW).
  void _send(Object data) {
    try {
      ws.add(data);
    } on StateError {
      // connection already gone; nothing to deliver
    }
  }

  Future<void> _serve(_StreamBuf st, int sid) async {
    final req = st.req;
    final method = req['method'] as String? ?? 'GET';
    var path = req['path'] as String? ?? '/';
    try {
      var authority = '$host:$port';
      if (routes != null) {
        final hit = routeFor(routes!, path);
        if (hit == null) {
          _send(jsonEncode({'type': 'res', 'streamId': sid, 'status': 404,
            'headers': {'Content-Type': ['text/plain; charset=utf-8']}}));
          _send(frame(0x01, sid, utf8.encode('404 page not found (no route matches this path)\n')));
          _send(frame(0x02, sid, []));
          return;
        }
        authority = hit.addr;
        path = hit.path;
      }
      // #417 E26: `path` is the raw request target (may carry "?query" and
      // already-percent-encoded bytes). Uri.http(path:) would encode the "?"
      // (local service saw /x%3Fy=1) and double-encode "%20" (saw /a%2520b).
      // Parse the whole target instead: existing escapes pass through, only raw
      // bytes that are invalid in a URI get encoded, and "?"/"="/"&" survive.
      Uri target;
      try {
        target = Uri.parse('http://$authority$path');
      } on FormatException {
        final qi = path.indexOf('?');
        target = qi >= 0
            ? Uri.http(authority, path.substring(0, qi)).replace(query: path.substring(qi + 1))
            : Uri.http(authority, path);
      }
      final rq = await http.openUrl(method, target);
      (req['headers'] as Map<String, dynamic>? ?? {}).forEach((k, vs) {
        if (HOP.contains(k.toLowerCase())) return;
        for (final v in vs) rq.headers.add(k, v.toString());
      });
      // Restore the original public host (X-Forwarded-Host from the server):
      // dart:io lets us set Host, so the local service sees its public name and
      // absolute URLs / Origin same-origin checks work through the tunnel (Go
      // SDK parity, sdk/stream.go). X-Forwarded-Host itself is kept above.
      final xfh = (req['headers'] as Map<String, dynamic>?)?['X-Forwarded-Host'];
      if (xfh is List && xfh.isNotEmpty && '${xfh.first}'.isNotEmpty) {
        rq.headers.set(HttpHeaders.hostHeader, '${xfh.first}');
      }
      if (method != 'GET' && method != 'HEAD' && st.body.isNotEmpty) {
        rq.add(st.body.takeBytes());
      }
      await rq.flush();
      final rs = await rq.close();
      final hdrs = <String, List<String>>{};
      rs.headers.forEach((k, vs) {
        if (!HOP.contains(k.toLowerCase())) hdrs[k] = vs;
      });
      _send(jsonEncode({'type': 'res', 'streamId': sid, 'status': rs.statusCode, 'headers': hdrs}));
      final body = await rs.fold<BytesBuilder>(BytesBuilder(), (b, d) { b.add(d); return b; }).then((b) => b.toBytes());
      for (var i = 0; i < body.length; i += MAXP) {
        _send(frame(0x01, sid, body.sublist(i, i + MAXP > body.length ? body.length : i + MAXP)));
      }
      _send(frame(0x02, sid, []));
    } catch (e) {
      _send(jsonEncode({'type': 'res', 'streamId': sid, 'status': 502,
        'headers': {'Content-Type': ['text/html; charset=utf-8']}}));
      _send(frame(0x01, sid, utf8.encode(_localErrorPage(e))));
      _send(frame(0x02, sid, []));
    }
  }

  // Themed 502 page shown when the local app is down (same HTML as the other SDKs).
  String _localErrorPage(Object error) {
    final esc = '$error'
        .replaceAll('&', '&amp;')
        .replaceAll('<', '&lt;')
        .replaceAll('>', '&gt;');
    return '''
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
<div class="k">error</div><div class="v err">$esc</div>
</div>
<div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href="https://etun.uk">etunnel</a></footer>
</main></body></html>''';
  }

  void close([String reason = 'client closed']) {
    if (_closed) return;
    _closed = true;
    closeReason = reason;
    _pinger?.cancel();
    _send(jsonEncode({'type': 'bye', 'reason': reason}));
    ws.close();
    http.close(); // the client and its sockets must not outlive the tunnel (#53 MED)
    _edgeHttp.close();
  }

  // --- edge liveness probe (PROTOCOL.md 3a) ---

  /// Starts the probe loop; it ends with the tunnel (`_closed` flips on every
  /// teardown path, and the probe client is closed with the socket).
  void _startEdgeProbe() {
    if (edgeProbeInterval.isNegative) return; // negative disables
    final interval = edgeProbeInterval == Duration.zero
        ? defaultEdgeProbeInterval
        : edgeProbeInterval;
    unawaited(_edgeProbeLoop(interval));
  }

  Future<void> _edgeProbeLoop(Duration interval) async {
    var delay = interval < edgeProbeFirstDelay ? interval : edgeProbeFirstDelay;
    var lost = 0;
    var lastFailLog = DateTime.fromMillisecondsSinceEpoch(0);
    while (!_closed) {
      await Future<void>.delayed(delay);
      if (_closed) return;
      delay = interval;
      final r = await _probeEdge();
      if (_closed) return; // torn down mid-probe: nothing to report
      lost = r.tunnelLost ? lost + 1 : 0;
      final now = DateTime.now();
      if (r.state != _edgeState) {
        _edgeState = r.state;
        switch (r.state) {
          case EdgeState.ok:
            stderr.writeln('etunnel: edge reachable: $hostname routes to this tunnel');
          case EdgeState.unreachable:
            stderr.writeln('etunnel: edge unreachable: ${r.error} (the public URL may not work from this host; tunnel kept)');
            lastFailLog = now;
          case EdgeState.unknown:
            break;
        }
      } else if (r.state == EdgeState.unreachable &&
          now.difference(lastFailLog) >= edgeProbeFailLogEvery) {
        stderr.writeln('etunnel: edge still unreachable: ${r.error}');
        lastFailLog = now;
      }
      if (lost >= edgeLostThreshold) {
        stderr.writeln('etunnel: edge does not know this tunnel ($lost consecutive probes): closing so a reconnect re-lands it');
        close('edge lost tunnel');
        return;
      }
    }
  }

  /// One probe, classified: tunnelLost only for a marked 404 from the edge;
  /// every other failure is unreachable.
  Future<({EdgeState state, bool tunnelLost, String error})> _probeEdge() async {
    final base = (edgeProbeUrl ?? '').replaceAll(RegExp(r'/+$'), '');
    final host = hostname ?? '';
    try {
      final rq = await _edgeHttp.getUrl(Uri.parse('${base.isEmpty ? url : base}$edgeHealthPath'));
      rq.headers.set(HttpHeaders.acceptHeader, 'application/json');
      rq.headers.set(HttpHeaders.cacheControlHeader, 'no-store');
      rq.headers.set(HttpHeaders.userAgentHeader, 'etunnel-edge-probe/$version');
      if (base.isNotEmpty) {
        // Dial the override, but ask for the tunnel's own hostname: the edge
        // routes (and vouches) by Host, not by IP.
        rq.headers.set(HttpHeaders.hostHeader, host);
      }
      final rs = await rq.close().timeout(edgeProbeTimeout, onTimeout: () {
        rq.abort();
        throw TimeoutException('request timed out after ${edgeProbeTimeout.inSeconds}s', edgeProbeTimeout);
      });
      // Drain a bounded slice of the body so the connection can be reused; the
      // answer's meaning is in the status + marker, not the body.
      await rs.take(4096).drain<void>().timeout(edgeProbeTimeout);
      final marked = rs.headers.value(edgeHeader);
      if (marked == null || marked.isEmpty) {
        return (state: EdgeState.unreachable, tunnelLost: false,
            error: 'etunnel: edge probe: $host answered ${rs.statusCode} without $edgeHeader (not an etunnel edge)');
      }
      switch (rs.statusCode) {
        case 200:
          return (state: EdgeState.ok, tunnelLost: false, error: '');
        case 404:
          return (state: EdgeState.unknown, tunnelLost: true,
              error: 'etunnel: edge probe: $host: edge reports no tunnel for this hostname');
        default:
          return (state: EdgeState.unreachable, tunnelLost: false,
              error: 'etunnel: edge probe: $host: unexpected status ${rs.statusCode}');
      }
    } catch (e) {
      return (state: EdgeState.unreachable, tunnelLost: false, error: 'etunnel: edge probe: $e');
    }
  }
}

class _StreamBuf {
  final Map<String, dynamic> req;
  final BytesBuilder body = BytesBuilder();
  int size = 0; // #243 M2: buffered request-body byte count
  _StreamBuf(this.req);
}

int _backoffMs(int attempt) {
  // 500ms, 1s, 2s, ... capped at 30s, then ±20% jitter.
  final base = (500 * (1 << (attempt > 6 ? 6 : attempt))).clamp(0, 30000);
  final pct = 800 + DateTime.now().microsecondsSinceEpoch % 401; // 800..1200‰
  return base * pct ~/ 1000;
}

/// CLI entry (`dart run etunnel.dart 3000`, `bin/etunnel.dart`). The library
/// lives here so `import 'package:etunnel/etunnel.dart'` resolves on pub.dev.
Future<void> run(List<String> args) async {
  const String kDefaultServer = String.fromEnvironment(
        'ETUNNEL_DEFAULT_SERVER',
        defaultValue: 'wss://t.etun.uk/tunnel');
    final server = Platform.environment['ETUNNEL_SERVER'] ?? kDefaultServer;
  final local = args.isNotEmpty ? args[0] : Platform.environment['ETUNNEL_LOCAL'] ?? '3000';
  final token = Platform.environment['ETUNNEL_TOKEN'];
  final subdomain = Platform.environment['ETUNNEL_SUBDOMAIN'];
  // ETUNNEL_RECONNECT=0 restores the one-shot behaviour.
  final reconnect = Platform.environment['ETUNNEL_RECONNECT'] != '0';

  // Ctrl-C / SIGTERM stop the supervisor: the tunnel is closed and no
  // reconnection is attempted.
  var stopped = false;
  final done = Completer<void>(); // unblocks the one-shot wait on a signal
  Etunnel? current;
  final signals = <StreamSubscription<ProcessSignal>>[];
  for (final sig in [ProcessSignal.sigint, ProcessSignal.sigterm]) {
    try {
      signals.add(sig.watch().listen((_) {
        stopped = true;
        if (!done.isCompleted) done.complete(); // else the one-shot await hangs forever
        try {
          current?.close(); // unblocks ws.done so the loop can exit
        } catch (_) {
          // socket already gone; nothing left to close
        }
      }));
    } catch (_) {
      // signals are not supported on every platform
    }
  }

  var attempt = 0;
  // Carried across drops so a reconnect reclaims the same subdomain.
  String? resume;
  while (!stopped) {
    try {
      final t = await Etunnel.connect(server, local,
          token: token, subdomain: subdomain, resume: resume);
      current = t;
      resume = t.resumeToken ?? resume;
      print('TUNNEL_URL: ${t.url}');
      attempt = 0;
      if (!reconnect) {
        // Run until a signal: the completer is finished by the signal handler
        // above, so the wait is cancellable (same class of fix as the C# and
        // Swift one-shot hangs).
        await done.future;
      }
      await t.ws.done; // completes when the connection ends
      current = null;
      if (stopped) break;
      stderr.writeln('etunnel: connection lost, reconnecting');
    } catch (e) {
      current = null;
      stderr.writeln('etunnel: $e');
      if (!reconnect) exit(1);
      if (stopped) break;
    }
    final wait = _backoffMs(attempt);
    attempt++;
    stderr.writeln('etunnel: reconnect in ${wait}ms');
    final deadline = DateTime.now().add(Duration(milliseconds: wait));
    while (!stopped && DateTime.now().isBefore(deadline)) {
      await Future.delayed(const Duration(milliseconds: 100));
    }
  }
  for (final s in signals) {
    await s.cancel();
  }
  exit(0);
}

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
//   final creds = await etunnelLogin('https://t.etun.uk');  // opens the browser
//   // -> LoginCredentials(apiToken, subdomains, plan). Persist it; pass
//   //    apiToken as the token: option on future Etunnel.connect calls.
class LoginCredentials {
  final String apiToken;
  final List<String> subdomains;
  final String plan;
  LoginCredentials(this.apiToken, this.subdomains, this.plan);
}

typedef BrowserOpener = Future<void> Function(String url);

Future<LoginCredentials> etunnelLogin(String server,
    {BrowserOpener? openBrowser, Duration timeout = const Duration(minutes: 10)}) async {
  final base = server.replaceAll(RegExp(r'/+$'), '');
  if (base.isEmpty) throw ArgumentError('etunnel: login: server required');
  final srv = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
  String? code;
  try {
    final port = srv.port;
    final start = await _loginPost('$base/auth/cli/start',
        '{"redirect_uri":"http://127.0.0.1:$port/callback"}');
    final authUrl = start['auth_url'] as String?;
    final deviceCode = start['device_code'] as String?;
    if (authUrl == null || deviceCode == null) {
      throw StateError('etunnel: login: empty start payload');
    }
    var opened = false;
    final opener = openBrowser ?? defaultOpenBrowser;
    try { await opener(authUrl); opened = true; } catch (_) {}
    if (!opened) {
      stderr.writeln('etunnel: authorize in your browser: $authUrl');
    }
    final deadline = DateTime.now().add(timeout);
    await for (final req in srv) {
      final u = req.uri;
      if (u.path == '/callback' && (u.queryParameters['code'] ?? '').isNotEmpty) {
        code = u.queryParameters['code'];
        req.response.statusCode = 200;
        req.response.headers.contentType = ContentType.html;
        req.response.write('<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>');
      } else {
        req.response.statusCode = 404;
      }
      await req.response.close();
      if (code != null) break;
      if (DateTime.now().isAfter(deadline)) throw TimeoutException('etunnel: login timed out', timeout);
    }
    if (code == null) throw TimeoutException('etunnel: login timed out', timeout);
    final creds = await _loginPost('$base/auth/cli/exchange',
        '{"device_code":"$deviceCode","code":"$code"}');
    final tok = creds['api_token'] as String?;
    if (tok == null || tok.isEmpty) {
      throw StateError('etunnel: login: no api_token in exchange response');
    }
    final subs = (creds['subdomains'] as List?)?.map((e) => e.toString()).toList() ?? <String>[];
    return LoginCredentials(tok, subs, creds['plan']?.toString() ?? '');
  } finally {
    await srv.close();
  }
}

Future<void> defaultOpenBrowser(String url) async {
  final cmd = Platform.isMacOS ? 'open' : 'xdg-open';
  try {
    await Process.run(cmd, [url]);
  } catch (_) {
    // fallthrough: caller prints the URL
  }
}

Future<Map<String, dynamic>> _loginPost(String url, String jsonBody) async {
  final client = HttpClient()..connectionTimeout = const Duration(seconds: 30);
  try {
    final req = await client.postUrl(Uri.parse(url));
    req.headers.set('Content-Type', 'application/json');
    req.write(jsonBody);
    final resp = await req.close();
    final body = await resp.transform(utf8.decoder).join();
    if (resp.statusCode != 200) {
      throw StateError('etunnel: login: HTTP ${resp.statusCode} from $url: ${body.length > 200 ? body.substring(0, 200) : body}');
    }
    return jsonDecode(body) as Map<String, dynamic>;
  } finally {
    client.close();
  }
}
