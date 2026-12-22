// etunnel SDK for C# / .NET 10 file-based app (zero dependencies).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
//
// Run: dotnet run Etunnel.cs 3000
using System.Net.WebSockets;
using System.Runtime.InteropServices;
using System.Text;
using System.Text.Json;

// CLI entrypoint. Wrapped in an explicit Main (instead of top-level
// statements) so embedders can compile this file into their own exe without
// the CLI supervisor running on load; Etunnel.csproj pins StartupObject=Cli.
internal static class Cli {
    public static async Task Main(string[] args) {
var server = Environment.GetEnvironmentVariable("ETUNNEL_SERVER") ?? "wss://t.etun.uk/tunnel";
var local = args.Length > 0 ? args[0] : Environment.GetEnvironmentVariable("ETUNNEL_LOCAL") ?? "3000";
var token = Environment.GetEnvironmentVariable("ETUNNEL_TOKEN");
var subdomain = Environment.GetEnvironmentVariable("ETUNNEL_SUBDOMAIN");
// ETUNNEL_RECONNECT=0 restores the one-shot behaviour (exit on first error).
var reconnect = Environment.GetEnvironmentVariable("ETUNNEL_RECONNECT") != "0";

// Ctrl-C / SIGTERM stop the supervisor: the tunnel is closed and nothing is
// retried. Both are registered as POSIX signal handlers: Console.CancelKeyPress
// is delivered by the terminal driver and never fires when stdin is not a TTY
// (background service, nohup, CI), and its runtime handler also consumes the
// signal before a PosixSignalRegistration can see it (#54 MED).
using var stop = new CancellationTokenSource();
Console.CancelKeyPress += (_, e) => { e.Cancel = true; stop.Cancel(); };
// Console.CancelKeyPress is delivered by the terminal driver and never fires
// when stdin is not a TTY (background service, nohup, CI) - a supervisor run
// that way swallowed SIGINT and hung. The POSIX registration covers exactly
// those cases; both paths just cancel the same token (#54 MED).
using var sigint = PosixSignalRegistration.Create(PosixSignal.SIGINT, ctx =>
{
    ctx.Cancel = true;
    stop.Cancel();
});
using var sigterm = PosixSignalRegistration.Create(PosixSignal.SIGTERM, ctx =>
{
    ctx.Cancel = true;
    stop.Cancel();
});

var attempt = 0;
// Carried across drops so a reconnect reclaims the same subdomain.
string? resume = null;
while (!stop.IsCancellationRequested)
{
    try
    {
        var t = await Etunnel.Connect(server, local, token: token, subdomain: subdomain, resume: resume,
            policy: Environment.GetEnvironmentVariable("ETUNNEL_POLICY"));
        if (t.ResumeToken.Length > 0) resume = t.ResumeToken;
        Console.WriteLine($"TUNNEL_URL: {t.Url}");
        attempt = 0;
        if (!reconnect)
        {
            // One-shot mode must still observe Ctrl-C: a token-less infinite
            // delay hung forever because SIGINT only set e.Cancel (#54 MED).
            try { await Task.Delay(Timeout.Infinite, stop.Token); }
            catch (TaskCanceledException) { }
        }
        while (!stop.IsCancellationRequested && t.State == WebSocketState.Open)
            await Task.Delay(200);
        try { await t.Close(); } catch { }
        if (stop.IsCancellationRequested) break;
        Console.Error.WriteLine("[etunnel] connection lost, reconnecting");
    }
    catch (Exception e)
    {
        if (stop.IsCancellationRequested) break;
        Console.Error.WriteLine($"etunnel: {e.Message}");
        if (e is ClientOutdatedException || !reconnect) Environment.Exit(1);
    }

    var wait = BackoffMs(attempt);
    attempt++;
    Console.Error.WriteLine($"[etunnel] reconnect in {wait}ms");
    try { await Task.Delay((int)wait, stop.Token); }
    catch (TaskCanceledException) { break; }
}

// 500ms, 1s, 2s, ... capped at 30s, then ±20% jitter.
static long BackoffMs(int attempt)
{
    var baseMs = Math.Min(30_000L, 500L << Math.Min(attempt, 6));
    return (long)Math.Round(baseMs * (0.8 + Random.Shared.NextDouble() * 0.4));
}
    } // CLI supervisor loop end
} // end internal static class Cli

public sealed class Etunnel
{
    /// <summary>SDK version reported in hello.version; stamped by scripts/bump-release.py.</summary>
    public const string Version = "1.7.58";

    const int MAXP = 32768;

    // #243 M2: Go-parity resource limits (sdk/stream.go: maxClientStreams=256,
    // SetReadLimit(128KiB)). A hostile or buggy server must not be able to OOM
    // the client: refuse streams over the cap with an RST, RST a stream whose
    // buffered request body passes MaxStreamBody, drop the socket on a message
    // above the read limit.
    const int MaxStreams = 256;
    const int MaxStreamBody = 16 * 1024 * 1024;
    const int MaxWsMsg = 128 * 1024;
    // #243 M3: client-side keepalive (Go pingLoop parity) - ping every 30s and
    // drop the tunnel when neither pongs nor traffic arrive for 150s; without
    // it a NAT blackhole keeps the client believing the tunnel is alive.
    static readonly TimeSpan PingInterval = TimeSpan.FromSeconds(30);
    static readonly TimeSpan PingDeadline = TimeSpan.FromSeconds(150);

    // PROTOCOL.md 3a: edge liveness probe (Go sdk/edge.go parity). ping/pong only
    // proves the control socket is alive; the public hostname can stop routing
    // while the socket stays up. The tunnel probes its own URL periodically and
    // publishes Tunnel.EdgeState; only the edge itself saying "no tunnel for this
    // hostname" twice in a row closes the tunnel (reason "edge lost tunnel") so a
    // supervisor re-lands it. An unreachable edge keeps the tunnel.
    /// <summary>Probe path answered by the edge itself (never forwarded to the local app).</summary>
    public const string EdgeHealthPath = "/.well-known/etunnel-health";
    /// <summary>Marks a genuine edge answer (200 or 404); without it an answer is "unreachable", not "lost".</summary>
    public const string EdgeHeader = "X-Etunnel-Edge";
    /// <summary>How often a tunnel verifies its public hostname (edgeProbeInterval zero = this).</summary>
    public static readonly TimeSpan DefaultEdgeProbeInterval = TimeSpan.FromSeconds(60);
    /// <summary>Bounds one probe request.</summary>
    public static readonly TimeSpan EdgeProbeTimeout = TimeSpan.FromSeconds(10);
    // Caps the wait before the very first probe, so a short interval in tests is
    // not stretched by the production delay.
    static readonly TimeSpan EdgeProbeFirstDelay = TimeSpan.FromSeconds(3);
    // How many consecutive "tunnel unknown" answers from the edge close the tunnel.
    const int EdgeLostThreshold = 2;
    // Bounds how often a persistently unreachable edge is reported after the
    // first transition line.
    static readonly TimeSpan EdgeProbeFailLogEvery = TimeSpan.FromMinutes(5);

    public sealed class Tunnel
    {
        public string Url { get; }
        /// <summary>Public hostname from the welcome frame: the name the edge routes by.</summary>
        public string Hostname { get; }
        /// <summary>Live socket state; the CLI supervisor polls it to detect a drop.</summary>
        public WebSocketState State => _ws.State;
        /// <summary>Server-signed token; send it back on reconnect to reclaim the same subdomain.</summary>
        public string ResumeToken { get; }
        /// <summary>Result of the most recent edge liveness probe (PROTOCOL.md 3a).</summary>
        public EdgeState EdgeState => (EdgeState)Interlocked.CompareExchange(ref _edgeState, 0, 0);
        /// <summary>Why the tunnel was closed: our own Close(reason) (e.g. "edge lost tunnel") or the server's bye.</summary>
        public string CloseReason => Volatile.Read(ref _closeReason) ?? "";
        readonly ClientWebSocket _ws;
        readonly Sender _sender;
        internal int _edgeState; // EdgeState
        internal string? _closeReason;
        internal Tunnel(ClientWebSocket ws, Sender sender, string url, string hostname, string resumeToken) =>
            (_ws, _sender, Url, Hostname, ResumeToken) = (ws, sender, url, hostname, resumeToken);
        /// <summary>Records the close reason once (the first wins, e.g. "edge lost tunnel").</summary>
        internal void SetClosed(string reason) => Interlocked.CompareExchange(ref _closeReason, reason, null);
        public async Task Close(string reason = "client closed")
        {
            SetClosed(reason);
            try { await _sender.Atomic(() => _sender.SendText("{\"type\":\"bye\",\"reason\":\"" + Escape(reason) + "\"}")); }
            catch { }
            try
            {
                // Bounded close handshake: a wedged peer that never answers the
                // close frame would otherwise hang Close (and the supervisor)
                // forever - CancellationToken.None meant no way out.
                using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(2));
                await _ws.CloseAsync(WebSocketCloseStatus.NormalClosure, "bye", cts.Token);
            }
            catch (Exception) { /* peer gone or wedged: dispose regardless */ }
            _ws.Dispose();
        }
    }

    /// <summary>
    /// ClientWebSocket allows exactly one outstanding SendAsync; concurrent
    /// streams plus pong replies used to race into InvalidOperationException
    /// or interleaved frames (#54 HIGH). Every outbound frame - and each
    /// res+DATA+FIN sequence, which must never interleave with another
    /// stream's - goes through this gate.
    /// </summary>
    internal sealed class Sender
    {
        readonly ClientWebSocket _ws;
        readonly SemaphoreSlim _gate = new(1, 1);
        internal Sender(ClientWebSocket ws) => _ws = ws;

        internal async Task Atomic(Func<Task> sequence)
        {
            await _gate.WaitAsync();
            try { await sequence(); }
            finally { _gate.Release(); }
        }

        internal Task SendText(string text) =>
            _ws.SendAsync(new ArraySegment<byte>(Encoding.UTF8.GetBytes(text)),
                WebSocketMessageType.Text, true, CancellationToken.None);

        internal Task SendBinary(byte[] frame) =>
            _ws.SendAsync(new ArraySegment<byte>(frame),
                WebSocketMessageType.Binary, true, CancellationToken.None);
    }

        /// <summary>Local route (PROTOCOL.md §2): path prefix -> local addr ("host:port").</summary>
        public sealed class Route
        {
            public string Prefix = "";
            public string Addr = "";
            public bool Strip;
        }

        /// <summary>Validate + compile a route table: trims trailing slashes ("/" stays),
        /// rejects duplicates and malformed prefixes, sorts longest-first.</summary>
        public static Route[] NormalizeRoutes(Route[] routes)
        {
            var list = new List<Route>(routes.Length);
            var seen = new HashSet<string>();
            for (int i = 0; i < routes.Length; i++)
            {
                var r = routes[i];
                if (r == null || string.IsNullOrEmpty(r.Prefix))
                    throw new ArgumentException($"etunnel: route[{i}]: prefix is required (use \"/\" for the fallback route)");
                if (string.IsNullOrEmpty(r.Addr))
                    throw new ArgumentException($"etunnel: route[{i}]: addr is required");
                if (r.Prefix[0] != '/')
                    throw new ArgumentException($"etunnel: route[{i}]: prefix \"{r.Prefix}\" must start with '/'");
                var p = r.Prefix;
                while (p.Length > 1 && p.EndsWith('/')) p = p[..^1];
                if (!seen.Add(p))
                    throw new ArgumentException($"etunnel: route[{i}]: duplicate prefix \"{p}\"");
                list.Add(new Route { Prefix = p, Addr = r.Addr, Strip = r.Strip });
            }
            list.Sort((a, b) => b.Prefix.Length - a.Prefix.Length);
            return list.ToArray();
        }

        /// <summary>Resolve "path?query" (segment boundaries; strip keeps the query
        /// byte-for-byte). null when nothing matches.</summary>
        public static (string Addr, string Path)? RouteFor(Route[] routes, string pathAndQuery)
        {
            int qi = pathAndQuery.IndexOf('?');
            string path = qi >= 0 ? pathAndQuery[..qi] : pathAndQuery;
            string query = qi >= 0 ? pathAndQuery[qi..] : "";
            foreach (var r in routes)
            {
                if (!(r.Prefix == "/" || path == r.Prefix || path.StartsWith(r.Prefix + "/"))) continue;
                var p = path;
                if (r.Strip && r.Prefix != "/") p = path == r.Prefix ? "/" : path[r.Prefix.Length..];
                return (r.Addr, p + query);
            }
            return null;
        }

    public static async Task<Tunnel> Connect(string server, string? local,
        string? token = null, string? subdomain = null, string? resume = null, Route[]? routes = null,
        string? edgeProbeUrl = null, TimeSpan edgeProbeInterval = default, string? policy = null)
    {
        if (!string.IsNullOrEmpty(policy)) {
            try {
                using var doc = JsonDocument.Parse(policy);
                if (doc.RootElement.ValueKind != JsonValueKind.Object)
                    throw new ArgumentException("etunnel: policy must be a JSON object");
            } catch (JsonException e) {
                throw new ArgumentException("etunnel: policy must be a JSON object", e);
            }
        }
        Route[]? norm = routes != null ? NormalizeRoutes(routes) : null;
        if (norm != null && norm.Length == 0)
            throw new ArgumentException("etunnel: routes must not be empty");
        if (int.TryParse(local, out var port)) local = $"127.0.0.1:{port}";

        var ws = new ClientWebSocket();
        ws.Options.AddSubProtocol("etunnel-v1");
        var sender = new Sender(ws);
        try
        {
            // The handshake must not hang forever on a black-holed address (#54 LOW).
            using (var dialCts = new CancellationTokenSource(TimeSpan.FromSeconds(15)))
                await ws.ConnectAsync(new Uri(server), dialCts.Token);

            var hello = new StringBuilder("{\"type\":\"hello\",\"proto\":1");
            if (subdomain != null) hello.Append($",\"subdomain\":\"{Escape(subdomain)}\"");
            if (token != null) hello.Append($",\"token\":\"{Escape(token)}\"");
            if (!string.IsNullOrEmpty(resume))
                hello.Append($",\"resume\":\"{resume.Replace("\\", "\\\\").Replace("\"", "\\\"")}\"");
            if (!string.IsNullOrEmpty(policy)) hello.Append($",\"policy\":{policy}");
            hello.Append($",\"client\":\"etunnel-csharp/{Version}\",\"version\":\"{Version}\"}}");
            await sender.SendText(hello.ToString());

            string url;
            string hostname = "";
            string resumeToken = "";
        using (var cts = new CancellationTokenSource(TimeSpan.FromSeconds(15)))
        {
            while (true)
            {
                var (kind, bytes) = await ReadMessage(ws, cts.Token);
                if (kind != WebSocketMessageType.Text)
                    throw new Exception("etunnel: unexpected handshake message");
                var doc = JsonDocument.Parse(Encoding.UTF8.GetString(bytes)).RootElement;
                var type = doc.GetProperty("type").GetString();
                if (type == "welcome")
                {
                    // #338: PROTOCOL.md section 3 both-sides version gate -
                    // reject newer protocols loudly; missing proto = v1.
                    if (doc.TryGetProperty("proto", out var pv) && pv.GetInt32() > 1)
                        throw new IOException($"etunnel: proto_version: server speaks protocol v{pv.GetInt32()}; update the SDK");
                    url = doc.GetProperty("url").GetString()!;
                    if (doc.TryGetProperty("hostname", out var hn) && hn.ValueKind == JsonValueKind.String)
                        hostname = hn.GetString() ?? "";
                    if (hostname.Length == 0)
                        try { hostname = new Uri(url).Host; } catch { /* keep "" */ }
                    if (doc.TryGetProperty("resumeToken", out var rt))
                        resumeToken = rt.GetString() ?? "";
                    break;
                }
                if (type == "error")
                {
                    // keep the message field: a bare code in a log is useless (#54 LOW)
                    var code = doc.GetProperty("code").GetString();
                    doc.TryGetProperty("message", out var msg);
                    var text = $"etunnel: {code}: {msg.GetString() ?? ""}";
                    // client_outdated is terminal (retrying cannot help): a
                    // typed exception lets the CLI supervisor exit non-zero
                    // instead of reconnecting forever.
                    if (code == "client_outdated") throw new ClientOutdatedException(text);
                    throw new Exception(text);
                }
                throw new Exception("etunnel: unexpected handshake message");
            }
        }

        var tunnel = new Tunnel(ws, sender, url, hostname, resumeToken);
        // PROTOCOL.md 3a: probe base override (null = the public URL itself).
        var probeBase = string.IsNullOrEmpty(edgeProbeUrl) ? null : edgeProbeUrl.TrimEnd('/');
        var runner = new Runner(ws, sender, local, norm, tunnel, probeBase, edgeProbeInterval);
        _ = Task.Run(() => runner.Loop());
        return tunnel;
        }
        catch
        {
            ws.Dispose(); // a failed handshake must not leak the socket (#54 LOW)
            throw;
        }
    }

    sealed class Runner
    {
        readonly ClientWebSocket _ws;
        readonly Sender _sender;
        readonly string? _local;
        readonly Route[]? _routes; // null = single-target (pre-routes behaviour)
        readonly HttpClient _http = new() { Timeout = Timeout.InfiniteTimeSpan };
        readonly Tunnel _tunnel;
        readonly string? _edgeProbeBase; // null = probe the tunnel's own URL
        readonly TimeSpan _edgeProbeInterval; // zero = 60s default, negative = disabled
        // The probe deliberately uses the host's default path (default handler,
        // environment proxies): it must see what a local browser would see, not
        // the tunnel's private local-service client.
        readonly HttpClient _edgeHttp = new() { Timeout = EdgeProbeTimeout };
        readonly Dictionary<uint, (JsonElement req, List<byte[]> body, long size)> _streams = new();
        long _lastPong = Environment.TickCount64; // #243 M3: last pong received
        long _lastActivity = Environment.TickCount64; // #243 M3: last inbound ws message

        internal Runner(ClientWebSocket ws, Sender sender, string? local, Route[]? routes,
            Tunnel tunnel, string? edgeProbeBase, TimeSpan edgeProbeInterval)
        {
            _ws = ws; _sender = sender; _local = local; _routes = routes;
            _tunnel = tunnel; _edgeProbeBase = edgeProbeBase; _edgeProbeInterval = edgeProbeInterval;
        }

        internal async Task Loop()
        {
            // One HttpClient per connection, released with it: the supervisor's
            // reconnect loop used to accumulate clients (and their pools)
            // forever (#54 MED).
            using var probeCts = new CancellationTokenSource();
            try
            {
                // #243 M3: keepalive loop - ping every 30s; when neither a pong
                // nor any traffic has been seen for 150s the tunnel is dead
                // (NAT blackhole) and the socket is torn down so the supervisor
                // reconnects. It only runs while the socket is open, so it ends
                // with the loop.
                var pinger = Task.Run(async () =>
                {
                    while (_ws.State == WebSocketState.Open)
                    {
                        await Task.Delay(PingInterval);
                        if (_ws.State != WebSocketState.Open) return;
                        try
                        {
                            await _sender.Atomic(() => _sender.SendText(
                                $"{{\"type\":\"ping\",\"ts\":{DateTimeOffset.UtcNow.ToUnixTimeSeconds()}}}"));
                        }
                        catch { return; }
                        var now = Environment.TickCount64;
                        if (now - _lastPong > PingDeadline.TotalMilliseconds &&
                            now - _lastActivity > PingDeadline.TotalMilliseconds)
                        {
                            Console.Error.WriteLine("[etunnel] ping timeout");
                            try
                            {
                                using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(2));
                                await _ws.CloseAsync(WebSocketCloseStatus.NormalClosure, "ping timeout", cts.Token);
                            }
                            catch { /* already closing */ }
                            return;
                        }
                    }
                });
                // PROTOCOL.md 3a: edge liveness loop - like the pinger it only
                // runs while the socket is open and is cancelled with the loop.
                if (_edgeProbeInterval >= TimeSpan.Zero)
                    _ = Task.Run(() => EdgeProbeLoop(probeCts.Token));
                while (_ws.State == WebSocketState.Open)
            {
                WebSocketMessageType kind;
                byte[] bytes;
                try
                {
                    (kind, bytes) = await ReadMessage(_ws, CancellationToken.None);
                }
                catch (Exception e)
                {
                    Console.Error.WriteLine($"[etunnel] loop error: {e}");
                    // #267: abort immediately so Tunnel.State flips to
                    // Aborted/Closed at once - previously the socket stayed
                    // "Open" for up to 150s (supervisor saw a healthy tunnel,
                    // requests went unanswered) before the pinger's
                    // misleading "ping timeout" tore it down.
                    try { _ws.Abort(); } catch { /* already gone */ }
                    return;
                }
                _lastActivity = Environment.TickCount64; // #243 M3
                if (kind == WebSocketMessageType.Text)
                {
                    try { await HandleText(Encoding.UTF8.GetString(bytes)); }
                    catch (Exception e) { Console.Error.WriteLine($"[etunnel] text error: {e}"); }
                }
                else
                {
                    try { await HandleBinary(bytes); }
                    catch (Exception e) { Console.Error.WriteLine($"[etunnel] binary error: {e}"); }
                }
                }
            }
            finally
            {
                probeCts.Cancel();
                _http.Dispose();
                _edgeHttp.Dispose();
            }
        }

        // PROTOCOL.md 3a: edge liveness loop. First probe after min(interval, 3s),
        // then every interval; state transitions are logged once each.
        async Task EdgeProbeLoop(CancellationToken ct)
        {
            var interval = _edgeProbeInterval == TimeSpan.Zero ? DefaultEdgeProbeInterval : _edgeProbeInterval;
            var delay = interval < EdgeProbeFirstDelay ? interval : EdgeProbeFirstDelay;
            var lost = 0;
            var lastFailLog = DateTime.MinValue;
            while (_ws.State == WebSocketState.Open)
            {
                try { await Task.Delay(delay, ct); }
                catch (OperationCanceledException) { return; }
                if (_ws.State != WebSocketState.Open) return;
                delay = interval;
                var (state, tunnelLost, err) = await ProbeEdge(ct);
                lost = tunnelLost ? lost + 1 : 0;
                var now = DateTime.UtcNow;
                if (state != _tunnel.EdgeState)
                {
                    Interlocked.Exchange(ref _tunnel._edgeState, (int)state);
                    switch (state)
                    {
                        case EdgeState.Ok:
                            Console.Error.WriteLine($"[etunnel] edge reachable: {_tunnel.Hostname} routes to this tunnel");
                            break;
                        case EdgeState.Unreachable:
                            Console.Error.WriteLine($"[etunnel] edge unreachable: {err} (the public URL may not work from this host; tunnel kept)");
                            lastFailLog = now;
                            break;
                    }
                }
                else if (state == EdgeState.Unreachable && now - lastFailLog >= EdgeProbeFailLogEvery)
                {
                    Console.Error.WriteLine($"[etunnel] edge still unreachable: {err}");
                    lastFailLog = now;
                }
                if (lost >= EdgeLostThreshold)
                {
                    Console.Error.WriteLine($"[etunnel] edge does not know this tunnel ({lost} consecutive probes): closing so a reconnect re-lands it");
                    await _tunnel.Close("edge lost tunnel");
                    return;
                }
            }
        }

        // One probe, classified: TunnelLost only for a marked 404 from the edge;
        // every other failure is Unreachable.
        async Task<(EdgeState State, bool TunnelLost, string Error)> ProbeEdge(CancellationToken ct)
        {
            var target = (_edgeProbeBase ?? _tunnel.Url) + EdgeHealthPath;
            var host = _tunnel.Hostname;
            try
            {
                using var req = new HttpRequestMessage(HttpMethod.Get, target);
                req.Headers.Accept.ParseAdd("application/json");
                req.Headers.CacheControl = new System.Net.Http.Headers.CacheControlHeaderValue { NoStore = true };
                req.Headers.UserAgent.ParseAdd("etunnel-edge-probe/" + Version);
                if (_edgeProbeBase != null)
                    // Dial the override, but ask for the tunnel's own hostname: the
                    // edge routes (and vouches) by Host, not by IP.
                    req.Headers.Host = host;
                using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
                cts.CancelAfter(EdgeProbeTimeout);
                using var resp = await _edgeHttp.SendAsync(req, HttpCompletionOption.ResponseHeadersRead, cts.Token);
                if (!resp.Headers.Contains(EdgeHeader))
                    return (EdgeState.Unreachable, false,
                        $"etunnel: edge probe: {host} answered {(int)resp.StatusCode} without {EdgeHeader} (not an etunnel edge)");
                switch (resp.StatusCode)
                {
                    case System.Net.HttpStatusCode.OK:
                        return (EdgeState.Ok, false, "");
                    case System.Net.HttpStatusCode.NotFound:
                        return (EdgeState.Unknown, true, $"etunnel: edge probe: {host}: edge reports no tunnel for this hostname");
                    default:
                        return (EdgeState.Unreachable, false, $"etunnel: edge probe: {host}: unexpected status {(int)resp.StatusCode}");
                }
            }
            catch (OperationCanceledException) when (ct.IsCancellationRequested)
            {
                return (EdgeState.Unreachable, false, "etunnel: edge probe: cancelled"); // the tunnel is closing
            }
            catch (TaskCanceledException) when (!ct.IsCancellationRequested)
            {
                return (EdgeState.Unreachable, false, $"etunnel: edge probe: no answer within {EdgeProbeTimeout.TotalSeconds}s");
            }
            catch (Exception e)
            {
                return (EdgeState.Unreachable, false, $"etunnel: edge probe: {e.Message}");
            }
        }

        async Task HandleText(string text)
        {
            using var doc = JsonDocument.Parse(text);
            var m = doc.RootElement;
            switch (m.GetProperty("type").GetString())
            {
                case "req":
                    var rsid = (uint)m.GetProperty("streamId").GetInt64();
                    // #243 M2: refuse a replayed live id or a stream beyond the
                    // cap (Go registerClientStream parity) and tell the server
                    // with an RST.
                    if (_streams.ContainsKey(rsid) || _streams.Count >= MaxStreams)
                    {
                        await _sender.Atomic(() => _sender.SendBinary(Frame(0x03, rsid, Array.Empty<byte>())));
                        break;
                    }
                    _streams[rsid] = (m.Clone(), new List<byte[]>(), 0);
                    break;
                case "ping":
                    long ts = m.TryGetProperty("ts", out var tse) ? tse.GetInt64() : 0;
                    await _sender.Atomic(() => _sender.SendText($"{{\"type\":\"pong\",\"ts\":{ts}}}"));
                    break;
                case "pong":
                    _lastPong = Environment.TickCount64; // #243 M3
                    break;
                case "bye":
                    _tunnel.SetClosed(m.TryGetProperty("reason", out var byeReason) ? byeReason.GetString() ?? "server closed" : "server closed");
                    await _ws.CloseAsync(WebSocketCloseStatus.NormalClosure, "server closed", CancellationToken.None);
                    break;
            }
        }

        async Task HandleBinary(byte[] b)
        {
            if (b.Length < 9) return;
            int kind = b[0];
            uint sid = (uint)((b[1] << 24) | (b[2] << 16) | (b[3] << 8) | b[4]);
            int n = (b[5] << 24) | (b[6] << 16) | (b[7] << 8) | b[8];
            if (!_streams.TryGetValue(sid, out var st)) return;
            switch (kind)
            {
                case 0x01:
                    // #243 M2: bound the buffered request body; over the limit
                    // the stream is refused with an RST instead of buffering
                    // the server into our RAM.
                    st.size += Math.Min(9 + n, b.Length) - 9;
                    if (st.size > MaxStreamBody)
                    {
                        _streams.Remove(sid);
                        await _sender.Atomic(() => _sender.SendBinary(Frame(0x03, sid, Array.Empty<byte>())));
                        return;
                    }
                    st.body.Add(b[9..Math.Min(9 + n, b.Length)]);
                    _streams[sid] = st;
                    break;
                case 0x02:
                    _streams.Remove(sid);
                    _ = Serve(st.req, st.body.SelectMany(x => x).ToArray(), sid);
                    break;
                case 0x03:
                    _streams.Remove(sid);
                    break;
            }
        }

        async Task Serve(JsonElement req, byte[] body, uint sid)
        {
            var method = req.GetProperty("method").GetString()!;
            var path = req.GetProperty("path").GetString()!;
            try
            {
                var target = _local;
                if (_routes != null)
                {
                    var hit = RouteFor(_routes, path);
                    if (hit == null) { await NotFound(sid); return; }
                    target = hit.Value.Addr;
                    path = hit.Value.Path;
                }
                using var hr = new HttpRequestMessage(new HttpMethod(method), $"http://{target}{path}");
                string? forwardedHost = null;
                if (req.TryGetProperty("headers", out var hdrs))
                    foreach (var kv in hdrs.EnumerateObject())
                    {
                        var lk = kv.Name.ToLowerInvariant();
                        if (lk is "connection" or "transfer-encoding" or "keep-alive" or "upgrade"
                            or "content-length" or "host" or "proxy-connection") continue;
                        if (lk == "x-forwarded-host")
                            forwardedHost ??= kv.Value.EnumerateArray().Select(v => v.GetString()).FirstOrDefault(s => !string.IsNullOrEmpty(s));
                        foreach (var v in kv.Value.EnumerateArray())
                            hr.Headers.TryAddWithoutValidation(kv.Name, v.GetString());
                    }
                // Restore the original public host (X-Forwarded-Host from the server):
                // HttpClient honours Headers.Host, so the local service sees its public
                // name and absolute URLs / Origin same-origin checks work through
                // the tunnel (Go SDK parity, sdk/stream.go). X-Forwarded-Host is kept.
                if (!string.IsNullOrEmpty(forwardedHost)) hr.Headers.Host = forwardedHost;
                if (method != "GET" && method != "HEAD" && body.Length > 0)
                    hr.Content = new ByteArrayContent(body);

                using var resp = await _http.SendAsync(hr);
                var payload = await resp.Content.ReadAsByteArrayAsync();

                var hdrObj = new Dictionary<string, List<string>>();
                foreach (var kv in resp.Headers)
                {
                    var lk = kv.Key.ToLowerInvariant();
                    if (lk is "connection" or "transfer-encoding" or "keep-alive") continue;
                    hdrObj[kv.Key] = kv.Value.ToList();
                }
                foreach (var kv in resp.Content.Headers)
                {
                    if (kv.Key.ToLowerInvariant() is "content-length") continue;
                    if (!hdrObj.TryAdd(kv.Key, kv.Value.ToList()))
                        hdrObj[kv.Key].AddRange(kv.Value);
                }

                // File-based apps disable reflection-based JSON: build manually.
                var json = new StringBuilder("{\"type\":\"res\",\"streamId\":").Append(sid)
                    .Append(",\"status\":").Append((int)resp.StatusCode).Append(",\"headers\":{");
                var first = true;
                foreach (var kv in hdrObj)
                {
                    if (!first) json.Append(',');
                    first = false;
                    json.Append('"').Append(Escape(kv.Key)).Append("\":[");
                    var f2 = true;
                    foreach (var v in kv.Value)
                    {
                        if (!f2) json.Append(',');
                        f2 = false;
                        json.Append('"').Append(Escape(v)).Append('"');
                    }
                    json.Append(']');
                }
                json.Append("}}");
                // The whole res+DATA+FIN sequence holds the send gate: another
                // stream's frames must never interleave mid-sequence (#54 HIGH).
                await _sender.Atomic(async () =>
                {
                    await _sender.SendText(json.ToString());
                    for (var i = 0; i < payload.Length; i += MAXP)
                        await _sender.SendBinary(Frame(0x01, sid, payload[i..Math.Min(i + MAXP, payload.Length)]));
                    await _sender.SendBinary(Frame(0x02, sid, Array.Empty<byte>()));
                });
            }
            catch (Exception e)
            {
                Console.Error.WriteLine($"[etunnel] serve error: {e}");
                // The tunnel may already be closed and disposed (supervisor
                // reconnect while this serve was in flight): the fallback
                // sends must not become an unobserved task exception.
                try
                {
                    await _sender.Atomic(async () =>
                    {
                        await _sender.SendText("{\"type\":\"res\",\"streamId\":" + sid +
                            ",\"status\":502,\"headers\":{\"Content-Type\":[\"text/html; charset=utf-8\"]}}");
                        var msg = Encoding.UTF8.GetBytes(LocalErrorPage(e.Message));
                        await _sender.SendBinary(Frame(0x01, sid, msg));
                        await _sender.SendBinary(Frame(0x02, sid, Array.Empty<byte>()));
                    });
                }
                catch { /* ws gone: nothing left to deliver */ }
            }
        }

        /// <summary>No route matched: answer 404 at the SDK edge (PROTOCOL.md §2).</summary>
        async Task NotFound(uint sid)
        {
            try
            {
                await _sender.Atomic(async () =>
                {
                    await _sender.SendText("{\"type\":\"res\",\"streamId\":" + sid +
                        ",\"status\":404,\"headers\":{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}");
                    var msg = Encoding.UTF8.GetBytes("404 page not found (no route matches this path)\n");
                    await _sender.SendBinary(Frame(0x01, sid, msg));
                    await _sender.SendBinary(Frame(0x02, sid, Array.Empty<byte>()));
                });
            }
            catch { /* ws gone: nothing left to deliver */ }
        }
    }

    // Themed 502 page shown when the local app is down (same HTML as the other SDKs).
    static string LocalErrorPage(string msg)
    {
        var esc = msg.Replace("&", "&amp;").Replace("<", "&lt;").Replace(">", "&gt;");
        return ErrPageA + esc + ErrPageB;
    }

    const string ErrPageA = @"<!doctype html><html><head><meta charset=""utf-8"">
<meta name=""viewport"" content=""width=device-width, initial-scale=1"">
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
<span class=""badge"">502 local app down</span>
<h1>tunnel up, <span class=""g"">local app</span> is not</h1>
<p>The tunnel connection is alive, but nothing answered when we knocked.</p>
<div class=""panel"">
<div class=""k"">error</div><div class=""v err"">";

    const string ErrPageB = @"</div>
</div>
<div class=""tip""><span class=""pulse""></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href=""https://etun.uk"">etunnel</a></footer>
</main></body></html>";

    static string Escape(string s) =>
        s.Replace("\\", "\\\\").Replace("\"", "\\\"").Replace("\n", "\\n").Replace("\r", "\\r").Replace("\t", "\\t");

    static byte[] Frame(byte kind, uint sid, byte[] payload)
    {
        var f = new byte[9 + payload.Length];
        f[0] = kind;
        f[1] = (byte)(sid >> 24); f[2] = (byte)(sid >> 16); f[3] = (byte)(sid >> 8); f[4] = (byte)sid;
        var n = (uint)payload.Length;
        f[5] = (byte)(n >> 24); f[6] = (byte)(n >> 16); f[7] = (byte)(n >> 8); f[8] = (byte)n;
        payload.CopyTo(f, 9);
        return f;
    }

    static async Task<(WebSocketMessageType, byte[])> ReadMessage(ClientWebSocket ws, CancellationToken ct)
    {
        using var ms = new MemoryStream();
        var buf = new byte[64 * 1024];
        while (true)
        {
            var r = await ws.ReceiveAsync(new ArraySegment<byte>(buf), ct);
            if (r.MessageType == WebSocketMessageType.Close) throw new IOException("closed");
            ms.Write(buf, 0, r.Count);
            // #243 M2: 128KiB read limit (Go SetReadLimit parity) - bound the
            // accumulation buffer itself so a hostile server cannot stream an
            // unbounded ws message into our RAM.
            if (ms.Length > MaxWsMsg) throw new IOException("etunnel: read limit exceeded");
            if (r.EndOfMessage) return (r.MessageType, ms.ToArray());
        }
    }
}

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
//   var creds = await EtunnelLogin.LoginAsync("https://t.etun.uk");
// Binds a random 127.0.0.1 port, waits for the one-time code (10-minute
// budget), exchanges it. Persist it; pass ApiToken as the token option.
/// <summary>What the last edge liveness probe (PROTOCOL.md 3a) established about the public hostname.</summary>
public enum EdgeState
{
    /// <summary>No probe has completed yet (fresh tunnel, or probes disabled).</summary>
    Unknown,
    /// <summary>The edge answered for this tunnel's hostname.</summary>
    Ok,
    /// <summary>The probe did not reach an etunnel edge from this host (offline, DNS,
    /// captive portal, proxy). Visitors may still be fine - the tunnel stays up.</summary>
    Unreachable,
}
/// <summary>The server flagged this client as too old (error code client_outdated).
/// Terminal: the message is the server's own, Upgrade URL included.</summary>
public sealed class ClientOutdatedException(string message) : Exception(message);

public sealed record LoginCredentials(string ApiToken, IReadOnlyList<string> Subdomains, string Plan);

public static class EtunnelLogin
{
    public static async Task<LoginCredentials> LoginAsync(string server,
        Func<string, Task>? openBrowser = null, CancellationToken ct = default)
    {
        var baseUri = server.TrimEnd('/');
        if (baseUri.Length == 0) throw new ArgumentException("etunnel: login: server required");

        // TcpListener claims an ephemeral port; HttpListener needs the fixed prefix.
        int port;
        using (var probe = new System.Net.Sockets.TcpListener(System.Net.IPAddress.Loopback, 0))
        {
            probe.Start();
            port = ((System.Net.IPEndPoint)probe.LocalEndpoint).Port;
            probe.Stop();
        }
        var listener = new System.Net.HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/callback/");
        listener.Start();
        try
        {
            using var http = new HttpClient { Timeout = TimeSpan.FromSeconds(30) };
            var startJson = await PostJsonAsync(http, $"{baseUri}/auth/cli/start",
                $"{{\"redirect_uri\":\"http://127.0.0.1:{port}/callback\"}}", ct);
            using var start = System.Text.Json.JsonDocument.Parse(startJson);
            var authUrl = start.RootElement.TryGetProperty("auth_url", out var au) ? au.GetString() : null;
            var deviceCode = start.RootElement.TryGetProperty("device_code", out var dc) ? dc.GetString() : null;
            if (string.IsNullOrEmpty(authUrl) || string.IsNullOrEmpty(deviceCode))
                throw new InvalidOperationException("etunnel: login: empty start payload");

            var opened = false;
            if (openBrowser != null) { await openBrowser(authUrl!); opened = true; }
            else
            {
                try
                {
                    using var _ = System.Diagnostics.Process.Start(new System.Diagnostics.ProcessStartInfo(authUrl!) { UseShellExecute = true });
                    opened = true;
                }
                catch { /* headless: URL printed below */ }
            }
            if (!opened) Console.Error.WriteLine($"etunnel: authorize in your browser: {authUrl}");

            var code = await GetCodeAsync(listener, TimeSpan.FromMinutes(10), ct);
            var credsJson = await PostJsonAsync(http, $"{baseUri}/auth/cli/exchange",
                $"{{\"device_code\":\"{deviceCode}\",\"code\":\"{code}\"}}", ct);
            using var doc = System.Text.Json.JsonDocument.Parse(credsJson);
            var tok = doc.RootElement.TryGetProperty("api_token", out var t) ? t.GetString() : null;
            if (string.IsNullOrEmpty(tok)) throw new InvalidOperationException("etunnel: login: no api_token in exchange response");
            var subs = doc.RootElement.TryGetProperty("subdomains", out var sarr) && sarr.ValueKind == System.Text.Json.JsonValueKind.Array
                ? sarr.EnumerateArray().Select(x => x.ToString()).ToList()
                : new List<string>();
            var plan = doc.RootElement.TryGetProperty("plan", out var pl) ? pl.GetString() ?? "" : "";
            return new LoginCredentials(tok!, subs, plan);
        }
        finally { listener.Stop(); listener.Close(); }
    }

    private static async Task<string> GetCodeAsync(System.Net.HttpListener listener, TimeSpan timeout, CancellationToken ct)
    {
        using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        cts.CancelAfter(timeout);
        while (!cts.IsCancellationRequested)
        {
            var ctx = await listener.GetContextAsync().WaitAsync(cts.Token);
            var code = ctx.Request.QueryString["code"];
            var body = System.Text.Encoding.UTF8.GetBytes(
                "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>");
            ctx.Response.StatusCode = string.IsNullOrEmpty(code) ? 400 : 200;
            ctx.Response.ContentType = "text/html; charset=utf-8";
            ctx.Response.Close(body, false);
            if (!string.IsNullOrEmpty(code)) return code;
        }
        throw new TimeoutException("etunnel: login timed out");
    }

    private static async Task<string> PostJsonAsync(HttpClient http, string url, string json, CancellationToken ct)
    {
        using var resp = await http.PostAsync(url, new StringContent(json, System.Text.Encoding.UTF8, "application/json"), ct);
        var body = await resp.Content.ReadAsStringAsync(ct);
        if (!resp.IsSuccessStatusCode)
            throw new InvalidOperationException($"etunnel: login: HTTP {(int)resp.StatusCode} from {url}: {body.Substring(0, Math.Min(200, body.Length))}");
        return body;
    }
}
