package dev.ggcode;

import java.io.ByteArrayOutputStream;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.net.http.WebSocket;
import java.nio.ByteBuffer;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CompletionStage;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.RejectedExecutionException;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

// etunnel SDK for Java (11+, java.net.http only, zero dependencies).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
//
// Run:   java Etunnel.java 3000
// Embed: Etunnel.connect("wss://t.etun.uk/tunnel", 3000, null)
public class Etunnel {
    static final int MAXP = 32768;

    /** SDK version reported in hello.version (PROTOCOL.md). Stamped by
     * scripts/bump-release.py in lockstep with the VERSION file - the only
     * place the version lives in this source. */
    public static final String VERSION = "1.7.57";

    // Process-level shared clients (issue #51: connect() used to build two
    // fresh HttpClients per call and leaked them on error paths - on JDK < 21
    // their selector threads are non-daemon and pin the process). The local
    // client also bypasses any system proxy: 127.0.0.1 is always direct
    // (NO_PROXY; a global macOS proxy hijacking localhost is a real trap).
    static final HttpClient LOCAL_HTTP = HttpClient.newBuilder()
        .connectTimeout(Duration.ofSeconds(10))
        .proxy(java.net.ProxySelector.of(null))
        .build();
    // connectTimeout on the shared WS client too (review note on #59): the
    // builder's 15s covers the handshake, but any future plain request routed
    // through this client would otherwise have no dial timeout at all.
    static final HttpClient WS_HTTP = HttpClient.newBuilder()
        .connectTimeout(Duration.ofSeconds(15))
        .build();

    // --- Edge liveness probe (PROTOCOL.md 3a, mirrors sdk/edge.go) ---
    // ping/pong only proves the control socket is alive; the public hostname
    // can stop routing while the socket stays up. The SDK therefore probes its
    // own URL periodically and makes the result observable (edgeState()),
    // closing the tunnel only when the edge itself says it no longer knows the
    // hostname (a reconnect re-lands it).

    /** Probe path answered by the edge itself (literal mirror of server.EdgeHealthPath). */
    public static final String EDGE_HEALTH_PATH = "/.well-known/etunnel-health";
    /** Marks a genuine edge answer (200 or 404); anything without it is "unreachable". */
    public static final String EDGE_HEADER = "X-Etunnel-Edge";
    /** Options.edgeProbeInterval == 0/null means this cadence. */
    public static final Duration DEFAULT_EDGE_PROBE_INTERVAL = Duration.ofSeconds(60);
    /** Bounds one probe request. */
    public static final Duration EDGE_PROBE_TIMEOUT = Duration.ofSeconds(10);
    // Caps the wait before the very first probe so a short interval in tests
    // is not stretched by the production delay.
    static final long EDGE_PROBE_FIRST_DELAY_MS = 3_000L;
    // Consecutive "tunnel unknown" answers from the edge that close the tunnel.
    static final int EDGE_LOST_THRESHOLD = 2;
    // Bounds how often a persistently unreachable edge is reported after the
    // first transition line.
    static final long EDGE_PROBE_FAIL_LOG_EVERY_MS = 5 * 60_000L;

    /** What the last edge probe established about the public hostname. */
    public enum EdgeState {
        /** No probe has completed yet (fresh tunnel, or probes disabled). */
        UNKNOWN("unknown"),
        /** The edge answered for this tunnel's hostname. */
        OK("ok"),
        /** The probe did not reach an etunnel edge from this host (offline, DNS,
         *  captive portal, proxy). Visitors may still be fine - the tunnel stays up. */
        UNREACHABLE("unreachable");
        private final String label;
        EdgeState(String label) { this.label = label; }
        @Override public String toString() { return label; }
    }

    // The probe deliberately uses the host's default network path (default
    // proxy selector, environment proxies honoured): it must see what a local
    // browser would see, not LOCAL_HTTP, which bypasses proxies for the local
    // service. connectTimeout is a floor; the per-request timeout bounds the rest.
    static final HttpClient EDGE_HTTP = HttpClient.newBuilder()
        .connectTimeout(EDGE_PROBE_TIMEOUT)
        .build();

    public static class Options {
        public String token, subdomain, resume;
        /** Per-tunnel edge protection (JSON object string: basicAuth /
         *  allowIPs / webhooks), enforced by the server before any stream. */
        public String policy;
        /** Multi-target routes (PROTOCOL.md §2); when set, localPort may be 0. */
        public Route[] routes;
        /** How often the tunnel verifies that its public hostname still routes
         *  to it (PROTOCOL.md 3a). null or 0 = 60s default, negative disables.
         *  Two consecutive "edge does not know this tunnel" answers close the
         *  tunnel (reason "edge lost tunnel") so a reconnecting client re-lands
         *  it; an unreachable edge only flips Tunnel.edgeState(). */
        public Duration edgeProbeInterval;
        /** Overrides the probe base URL (default: the tunnel's public URL).
         *  Only needed for self-hosted edges reachable under another name.
         *  java.net.http forbids setting Host on the request builder (restricted
         *  header), so an override is probed under its own host name - unlike the
         *  Go SDK, which sends {@code Host: <welcome.hostname>}. */
        public String edgeProbeUrl;
    }

    /** Local route: path prefix -> local addr ("host:port"). */
    public static class Route {
        public String prefix, addr;
        public boolean strip;
    }

    /** Resolved route target: dial addr with the rewritten path. */
    static class RouteTarget {
        final String addr, path;
        RouteTarget(String addr, String path) { this.addr = addr; this.path = path; }
    }

    /** Validate + compile a route table: trims trailing slashes ("/" stays),
     *  rejects duplicates and malformed prefixes, sorts longest-first. */
    public static Route[] normalizeRoutes(Route[] routes) {
        java.util.ArrayList<Route> out = new java.util.ArrayList<>();
        java.util.HashSet<String> seen = new java.util.HashSet<>();
        for (int i = 0; i < routes.length; i++) {
            Route r = routes[i];
            if (r == null || r.prefix == null || r.prefix.isEmpty())
                throw new IllegalArgumentException("etunnel: route[" + i + "]: prefix is required (use \"/\" for the fallback route)");
            if (r.addr == null || r.addr.isEmpty())
                throw new IllegalArgumentException("etunnel: route[" + i + "]: addr is required");
            String p = r.prefix;
            if (p.charAt(0) != '/')
                throw new IllegalArgumentException("etunnel: route[" + i + "]: prefix \"" + p + "\" must start with '/'");
            while (p.length() > 1 && p.endsWith("/")) p = p.substring(0, p.length() - 1);
            if (!seen.add(p))
                throw new IllegalArgumentException("etunnel: route[" + i + "]: duplicate prefix \"" + p + "\"");
            Route nr = new Route();
            nr.prefix = p; nr.addr = r.addr; nr.strip = r.strip;
            out.add(nr);
        }
        out.sort((a, b) -> b.prefix.length() - a.prefix.length());
        return out.toArray(new Route[0]);
    }

    /** Resolve "path?query" against the table (segment boundaries; strip keeps
     *  the query byte-for-byte). Returns null when nothing matches. */
    public static RouteTarget routeFor(Route[] routes, String pathAndQuery) {
        int qi = pathAndQuery.indexOf('?');
        String path = qi >= 0 ? pathAndQuery.substring(0, qi) : pathAndQuery;
        String query = qi >= 0 ? pathAndQuery.substring(qi) : "";
        for (Route r : routes) {
            if (!(r.prefix.equals("/") || path.equals(r.prefix) || path.startsWith(r.prefix + "/"))) continue;
            String p = path;
            if (r.strip && !r.prefix.equals("/"))
                p = path.equals(r.prefix) ? "/" : path.substring(r.prefix.length());
            return new RouteTarget(r.addr, p + query);
        }
        return null;
    }

    public static class Tunnel {
        public final String url, hostname, subdomain, plan, resumeToken;
        private final WebSocket ws;
        private final Handler handler;
        private final AtomicBoolean closed = new AtomicBoolean(false);
        private volatile String closeReason = "";
        private volatile EdgeState edgeState = EdgeState.UNKNOWN;
        private final EdgeProbe probe;
        Tunnel(WebSocket ws, Map<String, Object> info, Options opts, Handler handler) {
            this.ws = ws;
            this.handler = handler;
            this.url = str(info.get("url"));
            this.hostname = str(info.get("hostname"));
            this.subdomain = str(info.get("subdomain"));
            this.plan = str(info.get("plan"));
            this.resumeToken = str(info.get("resumeToken"));
            Duration interval = EdgeProbe.resolveInterval(opts == null ? null : opts.edgeProbeInterval);
            String base = opts == null ? "" : str(opts.edgeProbeUrl).replaceAll("/+$", "");
            // null interval = disabled: the state stays UNKNOWN, nothing runs.
            this.probe = interval == null ? null : new EdgeProbe(this, interval, base);
        }

        /** Result of the most recent edge probe (UNKNOWN until the first one completes). */
        public EdgeState edgeState() { return edgeState; }

        /** Reason carried by the bye that closed this tunnel ("" while open). */
        public String closeReason() { return closeReason; }

        /** True once close() ran or the socket is gone. */
        public boolean isClosed() {
            return closed.get() || ws.isInputClosed() || ws.isOutputClosed();
        }

        public void close() { close("client closed"); }

        /** Sends bye with `reason` and closes the socket; idempotent. Stops the edge probe. */
        public void close(String reason) {
            if (!closed.compareAndSet(false, true)) return;
            closeReason = reason == null || reason.isEmpty() ? "client closed" : reason;
            if (probe != null) probe.stop();
            try { ws.sendText("{\"type\":\"bye\",\"reason\":\"" + jsonEsc(closeReason) + "\"}", true); } catch (Exception ignored) {}
            try { ws.sendClose(WebSocket.NORMAL_CLOSURE, "bye"); } catch (Exception ignored) {}
            handler.workers.shutdownNow();
        }
    }

    /** One tunnel's edge probe loop (PROTOCOL.md 3a). Runs on a daemon timer
     *  until the tunnel closes; never touches the local-service transport. */
    static final class EdgeProbe implements Runnable {
        final Tunnel t;
        /** Probe base URL override, "" = the tunnel's public URL. */
        final String base;
        final ScheduledExecutorService exec;
        int lost = 0;
        long lastFailLog = 0;

        EdgeProbe(Tunnel t, Duration interval, String base) {
            this.t = t;
            this.base = base;
            this.exec = Executors.newSingleThreadScheduledExecutor(r -> {
                Thread th = new Thread(r, "etunnel-edge-probe");
                th.setDaemon(true);
                return th;
            });
            long every = interval.toMillis();
            // First probe after min(interval, 3s) - a short interval is not
            // stretched by the production delay.
            exec.scheduleWithFixedDelay(this, Math.min(every, EDGE_PROBE_FIRST_DELAY_MS), every, TimeUnit.MILLISECONDS);
        }

        /** 0/null -> 60s default; negative -> null (disabled). */
        static Duration resolveInterval(Duration d) {
            if (d == null || d.isZero()) return DEFAULT_EDGE_PROBE_INTERVAL;
            if (d.isNegative()) return null;
            return d;
        }

        void stop() { exec.shutdownNow(); }

        @Override public void run() {
            try {
                // Stop with the tunnel (no leaked timer): a dead socket needs no probe.
                if (t.closed.get() || t.ws.isInputClosed() || t.ws.isOutputClosed()) { stop(); return; }
                step();
            } catch (Throwable e) {
                // scheduleWithFixedDelay silently cancels a task that throws; keep looping.
                System.err.println("etunnel: edge probe: " + e);
            }
        }

        void step() {
            Probe r = probe();
            lost = r.lost ? lost + 1 : 0;
            EdgeState prev = t.edgeState;
            if (r.state != prev) {
                t.edgeState = r.state;
                if (r.state == EdgeState.OK) {
                    System.err.println("etunnel: edge reachable: " + t.hostname + " routes to this tunnel");
                } else if (r.state == EdgeState.UNREACHABLE) {
                    System.err.println("etunnel: edge unreachable: " + r.err + " (the public URL may not work from this host; tunnel kept)");
                    lastFailLog = System.currentTimeMillis();
                }
            } else if (r.state == EdgeState.UNREACHABLE
                    && System.currentTimeMillis() - lastFailLog >= EDGE_PROBE_FAIL_LOG_EVERY_MS) {
                System.err.println("etunnel: edge still unreachable: " + r.err);
                lastFailLog = System.currentTimeMillis();
            }
            if (lost >= EDGE_LOST_THRESHOLD) {
                System.err.println("etunnel: edge does not know this tunnel (" + lost + " consecutive probes): closing so a reconnect re-lands it");
                t.close("edge lost tunnel");
                stop();
                return;
            }
        }

        static final class Probe {
            final EdgeState state; final boolean lost; final String err;
            Probe(EdgeState state, boolean lost, String err) { this.state = state; this.lost = lost; this.err = err; }
        }

        static Probe unreachable(String err) { return new Probe(EdgeState.UNREACHABLE, false, err); }

        /** One GET classified per PROTOCOL.md 3a. lost is true only for a marked
         *  404; every other failure is unreachable. */
        Probe probe() {
            String target = (base.isEmpty() ? t.url : base) + EDGE_HEALTH_PATH;
            HttpResponse<Void> resp;
            try {
                HttpRequest req = HttpRequest.newBuilder(URI.create(target))
                    .timeout(EDGE_PROBE_TIMEOUT)
                    .header("Accept", "application/json")
                    .header("Cache-Control", "no-store")
                    .header("User-Agent", "etunnel-edge-probe/" + VERSION)
                    .GET()
                    .build();
                // When `base` overrides the URL the Go SDK still sends
                // Host: <welcome.hostname> (the edge routes and vouches by
                // Host). java.net.http refuses a restricted Host header on the
                // builder, so the override is probed under its own host.
                resp = EDGE_HTTP.send(req, HttpResponse.BodyHandlers.discarding());
            } catch (Exception e) {
                return unreachable("etunnel: edge probe: " + (e.getMessage() == null ? e.toString() : e.getMessage()));
            }
            int code = resp.statusCode();
            if (!resp.headers().firstValue(EDGE_HEADER).isPresent())
                return unreachable("etunnel: edge probe: " + t.hostname + " answered " + code + " without "
                    + EDGE_HEADER + " (not an etunnel edge)");
            switch (code) {
                case 200: return new Probe(EdgeState.OK, false, null);
                case 404: return new Probe(EdgeState.UNKNOWN, true,
                    "etunnel: edge probe: " + t.hostname + ": edge reports no tunnel for this hostname");
                default: return unreachable("etunnel: edge probe: " + t.hostname + ": unexpected status " + code);
            }
        }
    }

    /** ETUNNEL_EDGE_PROBE_INTERVAL_MS (CLI): absent/0 = 60s default, negative disables. */
    static Duration envEdgeProbeInterval() {
        String v = System.getenv("ETUNNEL_EDGE_PROBE_INTERVAL_MS");
        if (v == null || v.trim().isEmpty()) return null;
        try { return Duration.ofMillis(Long.parseLong(v.trim())); } catch (NumberFormatException e) { return null; }
    }

    @SuppressWarnings("unchecked")
    public static Tunnel connect(String server, int localPort, Options opts) throws Exception {
        if (opts == null) opts = new Options();
        if (opts.policy != null && !opts.policy.isEmpty()) {
            try {
                Json.read(opts.policy); // must be a JSON object, not an array/string
            } catch (RuntimeException e) {
                throw new IllegalArgumentException("etunnel: policy must be a JSON object", e);
            }
        }
        Route[] routes = opts.routes != null ? normalizeRoutes(opts.routes) : null;
        if (routes != null && routes.length == 0)
            throw new IllegalArgumentException("etunnel: routes must not be empty");
        Handler h = new Handler(LOCAL_HTTP, localPort, routes);

        WebSocket ws = WS_HTTP
            .newWebSocketBuilder()
            .subprotocols("etunnel-v1")
            .connectTimeout(Duration.ofSeconds(15))
            .buildAsync(URI.create(server), h)
            .join();
        h.ws = ws;

        StringBuilder hello = new StringBuilder("{\"type\":\"hello\",\"proto\":1");
        if (opts.subdomain != null) hello.append(",\"subdomain\":\"").append(jsonEsc(opts.subdomain)).append("\"");
        if (opts.token != null) hello.append(",\"token\":\"").append(jsonEsc(opts.token)).append("\"");
        // resume: server-signed token from a previous welcome; the server then
        // hands back the same subdomain instead of allocating a new one.
        if (opts.resume != null && !opts.resume.isEmpty()) {
            hello.append(",\"resume\":\"").append(jsonEsc(opts.resume)).append("\"");
        }
        if (opts.policy != null && !opts.policy.isEmpty()) {
            hello.append(",\"policy\":").append(opts.policy);
        }
        // client string derived from VERSION (was a stale literal /1.4);
        // hello.version lets the server answer client_outdated with an
        // Upgrade URL instead of a cryptic rejection (PROTOCOL.md).
        hello.append(",\"client\":\"etunnel-java/").append(jsonEsc(VERSION))
             .append("\",\"version\":\"").append(jsonEsc(VERSION)).append("\"");
        hello.append('}');
        ws.sendText(hello.toString(), true).join();

        Map<String, Object> info = h.welcome.await(15, TimeUnit.SECONDS, ws);
        return new Tunnel(ws, info, opts, h);
    }

    static String str(Object o) { return o == null ? "" : o.toString(); }

    /** Header-value JSON escaping. Order matters: backslashes first, then
     * quotes (issue #51: the old chained replace escaped quotes first, so a
     * value like a\"b became a\\\"b - invalid JSON). */
    static String hdrVal(String v) {
        return v.replace("\\", "\\\\").replace("\"", "\\\"");
    }

    /** Minimal JSON string escaping for control-message fields. */
    static String jsonEsc(String s) {
        StringBuilder b = new StringBuilder(s.length() + 8);
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            if (c == '"' || c == '\\') b.append('\\').append(c);
            else if (c == '\n') b.append("\\n");
            else if (c == '\r') b.append("\\r");
            else if (c == '\t') b.append("\\t");
            else b.append(c);
        }
        return b.toString();
    }

    /** The server rejected this client as below its SDK floor (hello.version ->
     * error code client_outdated). Terminal: the message is the server's own,
     * Upgrade URL included; the CLI prints it and exits 1 instead of retrying,
     * library users may catch it specifically (it is still a RuntimeException). */
    public static final class ClientOutdatedException extends RuntimeException {
        public ClientOutdatedException(String message) { super(message); }
    }

    static class WelcomeLatch {
        volatile Map<String, Object> value;
        volatile String error;
        volatile String code;
        volatile String message;
        final CountDownLatch latch = new CountDownLatch(1);
        Map<String, Object> await() throws Exception {
            latch.await();
            if (error != null) {
                // client_outdated is terminal: retrying cannot help, so it gets
                // its own type (still a RuntimeException) carrying the server's
                // message verbatim - it includes the Upgrade URL.
                if ("client_outdated".equals(code)) throw new ClientOutdatedException(String.valueOf(message));
                throw new RuntimeException("etunnel: " + error);
            }
            return value;
        }
        /** Timed wait (issue #51: a bare await() could hang connect()
         * forever if the server never sends welcome). Closes ws on timeout. */
        Map<String, Object> await(long timeout, TimeUnit unit, WebSocket ws) throws Exception {
            if (!latch.await(timeout, unit)) {
                if (ws != null) {
                    try { ws.sendClose(WebSocket.NORMAL_CLOSURE, "welcome timeout"); } catch (Exception ignored) {}
                }
                throw new RuntimeException("etunnel: no welcome within " + timeout + " " + unit);
            }
            return await();
        }
    }

    static class StreamBuf {
        Map<String, Object> req;
        final ByteArrayOutputStream body = new ByteArrayOutputStream();
    }

    static class Handler implements WebSocket.Listener {
        static final int MAX_STREAMS = 256;
        final HttpClient http;
        final int port;
        final WelcomeLatch welcome = new WelcomeLatch();
        final Map<Long, StreamBuf> streams = new ConcurrentHashMap<>();
        final StringBuilder textBuf = new StringBuilder();
        // Local HTTP calls run off the WebSocket listener thread: serve() used
        // to block on http.send(), so one slow local request serialized every
        // other stream and stalled ping/pong handling.
        final ExecutorService workers = Executors.newFixedThreadPool(32, r -> {
            Thread t = new Thread(r, "etunnel-stream");
            t.setDaemon(true);
            return t;
        });
        final AtomicInteger inFlight = new AtomicInteger();
        volatile WebSocket ws;

        final Route[] routes; // null = single-target (pre-routes behaviour)
        Handler(HttpClient http, int port, Route[] routes) { this.http = http; this.port = port; this.routes = routes; }

        @Override public void onOpen(WebSocket ws) { ws.request(1); }

        @Override public CompletionStage<?> onClose(WebSocket ws, int statusCode, String reason) {
            workers.shutdownNow();
            return null;
        }

        @Override public void onError(WebSocket ws, Throwable error) {
            workers.shutdownNow();
        }

        @Override
        public CompletionStage<?> onText(WebSocket ws, CharSequence data, boolean last) {
            textBuf.append(data);
            if (last) {
                String msg = textBuf.toString();
                textBuf.setLength(0);
                try { handleText(msg); } catch (Exception ignored) {}
            }
            ws.request(1);
            return null;
        }

        @Override
        public CompletionStage<?> onBinary(WebSocket ws, ByteBuffer data, boolean last) {
            byte[] b = new byte[data.remaining()];
            data.get(b);
            try { handleBinary(b); } catch (Exception ignored) {}
            ws.request(1);
            return null;
        }

        @Override
        public CompletionStage<?> onPing(WebSocket ws, ByteBuffer msg) {
            ws.sendPong(msg);
            ws.request(1);
            return null;
        }

        @SuppressWarnings("unchecked")
        void handleText(String msgRaw) {
            Map<String, Object> m = Json.read(msgRaw);
            String type = str(m.get("type"));
            if ("welcome".equals(type)) {
                // #338: PROTOCOL.md section 3 both-sides version gate - reject
                // newer protocols loudly; a missing proto counts as v1.
                Object proto = m.get("proto");
                if (proto instanceof Number && ((Number) proto).intValue() > 1) {
                    welcome.error = "proto_version: server speaks protocol v" + ((Number) proto).intValue() + "; update the SDK";
                    welcome.latch.countDown();
                } else {
                welcome.value = m;
                welcome.latch.countDown();
                }
            } else if ("error".equals(type)) {
                welcome.code = str(m.get("code"));
                welcome.message = str(m.get("message"));
                welcome.error = welcome.code + ": " + welcome.message;
                welcome.latch.countDown();
            } else if ("req".equals(type)) {
                long sid = ((Number) m.get("streamId")).longValue();
                if (streams.size() >= MAX_STREAMS) {
                    try { sendCtlFrame((byte) 0x03, (int) sid); } catch (Exception ignored) {}
                    return;
                }
                StreamBuf st = new StreamBuf();
                st.req = m;
                streams.put(sid, st);
            } else if ("ping".equals(type)) {
                Object ts = m.get("ts");
                ws.sendText("{\"type\":\"pong\",\"ts\":" + (ts == null ? 0 : ts) + "}", true);
            } else if ("bye".equals(type)) {
                ws.sendClose(WebSocket.NORMAL_CLOSURE, "server closed");
            }
        }

        void handleBinary(byte[] b) {
            if (b.length < 9) return;
            int kind = b[0] & 0xFF;
            int sid = ((b[1] & 0xFF) << 24) | ((b[2] & 0xFF) << 16) | ((b[3] & 0xFF) << 8) | (b[4] & 0xFF);
            int len = ((b[5] & 0xFF) << 24) | ((b[6] & 0xFF) << 16) | ((b[7] & 0xFF) << 8) | (b[8] & 0xFF);
            int avail = Math.min(len, Math.max(0, b.length - 9));
            StreamBuf st = streams.get((long) sid);
            if (st == null) return;
            if (kind == 0x01) st.body.write(b, 9, avail);
            else if (kind == 0x02) {
                streams.remove((long) sid);
                if (inFlight.incrementAndGet() > MAX_STREAMS) {
                    inFlight.decrementAndGet();
                    try { sendCtlFrame((byte) 0x03, sid); } catch (Exception ignored) {}
                    return;
                }
                try {
                    workers.execute(() -> {
                        try { serve(st, sid); }
                        finally { inFlight.decrementAndGet(); }
                    });
                } catch (RejectedExecutionException e) {
                    inFlight.decrementAndGet();
                    try { sendCtlFrame((byte) 0x03, sid); } catch (Exception ignored) {}
                }
            } else if (kind == 0x03) streams.remove((long) sid);
        }

        @SuppressWarnings("unchecked")
        void serve(StreamBuf st, int sid) {
            try {
                Map<String, Object> req = st.req;
                String method = str(req.get("method"));
                String path = str(req.get("path"));
                byte[] body = st.body.toByteArray();

                String target = "http://127.0.0.1:" + port;
                if (routes != null) {
                    RouteTarget hit = routeFor(routes, path);
                    if (hit == null) { notFound(sid); return; }
                    target = "http://" + hit.addr;
                    path = hit.path;
                }

                HttpRequest.Builder rb = HttpRequest.newBuilder()
                    .uri(URI.create(target + path))
                    .timeout(Duration.ofSeconds(120));
                Map<String, List<String>> headers = (Map<String, List<String>>) req.get("headers");
                if (headers != null) {
                    for (Map.Entry<String, List<String>> e : headers.entrySet()) {
                        String k = e.getKey();
                        if (k == null) continue;
                        String lk = k.toLowerCase();
                        if (lk.equals("connection") || lk.equals("transfer-encoding") || lk.equals("keep-alive")
                            || lk.equals("upgrade") || lk.equals("proxy-connection") || lk.equals("te")
                            || lk.equals("trailer") || lk.equals("content-length") || lk.equals("host")) continue;
                        for (String v : e.getValue()) rb.header(k, v);
                    }
                }
                boolean noBody = method.equals("GET") || method.equals("HEAD");
                rb.method(method, noBody ? HttpRequest.BodyPublishers.noBody()
                                         : HttpRequest.BodyPublishers.ofByteArray(body));
                HttpResponse<byte[]> resp;
                try {
                    resp = http.send(rb.build(), HttpResponse.BodyHandlers.ofByteArray());
                } catch (Exception e) {
                    localError(sid, e.getMessage());
                    return;
                }
                StringBuilder hb = new StringBuilder();
                resp.headers().map().forEach((k, vs) -> {
                    String lk = k.toLowerCase();
                    if (lk.equals("connection") || lk.equals("transfer-encoding") || lk.equals("content-length")
                        || lk.equals("keep-alive") || lk.equals("upgrade")) return;
                    // One JSON member per header NAME with every value in the
                    // array: the previous duplicate-key form made the server's
                    // map decode keep only the last Set-Cookie.
                    hb.append(",\"").append(hdrVal(k)).append("\":[");
                    for (int i = 0; i < vs.size(); i++) {
                        if (i > 0) hb.append(',');
                        hb.append('"').append(hdrVal(vs.get(i))).append('"');
                    }
                    hb.append(']');
                });
                ws.sendText("{\"type\":\"res\",\"streamId\":" + sid + ",\"status\":" + resp.statusCode()
                    + ",\"headers\":{" + hb.substring(Math.min(1, hb.length())) + "}}", true).join();
                byte[] payload = resp.body();
                for (int i = 0; i < payload.length; i += MAXP) {
                    int n = Math.min(MAXP, payload.length - i);
                    byte[] f = new byte[9 + n];
                    f[0] = 0x01;
                    f[1] = (byte) (sid >>> 24); f[2] = (byte) (sid >>> 16); f[3] = (byte) (sid >>> 8); f[4] = (byte) sid;
                    f[5] = (byte) (n >>> 24); f[6] = (byte) (n >>> 16); f[7] = (byte) (n >>> 8); f[8] = (byte) n;
                    System.arraycopy(payload, i, f, 9, n);
                    ws.sendBinary(ByteBuffer.wrap(f), true).join();
                }
                sendCtlFrame((byte) 0x02, sid);
            } catch (Exception e) {
                try { sendCtlFrame((byte) 0x03, sid); } catch (Exception ignored) {}
            }
        }

        void localError(int sid, String msg) {
            ws.sendText("{\"type\":\"res\",\"streamId\":" + sid
                + ",\"status\":502,\"headers\":{\"Content-Type\":[\"text/html; charset=utf-8\"]}}", true).join();
            byte[] body = localErrorPage(msg == null ? "error" : msg)
                .getBytes(java.nio.charset.StandardCharsets.UTF_8);
            byte[] f = new byte[9 + body.length];
            f[0] = 0x01;
            f[1] = (byte) (sid >>> 24); f[2] = (byte) (sid >>> 16); f[3] = (byte) (sid >>> 8); f[4] = (byte) sid;
            f[5] = (byte) (body.length >>> 24); f[6] = (byte) (body.length >>> 16); f[7] = (byte) (body.length >>> 8); f[8] = (byte) body.length;
            System.arraycopy(body, 0, f, 9, body.length);
            ws.sendBinary(ByteBuffer.wrap(f), true).join();
            sendCtlFrame((byte) 0x02, sid);
        }

        /** No route matched: answer 404 at the SDK edge (PROTOCOL.md §2). */
        void notFound(int sid) {
            ws.sendText("{\"type\":\"res\",\"streamId\":" + sid
                + ",\"status\":404,\"headers\":{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}", true).join();
            byte[] body = "404 page not found (no route matches this path)\n"
                .getBytes(java.nio.charset.StandardCharsets.UTF_8);
            byte[] f = new byte[9 + body.length];
            f[0] = 0x01;
            f[1] = (byte) (sid >>> 24); f[2] = (byte) (sid >>> 16); f[3] = (byte) (sid >>> 8); f[4] = (byte) sid;
            f[5] = (byte) (body.length >>> 24); f[6] = (byte) (body.length >>> 16); f[7] = (byte) (body.length >>> 8); f[8] = (byte) body.length;
            System.arraycopy(body, 0, f, 9, body.length);
            ws.sendBinary(ByteBuffer.wrap(f), true).join();
            sendCtlFrame((byte) 0x02, sid);
        }

        void sendCtlFrame(byte kind, int sid) {
            byte[] f = new byte[9];
            f[0] = kind;
            f[1] = (byte) (sid >>> 24); f[2] = (byte) (sid >>> 16); f[3] = (byte) (sid >>> 8); f[4] = (byte) sid;
            ws.sendBinary(ByteBuffer.wrap(f), true).join();
        }
    }

    /** Themed 502 page shown when the local app is down (same HTML as the other SDKs). */
    static final String ERR_PAGE_A =
        "<!doctype html><html><head><meta charset=\"utf-8\">\n"
        + "<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n"
        + "<title>502 - local app down</title>\n"
        + "<style>\n"
        + ":root{--bg:#0b0e14;--panel:#0d1117;--line:#21262d;--fg:#e6edf3;--dim:#8b949e;--green:#3fb950}\n"
        + "*{box-sizing:border-box;margin:0;padding:0}\n"
        + "body{font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:var(--bg);color:var(--fg);\n"
        + "display:flex;min-height:100vh;align-items:center;justify-content:center;line-height:1.6}\n"
        + "main{max-width:600px;padding:2.5rem 1.5rem;width:100%}\n"
        + ".badge{display:inline-block;border:1px solid rgba(248,81,73,.4);color:#f85149;border-radius:99px;\n"
        + "padding:.2rem .8rem;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;margin-bottom:1.1rem}\n"
        + "h1{font-size:1.6rem;letter-spacing:-.01em;margin-bottom:.4rem}\n"
        + "h1 .g{color:var(--green)}\n"
        + "p{color:var(--dim);font-size:.9rem;margin-bottom:1.4rem}\n"
        + ".panel{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:1.1rem 1.3rem;margin-bottom:1.1rem}\n"
        + ".panel .k{color:var(--dim);font-size:.72rem;text-transform:uppercase;letter-spacing:.08em;margin-bottom:.3rem}\n"
        + ".panel .v{font-size:.9rem;word-break:break-all}\n"
        + ".err{color:#f85149}\n"
        + ".tip{border-left:3px solid var(--green);padding:.8rem 1rem;margin-top:1.2rem;font-size:.82rem;color:var(--dim)}\n"
        + ".tip b{color:var(--fg)}\n"
        + "footer{margin-top:2rem;font-size:.75rem;color:var(--dim)}\n"
        + "footer a{color:#58a6ff;text-decoration:none}\n"
        + ".pulse{display:inline-block;width:.55em;height:.55em;border-radius:50%;background:var(--green);\n"
        + "margin-right:.5em;animation:p 1.2s ease-in-out infinite}\n"
        + "@keyframes p{0%,100%{opacity:1}50%{opacity:.25}}\n"
        + "@media(prefers-reduced-motion:reduce){.pulse{animation:none}}\n"
        + "</style></head><body><main>\n"
        + "<span class=\"badge\">502 local app down</span>\n"
        + "<h1>tunnel up, <span class=\"g\">local app</span> is not</h1>\n"
        + "<p>The tunnel connection is alive, but nothing answered when we knocked.</p>\n"
        + "<div class=\"panel\">\n"
        + "<div class=\"k\">error</div><div class=\"v err\">";

    static final String ERR_PAGE_B =
        "</div>\n"
        + "</div>\n"
        + "<div class=\"tip\"><span class=\"pulse\"></span><b>Fix:</b> start your local service and reload -\n"
        + "the tunnel stays connected and keeps retrying for you.</div>\n"
        + "<footer>powered by <a href=\"https://etun.uk\">etunnel</a></footer>\n"
        + "</main></body></html>";

    static String localErrorPage(String msg) {
        String esc = msg.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;");
        return ERR_PAGE_A + esc + ERR_PAGE_B;
    }

    /** Tiny JSON reader (objects/arrays/strings/numbers only). */
    static class Json {
        @SuppressWarnings("unchecked")
        static Map<String, Object> read(String s) {
            P p = new P(s);
            p.skip();
            return (Map<String, Object>) p.parse();
        }
        static class P {
            final String s; int i;
            P(String s) { this.s = s; }
            Object parse() {
                skip();
                char c = s.charAt(i);
                if (c == '{') {
                    Map<String, Object> m = new HashMap<>();
                    i++; skip();
                    if (s.charAt(i) == '}') { i++; return m; }
                    while (true) {
                        skip();
                        String k = (String) parse(); skip(); i++;
                        m.put(k, parse()); skip();
                        if (s.charAt(i) == ',') { i++; continue; }
                        i++; break;
                    }
                    return m;
                }
                if (c == '[') {
                    List<Object> l = new ArrayList<>();
                    i++; skip();
                    if (s.charAt(i) == ']') { i++; return l; }
                    while (true) {
                        l.add(parse()); skip();
                        if (s.charAt(i) == ',') { i++; continue; }
                        i++; break;
                    }
                    return l;
                }
                if (c == '"') {
                    StringBuilder b = new StringBuilder(); i++;
                    while (s.charAt(i) != '"') {
                        if (s.charAt(i) == '\\') {
                            char n = s.charAt(i + 1);
                            if (n == 'n') b.append('\n');
                            else if (n == 't') b.append('\t');
                            else if (n == 'u') { b.append((char) Integer.parseInt(s.substring(i + 2, i + 6), 16)); i += 4; }
                            else b.append(n);
                            i += 2;
                        } else { b.append(s.charAt(i)); i++; }
                    }
                    i++; return b.toString();
                }
                int j = i;
                while (j < s.length() && "+-.0123456789eE".indexOf(s.charAt(j)) >= 0) j++;
                String num = s.substring(i, j);
                i = j;
                if (num.contains(".") || num.contains("e") || num.contains("E")) return Double.parseDouble(num);
                try { return Long.parseLong(num); } catch (NumberFormatException e) { return num; }
            }
            void skip() { while (i < s.length() && Character.isWhitespace(s.charAt(i))) i++; }
        }
    }

    static final AtomicBoolean STOPPED = new AtomicBoolean(false);

    /** Exponential backoff step with +/-20% jitter, capped at 30s. */
    static long nextDelay(long delay) {
        return Math.min(30000L, delay * 2);
    }

    static long jitter(long delay) {
        return (long) (delay * (0.8 + Math.random() * 0.4));
    }

    public static void main(String[] args) throws Exception {
        String server = System.getenv().getOrDefault("ETUNNEL_SERVER", "wss://t.etun.uk/tunnel");
        int port = Integer.parseInt(args.length > 0 ? args[0]
            : System.getenv().getOrDefault("ETUNNEL_LOCAL", "3000"));
        Options o = new Options();
        o.token = System.getenv("ETUNNEL_TOKEN");
        o.subdomain = System.getenv("ETUNNEL_SUBDOMAIN");
        o.edgeProbeInterval = envEdgeProbeInterval();

        if ("0".equals(System.getenv("ETUNNEL_RECONNECT"))) {
            // original single-shot behavior
            Tunnel t = connect(server, port, o);
            System.out.println("TUNNEL_URL: " + t.url);
            Thread.currentThread().join();
            return;
        }

        Runtime.getRuntime().addShutdownHook(new Thread(() -> STOPPED.set(true), "etunnel-shutdown"));

        long delay = 500;
        String resume = ""; // server-signed token: reclaim the same subdomain on reconnect
        while (!STOPPED.get()) {
            Tunnel t = null;
            o.resume = resume.isEmpty() ? null : resume;
            try {
                t = connect(server, port, o);
            } catch (ClientOutdatedException e) {
                // The server's SDK floor moved past this build: say so once with
                // the server's message (Upgrade URL) and stop - a reconnect
                // would only hit the same error.
                System.err.println("etunnel: " + e.getMessage());
                System.exit(1);
            } catch (Exception e) {
                System.err.println("etunnel: " + (e.getMessage() == null ? e.toString() : e.getMessage()));
            }
            if (t == null) {
                if (STOPPED.get()) break;
                try { Thread.sleep(jitter(delay)); } catch (InterruptedException ie) { break; }
                delay = nextDelay(delay);
                continue;
            }

            delay = 500; // reset after a successful connect
            if (!t.resumeToken.isEmpty()) resume = t.resumeToken;
            System.out.println("TUNNEL_URL: " + t.url);

            WebSocket ws = t.ws;
            while (!STOPPED.get() && !ws.isInputClosed() && !ws.isOutputClosed()) {
                try { Thread.sleep(200); } catch (InterruptedException ie) { break; }
            }
            if (STOPPED.get()) break;

            System.err.println("etunnel: disconnected, reconnecting");
            try { Thread.sleep(jitter(delay)); } catch (InterruptedException ie) { break; }
            delay = nextDelay(delay);
        }
    }
    // --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
    //   Etunnel.LoginResult creds = Etunnel.login("https://t.etun.uk");
    // Binds a random 127.0.0.1 port, opens the browser (prints the URL when
    // headless), waits for the one-time code (10-minute budget), exchanges it.
    // Persist the result; pass apiToken as Options.token on future connects.
    public static class LoginResult {
        public final String apiToken;
        public final java.util.List<String> subdomains;
        public final String plan;
        public LoginResult(String apiToken, java.util.List<String> subdomains, String plan) {
            this.apiToken = apiToken; this.subdomains = subdomains; this.plan = plan;
        }
    }

    public interface BrowserOpener { void open(String url) throws Exception; }

    public static LoginResult login(String server) throws Exception { return login(server, null, 600); }

    public static LoginResult login(String server, BrowserOpener opener, long timeoutSec) throws Exception {
        String base = server.replaceAll("/+$", "");
        if (base.isEmpty()) throw new IllegalArgumentException("etunnel: login: server required");
        com.sun.net.httpserver.HttpServer srv = com.sun.net.httpserver.HttpServer.create(
                new java.net.InetSocketAddress("127.0.0.1", 0), 0);
        java.util.concurrent.ArrayBlockingQueue<String> q = new java.util.concurrent.ArrayBlockingQueue<>(1);
        int port = srv.getAddress().getPort();
        srv.createContext("/", ex -> {
            String code = null;
            if ("/callback".equals(ex.getRequestURI().getPath())) code = ex.getRequestURI().getQuery();
            byte[] body = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>".getBytes(java.nio.charset.StandardCharsets.UTF_8);
            ex.getResponseHeaders().set("Content-Type", "text/html; charset=utf-8");
            ex.sendResponseHeaders(code != null && code.startsWith("code=") ? 200 : 404, body.length);
            try (var os = ex.getResponseBody()) { os.write(body); }
            if (code != null && code.startsWith("code=")) {
                q.offer(java.net.URLDecoder.decode(code.substring(5), java.nio.charset.StandardCharsets.UTF_8));
            }
        });
        srv.start();
        try {
            HttpClient http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(30)).build();
            java.util.Map<String, Object> start = postJson(http, base + "/auth/cli/start",
                    "{\"redirect_uri\":\"http://127.0.0.1:" + port + "/callback\"}");
            String authUrl = (String) start.get("auth_url");
            String deviceCode = (String) start.get("device_code");
            if (authUrl == null || deviceCode == null) throw new IllegalStateException("etunnel: login: empty start payload");
            boolean opened = false;
            if (opener != null) { opener.open(authUrl); opened = true; }
            else if (!java.awt.GraphicsEnvironment.isHeadless()) {
                try { java.awt.Desktop.getDesktop().browse(java.net.URI.create(authUrl)); opened = true; }
                catch (Exception ignore) { }
            }
            if (!opened) System.err.println("etunnel: authorize in your browser: " + authUrl);
            String code = q.poll(timeoutSec, java.util.concurrent.TimeUnit.SECONDS);
            if (code == null || code.isEmpty()) throw new IllegalStateException("etunnel: login timed out");
            java.util.Map<String, Object> creds = postJson(http, base + "/auth/cli/exchange",
                    "{\"device_code\":\"" + deviceCode + "\",\"code\":\"" + code + "\"}");
            Object tok = creds.get("api_token");
            if (tok == null || ((String) tok).isEmpty()) throw new IllegalStateException("etunnel: login: no api_token in exchange response");
            java.util.List<String> subs = new ArrayList<>();
            Object raw = creds.get("subdomains");
            if (raw instanceof java.util.List) for (Object o : (java.util.List<?>) raw) subs.add(String.valueOf(o));
            return new LoginResult((String) tok, subs, String.valueOf(creds.getOrDefault("plan", "")));
        } finally { srv.stop(0); }
    }

    private static java.util.Map<String, Object> postJson(HttpClient http, String url, String jsonBody) throws Exception {
        HttpRequest req = HttpRequest.newBuilder(URI.create(url))
                .header("Content-Type", "application/json")
                .POST(HttpRequest.BodyPublishers.ofString(jsonBody)).build();
        HttpResponse<String> resp = http.send(req, HttpResponse.BodyHandlers.ofString());
        if (resp.statusCode() != 200)
            throw new IllegalStateException("etunnel: login: HTTP " + resp.statusCode() + " from " + url + ": " + resp.body().substring(0, Math.min(200, resp.body().length())));
        return Json.read(resp.body());
    }

}
