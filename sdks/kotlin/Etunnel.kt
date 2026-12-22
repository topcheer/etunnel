// etunnel SDK for Kotlin (JDK 11+ http client, zero dependencies).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
//
// Run:   kotlinc Etunnel.kt -include-runtime -d etunnel.jar && java -jar etunnel.jar 3000
// Embed: val t = Etunnel.connect("wss://t.etun.uk/tunnel", 3000)
//        println(t.url)
//
// Published as dev.ggcode:etunnel-kotlin (Maven Central) under this package -
// classes in the default package cannot be imported from a consumer module.
package dev.ggcode.etunnel

import java.io.ByteArrayOutputStream
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.net.http.WebSocket
import java.nio.ByteBuffer
import java.time.Duration
import java.util.concurrent.CompletionStage
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.ScheduledExecutorService
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean

/** Local route (PROTOCOL.md §2): path prefix -> local addr ("host:port"). */
data class Route(val prefix: String, val addr: String, val strip: Boolean = false)

// --- Edge liveness probe (PROTOCOL.md 3a, mirrors sdk/edge.go) ---
// ping/pong only proves the control socket is alive; the public hostname can
// stop routing while the socket stays up. The SDK therefore probes its own URL
// periodically and makes the result observable (Etunnel.edgeState), closing
// the tunnel only when the edge itself says it no longer knows the hostname.

/** Probe path answered by the edge itself (literal mirror of server.EdgeHealthPath). */
const val EDGE_HEALTH_PATH = "/.well-known/etunnel-health"

/** Marks a genuine edge answer (200 or 404); anything without it is "unreachable". */
const val EDGE_HEADER = "X-Etunnel-Edge"

/** What the last edge probe established about the public hostname. */
enum class EdgeState(val label: String) {
    /** No probe has completed yet (fresh tunnel, or probes disabled). */
    UNKNOWN("unknown"),
    /** The edge answered for this tunnel's hostname. */
    OK("ok"),
    /** The probe did not reach an etunnel edge from this host (offline, DNS,
     *  captive portal, proxy). Visitors may still be fine - the tunnel stays up. */
    UNREACHABLE("unreachable");
    override fun toString() = label
}

/** Options.edgeProbeInterval == Duration.ZERO means this cadence. */
val DEFAULT_EDGE_PROBE_INTERVAL: Duration = Duration.ofSeconds(60)

/** Bounds one probe request. */
val EDGE_PROBE_TIMEOUT: Duration = Duration.ofSeconds(10)

// Caps the wait before the very first probe so a short interval in tests is
// not stretched by the production delay.
private const val EDGE_PROBE_FIRST_DELAY_MS = 3_000L
// Consecutive "tunnel unknown" answers from the edge that close the tunnel.
private const val EDGE_LOST_THRESHOLD = 2
// Bounds how often a persistently unreachable edge is reported after the
// first transition line.
private const val EDGE_PROBE_FAIL_LOG_EVERY_MS = 5 * 60_000L

/** One tunnel's edge probe loop: runs on a daemon timer until the tunnel
 *  closes; never touches the local-service transport. */
private class EdgeProbe(private val t: Etunnel, interval: Duration, private val base: String) : Runnable {
    private val exec: ScheduledExecutorService = Executors.newSingleThreadScheduledExecutor { r ->
        Thread(r, "etunnel-edge-probe").apply { isDaemon = true }
    }
    private var lost = 0
    private var lastFailLog = 0L

    init {
        val every = interval.toMillis()
        // First probe after min(interval, 3s) - a short interval is not
        // stretched by the production delay.
        exec.scheduleWithFixedDelay(this, minOf(every, EDGE_PROBE_FIRST_DELAY_MS), every, TimeUnit.MILLISECONDS)
    }

    fun stop() = exec.shutdownNow()

    override fun run() {
        try {
            // Stop with the tunnel (no leaked timer): a dead socket needs no probe.
            if (t.isClosed) { stop(); return }
            step()
        } catch (e: Throwable) {
            // scheduleWithFixedDelay silently cancels a task that throws; keep looping.
            System.err.println("etunnel: edge probe: $e")
        }
    }

    private fun step() {
        val r = probe()
        lost = if (r.lost) lost + 1 else 0
        val prev = t.edgeState
        if (r.state != prev) {
            t.edgeState = r.state
            when (r.state) {
                EdgeState.OK -> System.err.println("etunnel: edge reachable: ${t.hostname} routes to this tunnel")
                EdgeState.UNREACHABLE -> {
                    System.err.println("etunnel: edge unreachable: ${r.err} (the public URL may not work from this host; tunnel kept)")
                    lastFailLog = System.currentTimeMillis()
                }
                EdgeState.UNKNOWN -> {}
            }
        } else if (r.state == EdgeState.UNREACHABLE && System.currentTimeMillis() - lastFailLog >= EDGE_PROBE_FAIL_LOG_EVERY_MS) {
            System.err.println("etunnel: edge still unreachable: ${r.err}")
            lastFailLog = System.currentTimeMillis()
        }
        if (lost >= EDGE_LOST_THRESHOLD) {
            System.err.println("etunnel: edge does not know this tunnel ($lost consecutive probes): closing so a reconnect re-lands it")
            t.close("edge lost tunnel")
            stop()
        }
    }

    private class Probe(val state: EdgeState, val lost: Boolean, val err: String?)

    private fun unreachable(err: String) = Probe(EdgeState.UNREACHABLE, false, err)

    /** One GET classified per PROTOCOL.md 3a. lost is true only for a marked
     *  404; every other failure is unreachable. */
    private fun probe(): Probe {
        val target = (if (base.isEmpty()) t.url else base) + EDGE_HEALTH_PATH
        val resp: HttpResponse<Void>
        try {
            val req = HttpRequest.newBuilder(URI.create(target))
                .timeout(EDGE_PROBE_TIMEOUT)
                .header("Accept", "application/json")
                .header("Cache-Control", "no-store")
                .header("User-Agent", "etunnel-edge-probe/${Etunnel.VERSION}")
                .GET()
                .build()
            // When `base` overrides the URL the Go SDK still sends
            // Host: <welcome.hostname> (the edge routes and vouches by Host).
            // java.net.http refuses a restricted Host header on the builder, so
            // the override is probed under its own host.
            resp = Etunnel.EDGE_HTTP.send(req, HttpResponse.BodyHandlers.discarding())
        } catch (e: Exception) {
            return unreachable("etunnel: edge probe: ${e.message ?: e.toString()}")
        }
        val code = resp.statusCode()
        if (resp.headers().firstValue(EDGE_HEADER).isEmpty)
            return unreachable("etunnel: edge probe: ${t.hostname} answered $code without $EDGE_HEADER (not an etunnel edge)")
        return when (code) {
            200 -> Probe(EdgeState.OK, false, null)
            404 -> Probe(EdgeState.UNKNOWN, true, "etunnel: edge probe: ${t.hostname}: edge reports no tunnel for this hostname")
            else -> unreachable("etunnel: edge probe: ${t.hostname}: unexpected status $code")
        }
    }
}

/** ETUNNEL_EDGE_PROBE_INTERVAL_MS (CLI): absent/0 = 60s default, negative disables. */
private fun envEdgeProbeInterval(): Duration? =
    System.getenv("ETUNNEL_EDGE_PROBE_INTERVAL_MS")?.trim()?.takeIf { it.isNotEmpty() }
        ?.toLongOrNull()?.let { Duration.ofMillis(it) }

object Json {
    // minimal JSON reader for flat control messages
    fun read(s: String): Map<String, Any?> = parse(s, IntArray(1)) as Map<String, Any?>

    private fun parse(s: String, pos: IntArray): Any? {
        skip(s, pos)
        return when (s[pos[0]]) {
            '{' -> {
                val m = HashMap<String, Any?>()
                pos[0]++
                skip(s, pos)
                if (s[pos[0]] == '}') { pos[0]++; return m }
                while (true) {
                    skip(s, pos)
                    val k = parse(s, pos) as String
                    skip(s, pos); pos[0]++ // ':'
                    m[k] = parse(s, pos)
                    skip(s, pos)
                    if (s[pos[0]] == ',') { pos[0]++; continue }
                    pos[0]++; break
                }
                m
            }
            '[' -> {
                val l = ArrayList<Any?>()
                pos[0]++
                skip(s, pos)
                if (s[pos[0]] == ']') { pos[0]++; return l }
                while (true) {
                    l.add(parse(s, pos))
                    skip(s, pos)
                    if (s[pos[0]] == ',') { pos[0]++; continue }
                    pos[0]++; break
                }
                l
            }
            '"' -> {
                val b = StringBuilder()
                pos[0]++
                while (s[pos[0]] != '"') {
                    if (s[pos[0]] == '\\') {
                        val n = s[pos[0] + 1]
                        when (n) {
                            'n' -> b.append('\n')
                            't' -> b.append('\t')
                            'u' -> { b.append(s.substring(pos[0] + 2, pos[0] + 6).toInt(16).toChar()); pos[0] += 4 }
                            else -> b.append(n)
                        }
                        pos[0] += 2
                    } else { b.append(s[pos[0]]); pos[0]++ }
                }
                pos[0]++
                b.toString()
            }
            else -> {
                val j = pos[0]
                while (pos[0] < s.length && "+-.0123456789eE".indexOf(s[pos[0]]) >= 0) pos[0]++
                val num = s.substring(j, pos[0])
                num.toLongOrNull() ?: num.toDoubleOrNull() ?: num
            }
        }
    }

    private fun skip(s: String, pos: IntArray) {
        while (pos[0] < s.length && s[pos[0]].isWhitespace()) pos[0]++
    }

    fun esc(s: String) = s.replace("\\", "\\\\").replace("\"", "\\\"").replace("\n", "\\n")
}

class Etunnel private constructor(val url: String, val resumeToken: String, val hostname: String,
                                private val ws: WebSocket) {
    private val closed = AtomicBoolean(false)
    /** Started by connect() unless probing is disabled. */
    private var probe: EdgeProbe? = null

    /** Result of the most recent edge probe (UNKNOWN until the first one completes). */
    @Volatile var edgeState: EdgeState = EdgeState.UNKNOWN
        internal set

    /** Reason carried by the bye that closed this tunnel ("" while open). */
    @Volatile var closeReason: String = ""
        private set

    /** True once close() ran or the socket is gone. */
    val isClosed: Boolean get() = closed.get() || ws.isInputClosed || ws.isOutputClosed

    fun close() = close("client closed")

    /** Sends bye with `reason` and closes the socket; idempotent. Stops the edge probe. */
    fun close(reason: String) {
        if (!closed.compareAndSet(false, true)) return
        closeReason = reason.ifEmpty { "client closed" }
        probe?.stop()
        try { ws.sendText("{\"type\":\"bye\",\"reason\":\"${Json.esc(closeReason)}\"}", true).join() } catch (_: Exception) {}
        try { ws.sendClose(WebSocket.NORMAL_CLOSURE, "bye") } catch (_: Exception) {}
    }

    companion object {
        const val MAXP = 32768

        /** SDK version reported in hello.version (PROTOCOL.md). Stamped by
         * scripts/bump-release.py in lockstep with the VERSION file - the only
         * place the version lives in this source. */
        const val VERSION = "1.7.58"

        // Process-level shared clients (issue #51): connect() used to build two
        // fresh HttpClients per call; error paths leaked them (JDK < 21 selector
        // threads are non-daemon). The local client never goes through a system
        // proxy - 127.0.0.1 is always direct (NO_PROXY, macOS global-proxy trap).
        private val LOCAL_HTTP = HttpClient.newBuilder()
            .connectTimeout(Duration.ofSeconds(10))
            .proxy(java.net.ProxySelector.of(null))
            .build()
        private val WS_HTTP = HttpClient.newBuilder()
            .connectTimeout(Duration.ofSeconds(15))
            .build()
        // The edge probe deliberately uses the host's default network path (default
        // proxy selector, environment proxies honoured): it must see what a local
        // browser would see, not LOCAL_HTTP, which bypasses proxies for the local
        // service. connectTimeout is a floor; the per-request timeout bounds the rest.
        internal val EDGE_HTTP = HttpClient.newBuilder()
            .connectTimeout(EDGE_PROBE_TIMEOUT)
            .build()

        private val HOP = setOf("connection", "transfer-encoding", "keep-alive", "upgrade",
            "proxy-connection", "te", "trailer", "content-length", "host")

        // Handle of the last established socket, so the CLI can watch for a disconnect.
        @Volatile var lastWs: WebSocket? = null

        class Handler(val http: HttpClient, val port: Int, val routes: List<Route>? = null) : WebSocket.Listener {
            val welcome = CountDownLatch(1)
            @Volatile var info: Map<String, Any?>? = null
            @Volatile var error: String? = null
            @Volatile var errorCode: String? = null
            @Volatile var errorMessage: String? = null
            val streams = ConcurrentHashMap<Int, Pair<Map<String, Any?>, ByteArrayOutputStream>>()
            val textBuf = StringBuilder()
            @Volatile lateinit var ws: WebSocket

            override fun onOpen(ws: WebSocket) { ws.request(1) }

            override fun onText(ws: WebSocket, data: CharSequence, last: Boolean): CompletionStage<*>? {
                textBuf.append(data)
                if (last) {
                    val msg = textBuf.toString()
                    textBuf.setLength(0)
                    try { handleText(msg) } catch (_: Exception) {}
                }
                ws.request(1)
                return null
            }

            override fun onBinary(ws: WebSocket, data: ByteBuffer, last: Boolean): CompletionStage<*>? {
                val b = ByteArray(data.remaining())
                data.get(b)
                try { handleBinary(b) } catch (_: Exception) {}
                ws.request(1)
                return null
            }

            override fun onPing(ws: WebSocket, message: ByteBuffer): CompletionStage<*>? {
                ws.sendPong(message)
                ws.request(1)
                return null
            }

            fun handleText(msg: String) {
                val m = Json.read(msg)
                when (m["type"]) {
                    "welcome" -> {
                        // #338: PROTOCOL.md section 3 both-sides version gate -
                        // reject newer protocols loudly; missing proto = v1.
                        val p = (m["proto"] as? Number)?.toInt() ?: 1
                        if (p > 1) {
                            error = "proto_version: server speaks protocol v$p; update the SDK"
                            welcome.countDown()
                        } else {
                            info = m
                            welcome.countDown()
                        }
                    }
                    "error" -> {
                        errorCode = m["code"] as? String
                        errorMessage = m["message"] as? String
                        error = "${m["code"]}: ${m["message"] ?: ""}"
                        welcome.countDown()
                    }
                    "req" -> {
                        val sid = (m["streamId"] as Number).toInt()
                        streams[sid] = m to ByteArrayOutputStream()
                    }
                    "ping" -> ws.sendText("{\"type\":\"pong\",\"ts\":${m["ts"] ?: 0}}", true)
                    "bye" -> ws.sendClose(WebSocket.NORMAL_CLOSURE, "server closed")
                }
            }

            fun handleBinary(b: ByteArray) {
                if (b.size < 9) return
                val kind = b[0].toInt() and 0xFF
                val sid = ((b[1].toInt() and 0xFF) shl 24) or ((b[2].toInt() and 0xFF) shl 16) or
                    ((b[3].toInt() and 0xFF) shl 8) or (b[4].toInt() and 0xFF)
                val st = streams[sid] ?: return
                when (kind) {
                    0x01 -> st.second.write(b, 9, b.size - 9)
                    0x02 -> { streams.remove(sid); serve(st.first, st.second.toByteArray(), sid) }
                    0x03 -> streams.remove(sid)
                }
            }

            @Suppress("UNCHECKED_CAST")
            fun serve(req: Map<String, Any?>, body: ByteArray, sid: Int) {
                try {
                    val method = req["method"] as String
                    var path = req["path"] as? String ?: "/"
                    var target = "http://127.0.0.1:$port"
                    if (routes != null) {
                        val hit = routeFor(routes, path) ?: run { notFound(sid); return }
                        target = "http://${hit.first}"
                        path = hit.second
                    }
                    val rb = HttpRequest.newBuilder()
                        .uri(URI.create("$target$path"))
                        .timeout(Duration.ofSeconds(120))
                    (req["headers"] as? Map<String, List<String>>)?.forEach { (k, vs) ->
                        val lk = k.lowercase()
                        if (k != null && !HOP.contains(lk)) {
                            vs.forEach { rb.header(k, it) }
                        }
                    }
                    val noBody = method == "GET" || method == "HEAD"
                    rb.method(method,
                        if (noBody) HttpRequest.BodyPublishers.noBody() else HttpRequest.BodyPublishers.ofByteArray(body))
                    val resp: HttpResponse<ByteArray>
                    try {
                        resp = http.send(rb.build(), HttpResponse.BodyHandlers.ofByteArray())
                    } catch (e: Exception) {
                        localError(sid, e.message ?: "error")
                        return
                    }
                    val hb = StringBuilder()
                    resp.headers().map().forEach { (k, vs) ->
                        val lk = k.lowercase()
                        if (!HOP.contains(lk) && lk != "content-length" && lk != "transfer-encoding") {
                            vs.forEach { hb.append(",\"$k\":[\"").append(Json.esc(it)).append("\"]") }
                        }
                    }
                    val hdrJson = if (hb.isEmpty()) "" else hb.substring(1)
                    ws.sendText("{\"type\":\"res\",\"streamId\":$sid,\"status\":${resp.statusCode()},\"headers\":{$hdrJson}}", true).join()
                    val payload = resp.body()
                    var i = 0
                    while (i < payload.size) {
                        val n = minOf(MAXP, payload.size - i)
                        val f = ByteArray(9 + n)
                        f[0] = 0x01
                        putSid(f, sid)
                        putLen(f, n)
                        System.arraycopy(payload, i, f, 9, n)
                        ws.sendBinary(ByteBuffer.wrap(f), true).join()
                        i += n
                    }
                    ctl(0x02, sid)
                } catch (_: Exception) {
                    try { ctl(0x03, sid) } catch (_: Exception) {}
                }
            }

            fun localError(sid: Int, msg: String?) {
                ws.sendText("{\"type\":\"res\",\"streamId\":$sid,\"status\":502,\"headers\":{\"Content-Type\":[\"text/html; charset=utf-8\"]}}", true).join()
                val body = localErrorPage(msg ?: "error").toByteArray()
                val f = ByteArray(9 + body.size)
                f[0] = 0x01
                putSid(f, sid); putLen(f, body.size)
                System.arraycopy(body, 0, f, 9, body.size)
                ws.sendBinary(ByteBuffer.wrap(f), true).join()
                ctl(0x02, sid)
            }

            /** No route matched: answer 404 at the SDK edge (PROTOCOL.md §2). */
            fun notFound(sid: Int) {
                ws.sendText("{\"type\":\"res\",\"streamId\":$sid,\"status\":404,\"headers\":{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}", true).join()
                val body = "404 page not found (no route matches this path)\n".toByteArray()
                val f = ByteArray(9 + body.size)
                f[0] = 0x01
                putSid(f, sid); putLen(f, body.size)
                System.arraycopy(body, 0, f, 9, body.size)
                ws.sendBinary(ByteBuffer.wrap(f), true).join()
                ctl(0x02, sid)
            }

            // Themed 502 page shown when the local app is down (same HTML as the other SDKs).
            fun localErrorPage(msg: String): String {
                val esc = msg.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
                return """<!doctype html><html><head><meta charset="utf-8">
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
</main></body></html>"""
            }

            fun ctl(kind: Byte, sid: Int) {
                val f = ByteArray(9)
                f[0] = kind
                putSid(f, sid)
                ws.sendBinary(ByteBuffer.wrap(f), true).join()
            }

            fun putSid(f: ByteArray, sid: Int) {
                f[1] = (sid ushr 24).toByte(); f[2] = (sid ushr 16).toByte()
                f[3] = (sid ushr 8).toByte(); f[4] = sid.toByte()
            }

            fun putLen(f: ByteArray, n: Int) {
                f[5] = (n ushr 24).toByte(); f[6] = (n ushr 16).toByte()
                f[7] = (n ushr 8).toByte(); f[8] = n.toByte()
            }
        }

        /** Validate + compile a route table: trims trailing slashes ("/" stays),
         *  rejects duplicates and malformed prefixes, sorts longest-first. */
        fun normalizeRoutes(routes: List<Route>): List<Route> {
            val out = ArrayList<Route>()
            val seen = HashSet<String>()
            routes.forEachIndexed { i, r ->
                require(r.prefix.isNotEmpty()) { "etunnel: route[$i]: prefix is required (use \"/\" for the fallback route)" }
                require(r.addr.isNotEmpty()) { "etunnel: route[$i]: addr is required" }
                require(r.prefix.startsWith("/")) { "etunnel: route[$i]: prefix \"${r.prefix}\" must start with '/'" }
                var p = r.prefix
                while (p.length > 1 && p.endsWith("/")) p = p.dropLast(1)
                require(seen.add(p)) { "etunnel: route[$i]: duplicate prefix \"$p\"" }
                out.add(Route(p, r.addr, r.strip))
            }
            return out.sortedByDescending { it.prefix.length }
        }

        /** Resolve "path?query" (segment boundaries; strip keeps the query
         *  byte-for-byte). null when nothing matches. */
        fun routeFor(routes: List<Route>, pathAndQuery: String): Pair<String, String>? {
            val qi = pathAndQuery.indexOf('?')
            val path = if (qi >= 0) pathAndQuery.substring(0, qi) else pathAndQuery
            val query = if (qi >= 0) pathAndQuery.substring(qi) else ""
            for (r in routes) {
                if (!(r.prefix == "/" || path == r.prefix || path.startsWith(r.prefix + "/"))) continue
                var p = path
                if (r.strip && r.prefix != "/") p = if (path == r.prefix) "/" else path.substring(r.prefix.length)
                return r.addr to p + query
            }
            return null
        }

        fun connect(server: String, localPort: Int, token: String? = null, subdomain: String? = null,
                    resume: String? = null, routes: List<Route>? = null,
                    edgeProbeInterval: Duration = Duration.ZERO, edgeProbeUrl: String? = null,
                    policy: String? = null): Etunnel {
            policy?.takeIf { it.isNotEmpty() }?.let { Json.read(it) } // must be a JSON object
            val http = LOCAL_HTTP
            val norm = routes?.let { normalizeRoutes(it) }
            if (norm != null && norm.isEmpty()) throw IllegalArgumentException("etunnel: routes must not be empty")
            val h = Handler(http, localPort, norm)
            val ws = WS_HTTP
                .newWebSocketBuilder()
                .subprotocols("etunnel-v1")
                .connectTimeout(Duration.ofSeconds(15))
                .buildAsync(URI.create(server), h)
                .join()
            h.ws = ws
            lastWs = ws

            val hello = buildString {
                append("{\"type\":\"hello\",\"proto\":1")
                subdomain?.let { append(",\"subdomain\":\"${Json.esc(it)}\"") }
                token?.let { append(",\"token\":\"${Json.esc(it)}\"") }
                // resume: server-signed token from a previous welcome; the server then
                // hands back the same subdomain instead of allocating a new one.
                resume?.takeIf { it.isNotEmpty() }?.let { append(",\"resume\":\"${Json.esc(it)}\"") }
                policy?.takeIf { it.isNotEmpty() }?.let { append(",\"policy\":$it") }
                append(",\"client\":\"etunnel-kotlin/$VERSION\",\"version\":\"$VERSION\"}")
            }
            ws.sendText(hello, true).join()

            // Timed wait (issue #51): a bare await() hung forever if the server
            // completed the handshake but never sent welcome.
            if (!h.welcome.await(15, java.util.concurrent.TimeUnit.SECONDS)) {
                try { ws.sendClose(WebSocket.NORMAL_CLOSURE, "welcome timeout") } catch (_: Exception) {}
                throw RuntimeException("etunnel: no welcome within 15 SECONDS")
            }
            h.error?.let {
                // client_outdated is terminal (the message carries the Upgrade
                // URL): its own type so the CLI can stop instead of retrying.
                if (h.errorCode == "client_outdated") throw ClientOutdatedException(h.errorMessage ?: it)
                throw RuntimeException("etunnel: $it")
            }
            val info = h.info ?: error("no welcome")
            // Edge liveness probe (PROTOCOL.md 3a): null interval = disabled. The
            // base override is trimmed of trailing slashes like the Go SDK.
            val interval = when {
                edgeProbeInterval.isZero -> DEFAULT_EDGE_PROBE_INTERVAL
                edgeProbeInterval.isNegative -> null
                else -> edgeProbeInterval
            }
            val base = edgeProbeUrl?.trimEnd('/') ?: ""
            val t = Etunnel(info["url"] as String, info["resumeToken"] as? String ?: "",
                info["hostname"] as? String ?: "", ws)
            if (interval != null) t.probe = EdgeProbe(t, interval, base)
            return t
        }
    }
}

/** The server rejected this client as below its SDK floor (hello.version ->
 * error code client_outdated). Terminal: the message is the server's own, Upgrade
 * URL included; the CLI prints it and exits 1 instead of retrying, library users
 * may catch it specifically (it is still a RuntimeException). */
class ClientOutdatedException(message: String) : RuntimeException(message)

fun main(args: Array<String>) {
    val server = System.getenv("ETUNNEL_SERVER") ?: "wss://t.etun.uk/tunnel"
    val port = (args.getOrNull(0) ?: System.getenv("ETUNNEL_LOCAL") ?: "3000").toInt()
    val token = System.getenv("ETUNNEL_TOKEN")
    val subdomain = System.getenv("ETUNNEL_SUBDOMAIN")
    val edgeProbeInterval = envEdgeProbeInterval() ?: Duration.ZERO

    if (System.getenv("ETUNNEL_RECONNECT") == "0") {
        // original single-shot behavior
        try {
            val t = Etunnel.connect(server, port, token, subdomain, edgeProbeInterval = edgeProbeInterval)
            println("TUNNEL_URL: ${t.url}")
        } catch (e: ClientOutdatedException) {
            System.err.println("etunnel: ${e.message}")
            kotlin.system.exitProcess(1)
        } catch (e: Exception) {
            System.err.println("etunnel: ${e.message}")
            kotlin.system.exitProcess(1)
        }
        Thread.currentThread().join()
        return
    }

    val stopped = AtomicBoolean(false)
    Runtime.getRuntime().addShutdownHook(Thread({ stopped.set(true) }, "etunnel-shutdown"))

    var delay = 500L
    var resume = "" // server-signed token: reclaim the same subdomain on reconnect
    while (!stopped.get()) {
        var t: Etunnel? = null
        try {
            t = Etunnel.connect(server, port, token, subdomain, resume.ifEmpty { null },
                edgeProbeInterval = edgeProbeInterval)
        } catch (e: ClientOutdatedException) {
            // The server's SDK floor moved past this build: print its message
            // (Upgrade URL) once and stop - a reconnect would only re-fail.
            System.err.println("etunnel: ${e.message}")
            kotlin.system.exitProcess(1)
        } catch (e: Exception) {
            System.err.println("etunnel: ${e.message ?: e.toString()}")
        }
        if (t == null) {
            if (stopped.get()) break
            try { Thread.sleep(jitter(delay)) } catch (ie: InterruptedException) { break }
            delay = nextDelay(delay)
            continue
        }

        delay = 500L // reset after a successful connect
        if (t.resumeToken.isNotEmpty()) resume = t.resumeToken
        println("TUNNEL_URL: ${t.url}")

        val ws = Etunnel.lastWs
        while (!stopped.get() && ws != null && !ws.isInputClosed && !ws.isOutputClosed) {
            try { Thread.sleep(200) } catch (ie: InterruptedException) { break }
        }
        if (stopped.get()) break

        System.err.println("etunnel: disconnected, reconnecting")
        try { Thread.sleep(jitter(delay)) } catch (ie: InterruptedException) { break }
        delay = nextDelay(delay)
    }
}

/** Exponential backoff step, capped at 30s. */
private fun nextDelay(delay: Long): Long = minOf(30000L, delay * 2)

/** +/-20% jitter so many clients don't retry in lockstep. */
private fun jitter(delay: Long): Long = (delay * (0.8 + Math.random() * 0.4)).toLong()

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
//   val creds = Etunnel.login("https://t.etun.uk")   // opens the browser
// Persist creds.apiToken; pass it as the token option on future connects.
data class LoginResult(val apiToken: String, val subdomains: List<String>, val plan: String)

fun interface BrowserOpener { fun open(url: String) }

@JvmOverloads
fun login(server: String, opener: BrowserOpener? = null, timeoutSec: Long = 600): LoginResult {
    val base = server.trimEnd('/')
    require(base.isNotEmpty()) { "etunnel: login: server required" }
    val srv = com.sun.net.httpserver.HttpServer.create(java.net.InetSocketAddress("127.0.0.1", 0), 0)
    val q = java.util.concurrent.ArrayBlockingQueue<String>(1)
    val port = srv.address.port
    srv.createContext("/") { ex ->
        val code = ex.requestURI.query?.takeIf { ex.requestURI.path == "/callback" && it.startsWith("code=") }
        val body = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>".toByteArray()
        ex.responseHeaders.set("Content-Type", "text/html; charset=utf-8")
        ex.sendResponseHeaders(if (code != null) 200 else 404, body.size.toLong())
        ex.responseBody.use { it.write(body) }
        if (code != null) q.offer(java.net.URLDecoder.decode(code.substring(5), Charsets.UTF_8))
    }
    srv.start()
    try {
        val http = java.net.http.HttpClient.newBuilder().connectTimeout(java.time.Duration.ofSeconds(30)).build()
        val start = Json.read(etLoginPostJson(http, base + "/auth/cli/start",
            "{\"redirect_uri\":\"http://127.0.0.1:$port/callback\"}"))
        val authUrl = start["auth_url"] as? String ?: throw IllegalStateException("etunnel: login: empty start payload")
        val deviceCode = start["device_code"] as? String ?: throw IllegalStateException("etunnel: login: empty start payload")
        var opened = false
        if (opener != null) { opener.open(authUrl); opened = true }
        else if (!java.awt.GraphicsEnvironment.isHeadless()) {
            try { java.awt.Desktop.getDesktop().browse(java.net.URI.create(authUrl)); opened = true } catch (_: Exception) {}
        }
        if (!opened) System.err.println("etunnel: authorize in your browser: $authUrl")
        val code = q.poll(timeoutSec, java.util.concurrent.TimeUnit.SECONDS)
            ?: throw IllegalStateException("etunnel: login timed out")
        if (code.isEmpty()) throw IllegalStateException("etunnel: login timed out")
        val creds = Json.read(etLoginPostJson(http, base + "/auth/cli/exchange",
            "{\"device_code\":\"$deviceCode\",\"code\":\"$code\"}"))
        val tok = creds["api_token"] as? String
        if (tok.isNullOrEmpty()) throw IllegalStateException("etunnel: login: no api_token in exchange response")
        val subs = (creds["subdomains"] as? List<*>)?.map { it.toString() } ?: emptyList()
        return LoginResult(tok, subs, creds["plan"]?.toString() ?: "")
    } finally { srv.stop(0) }
}

private fun etLoginPostJson(http: java.net.http.HttpClient, url: String, jsonBody: String): String {
    val req = java.net.http.HttpRequest.newBuilder(java.net.URI.create(url))
        .header("Content-Type", "application/json")
        .POST(java.net.http.HttpRequest.BodyPublishers.ofString(jsonBody)).build()
    val resp = http.send(req, java.net.http.HttpResponse.BodyHandlers.ofString())
    check(resp.statusCode() == 200) { "etunnel: login: HTTP ${resp.statusCode()} from $url: ${resp.body().take(200)}" }
    return resp.body()
}
