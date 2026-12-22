// etunnel SDK for Scala (JDK 11+ java.net.http, zero dependencies).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
//
// Run:   scala Etunnel.scala 3000
// Embed: val t = Etunnel.connect("wss://t.etun.uk/tunnel", 3000)
//        println(t.url)
//
// Published as dev.ggcode:etunnel_2.13 / dev.ggcode:etunnel_3 (Maven Central)
// under this package: objects in the empty package cannot be referenced from
// a consumer's own package (Scala 2.13 and 3 alike).
package dev.ggcode.etunnel

import java.io.ByteArrayOutputStream
import java.net.URI
import java.net.http.{HttpClient, HttpRequest, HttpResponse, WebSocket}
import java.nio.ByteBuffer
import java.time.Duration
import java.util.concurrent.{CompletionStage, ConcurrentHashMap, CountDownLatch, Executors, ScheduledExecutorService, TimeUnit}
import java.util.concurrent.atomic.AtomicBoolean
import scala.collection.mutable

object MiniJson {
  // Minimal JSON parser for flat control messages (objects/arrays/strings/numbers).
  def read(s: String): Map[String, Any] = {
    val p = new P(s)
    p.parse().asInstanceOf[Map[String, Any]]
  }

  private class P(val s: String) {
    var i = 0
    def parse(): Any = {
      skip()
      s(i) match {
        case '{' =>
          i += 1; skip()
          val m = mutable.Map[String, Any]()
          if (s(i) == '}') { i += 1; return m.toMap }
          while (true) {
            skip()
            val k = parse().asInstanceOf[String]
            skip(); i += 1 // ':'
            m(k) = parse()
            skip()
            if (s(i) == ',') { i += 1 } else { i += 1; return m.toMap }
          }
          m.toMap
        case '[' =>
          i += 1; skip()
          val l = mutable.ListBuffer[Any]()
          if (s(i) == ']') { i += 1; return l.toList }
          while (true) {
            l += parse()
            skip()
            if (s(i) == ',') { i += 1 } else { i += 1; return l.toList }
          }
          l.toList
        case '"' =>
          val b = new StringBuilder
          i += 1
          while (s(i) != '"') {
            if (s(i) == '\\') {
              s(i + 1) match {
                case 'n' => b += '\n'
                case 't' => b += '\t'
                case 'u' => b += Integer.parseInt(s.substring(i + 2, i + 6), 16).toChar; i += 4
                case c => b += c
              }
              i += 2
            } else { b += s(i); i += 1 }
          }
          i += 1
          b.toString
        case _ =>
          val j = i
          while (i < s.length && "+-.0123456789eE".indexOf(s(i)) >= 0) i += 1
          val num = s.substring(j, i)
          try num.toLong catch { case _: NumberFormatException => num.toDouble }
      }
    }
    // java.lang.Character, not scala.Char: the implicit-extension form
    // (s(i).isWhitespace) has drifted across Scala binary versions and
    // blew up as NoSuchMethodError under mixed scala3/2.13 classpaths (#149).
    def skip(): Unit = while (i < s.length && java.lang.Character.isWhitespace(s(i))) i += 1
  }

  def esc(x: String): String =
    x.replace("\\", "\\\\").replace("\"", "\\\"").replace("\n", "\\n")
}

object Etunnel {
  /** SDK version reported in hello.version; stamped by scripts/bump-release.py. */
  val VERSION = "1.7.56"

  /** The server flagged this client as too old (error code client_outdated).
   * Terminal: retrying cannot help - the CLI must exit non-zero instead of
   * reconnecting. The message is the server's own, Upgrade URL included. */
  class ClientOutdatedException(message: String) extends RuntimeException(message)

  /** A live tunnel: the assigned URL plus the token that reclaims it on reconnect.
    * `hostname` is the public name the edge routes. The edge liveness probe
    * started by connect() lives in a body field (not a constructor parameter),
    * so equality/apply/copy stay on the three welcome values. */
  final case class Tunnel(url: String, resumeToken: String, hostname: String = "") {
    /** Started by connect(); null when probing is disabled. */
    private[etunnel] var probe: EdgeProbe = _

    /** Result of the most recent edge probe (Unknown until the first one completes). */
    def edgeState(): EdgeState = if (probe == null) EdgeState.Unknown else probe.state

    /** Reason carried by the bye that closed this tunnel ("" while open). */
    def closeReason(): String = if (probe == null) "" else probe.closeReason

    /** True once close() ran or the socket is gone. */
    def isClosed: Boolean = probe != null && probe.isClosed

    def close(): Unit = close("client closed")

    /** Sends bye with `reason` and closes the socket; idempotent. Stops the edge probe. */
    def close(reason: String): Unit = if (probe != null) probe.close(reason)
  }

  // --- Edge liveness probe (PROTOCOL.md 3a, mirrors sdk/edge.go) ---
  // ping/pong only proves the control socket is alive; the public hostname can
  // stop routing while the socket stays up. The SDK therefore probes its own
  // URL periodically and makes the result observable (Tunnel.edgeState),
  // closing the tunnel only when the edge itself says it no longer knows the
  // hostname (a reconnect re-lands it).

  /** Probe path answered by the edge itself (literal mirror of server.EdgeHealthPath). */
  val EdgeHealthPath = "/.well-known/etunnel-health"
  /** Marks a genuine edge answer (200 or 404); anything without it is "unreachable". */
  val EdgeHeader = "X-Etunnel-Edge"
  /** connect(edgeProbeInterval = 0) means this cadence (ms). */
  val DefaultEdgeProbeIntervalMs = 60_000L
  /** Bounds one probe request (ms). */
  val EdgeProbeTimeoutMs = 10_000L
  // Caps the wait before the very first probe so a short interval in tests is
  // not stretched by the production delay.
  private val EdgeProbeFirstDelayMs = 3_000L
  // Consecutive "tunnel unknown" answers from the edge that close the tunnel.
  private val EdgeLostThreshold = 2
  // Bounds how often a persistently unreachable edge is reported after the
  // first transition line.
  private val EdgeProbeFailLogEveryMs = 5 * 60_000L

  /** What the last edge probe established about the public hostname. */
  sealed trait EdgeState { def label: String; override def toString: String = label }
  object EdgeState {
    /** No probe has completed yet (fresh tunnel, or probes disabled). */
    case object Unknown extends EdgeState { val label = "unknown" }
    /** The edge answered for this tunnel's hostname. */
    case object Ok extends EdgeState { val label = "ok" }
    /** The probe did not reach an etunnel edge from this host (offline, DNS,
      * captive portal, proxy). Visitors may still be fine - the tunnel stays up. */
    case object Unreachable extends EdgeState { val label = "unreachable" }
  }

  // The probe deliberately uses the host's default network path (default proxy
  // selector, environment proxies honoured): it must see what a local browser
  // would see, not localHttp, which bypasses proxies for the local service.
  private val edgeHttp = HttpClient.newBuilder()
    .connectTimeout(Duration.ofMillis(EdgeProbeTimeoutMs))
    .build()

  /** One tunnel's edge probe loop: runs on a daemon timer until the tunnel
    * closes; never touches the local-service transport. */
  private[etunnel] final class EdgeProbe(ws: WebSocket, url: String, hostname: String, intervalMs: Long, base: String)
      extends Runnable {
    @volatile var state: EdgeState = EdgeState.Unknown
    @volatile var closeReason: String = ""
    private val closed = new AtomicBoolean(false)
    private val exec: ScheduledExecutorService = Executors.newSingleThreadScheduledExecutor { r =>
      val t = new Thread(r, "etunnel-edge-probe")
      t.setDaemon(true)
      t
    }
    private var lost = 0
    private var lastFailLog = 0L

    // First probe after min(interval, 3s) - a short interval is not stretched
    // by the production delay.
    exec.scheduleWithFixedDelay(this, math.min(intervalMs, EdgeProbeFirstDelayMs), intervalMs, TimeUnit.MILLISECONDS)

    def isClosed: Boolean = closed.get || ws.isInputClosed || ws.isOutputClosed
    def stop(): Unit = exec.shutdownNow()

    def close(reason: String): Unit = {
      if (!closed.compareAndSet(false, true)) return
      closeReason = if (reason == null || reason.isEmpty) "client closed" else reason
      stop()
      try ws.sendText(s"""{"type":"bye","reason":"${MiniJson.esc(closeReason)}"}""", true).join()
      catch { case _: Exception => }
      try ws.sendClose(WebSocket.NORMAL_CLOSURE, "bye") catch { case _: Exception => }
    }

    override def run(): Unit =
      try {
        // Stop with the tunnel (no leaked timer): a dead socket needs no probe.
        if (isClosed) { stop(); return }
        step()
      } catch {
        // scheduleWithFixedDelay silently cancels a task that throws; keep looping.
        case e: Throwable => System.err.println(s"etunnel: edge probe: $e")
      }

    private def step(): Unit = {
      val r = probe()
      lost = if (r.lost) lost + 1 else 0
      if (r.state != state) {
        state = r.state
        r.state match {
          case EdgeState.Ok => System.err.println(s"etunnel: edge reachable: $hostname routes to this tunnel")
          case EdgeState.Unreachable =>
            System.err.println(s"etunnel: edge unreachable: ${r.err} (the public URL may not work from this host; tunnel kept)")
            lastFailLog = System.currentTimeMillis()
          case EdgeState.Unknown => ()
        }
      } else if (state == EdgeState.Unreachable && System.currentTimeMillis() - lastFailLog >= EdgeProbeFailLogEveryMs) {
        System.err.println(s"etunnel: edge still unreachable: ${r.err}")
        lastFailLog = System.currentTimeMillis()
      }
      if (lost >= EdgeLostThreshold) {
        System.err.println(s"etunnel: edge does not know this tunnel ($lost consecutive probes): closing so a reconnect re-lands it")
        close("edge lost tunnel")
        stop()
      }
    }

    private case class Probe(state: EdgeState, lost: Boolean, err: String)

    private def unreachable(err: String) = Probe(EdgeState.Unreachable, lost = false, err)

    /** One GET classified per PROTOCOL.md 3a. lost is true only for a marked
      * 404; every other failure is unreachable. */
    private def probe(): Probe = {
      val target = (if (base.isEmpty) url else base) + EdgeHealthPath
      val resp =
        try {
          val req = HttpRequest.newBuilder(URI.create(target))
            .timeout(Duration.ofMillis(EdgeProbeTimeoutMs))
            .header("Accept", "application/json")
            .header("Cache-Control", "no-store")
            .header("User-Agent", "etunnel-edge-probe/" + VERSION)
            .GET()
            .build()
          // When `base` overrides the URL the Go SDK still sends
          // Host: <welcome.hostname> (the edge routes and vouches by Host).
          // java.net.http refuses a restricted Host header on the builder, so
          // the override is probed under its own host.
          Some(edgeHttp.send(req, HttpResponse.BodyHandlers.ofByteArray()))
        } catch {
          case e: Exception =>
            return unreachable("etunnel: edge probe: " + Option(e.getMessage).getOrElse(e.toString))
        }
      val code = resp.get.statusCode()
      if (!resp.get.headers().firstValue(EdgeHeader).isPresent)
        return unreachable(s"etunnel: edge probe: $hostname answered $code without $EdgeHeader (not an etunnel edge)")
      code match {
        case 200 => Probe(EdgeState.Ok, lost = false, null)
        case 404 => Probe(EdgeState.Unknown, lost = true, s"etunnel: edge probe: $hostname: edge reports no tunnel for this hostname")
        case _   => unreachable(s"etunnel: edge probe: $hostname: unexpected status $code")
      }
    }
  }

  /** ETUNNEL_EDGE_PROBE_INTERVAL_MS (CLI): absent/0 = 60s default, negative disables. */
  def envEdgeProbeIntervalMs: Long =
    sys.env.get("ETUNNEL_EDGE_PROBE_INTERVAL_MS").flatMap(s => scala.util.Try(s.trim.toLong).toOption).getOrElse(0L)

  /** The one stdout line every SDK prints once a tunnel is up. Bare URL only:
    * never the Tunnel case class, whose toString would also leak resumeToken
    * to anything that parses TUNNEL_URL. Used by both CLI paths in Main. */
  def tunnelUrlLine(t: Tunnel): String = s"TUNNEL_URL: ${t.url}"

  val MAXP = 32768
  private val HOP = Set("connection", "transfer-encoding", "keep-alive", "upgrade",
    "proxy-connection", "te", "trailer", "content-length", "host")

  // Handle of the last established socket, so the CLI can watch for a disconnect.
  @volatile var lastWs: WebSocket = _

  class Handler(http: HttpClient, port: Int, routes: Array[Route] = null) extends WebSocket.Listener {
    val welcome = new CountDownLatch(1)
    @volatile var info: Map[String, Any] = _
    @volatile var err: String = _
    @volatile var errCode: String = _
    val streams = new ConcurrentHashMap[Int, (Map[String, Any], ByteArrayOutputStream)]()
    val textBuf = new StringBuilder
    @volatile var ws: WebSocket = _

    override def onOpen(ws: WebSocket): Unit = ws.request(1)

    override def onText(ws: WebSocket, data: CharSequence, last: Boolean): CompletionStage[_] = {
      textBuf.append(data)
      if (last) {
        val msg = textBuf.toString
        textBuf.setLength(0)
        // Parse failures must be loud once (#149): a swallowed NoSuchMethodError
        // here used to stall the tunnel as "no welcome within 15s".
        try handleText(msg) catch {
          case e: Throwable =>
            System.err.println(s"etunnel: dropping control message (${e.getClass.getSimpleName}: ${e.getMessage}): ${msg.take(120)}")
        }
      }
      ws.request(1)
      null
    }

    override def onBinary(ws: WebSocket, data: ByteBuffer, last: Boolean): CompletionStage[_] = {
      val b = new Array[Byte](data.remaining())
      data.get(b)
      try handleBinary(b) catch { case _: Exception => () }
      ws.request(1)
      null
    }

    override def onPing(ws: WebSocket, message: ByteBuffer): CompletionStage[_] = {
      ws.sendPong(message)
      ws.request(1)
      null
    }

    def handleText(msg: String): Unit = {
      val m = MiniJson.read(msg)
      m.get("type").foreach {
        case "welcome" => info = m; welcome.countDown()
        case "error"   =>
          err = s"${m("code")}: ${m.getOrElse("message", "")}"
          errCode = m.getOrElse("code", "").toString
          welcome.countDown()
        case "req" =>
          val sid = m("streamId").toString.toLong.toInt
          streams.put(sid, (m, new ByteArrayOutputStream()))
        case "ping" => ws.sendText(s"""{"type":"pong","ts":${m.getOrElse("ts", 0L)}}""", true)
        case "bye"  => ws.sendClose(WebSocket.NORMAL_CLOSURE, "server closed")
        case _ =>
      }
    }

    def handleBinary(b: Array[Byte]): Unit = {
      if (b.length < 9) return
      val kind = b(0) & 0xFF
      val sid = ((b(1) & 0xFF) << 24) | ((b(2) & 0xFF) << 16) | ((b(3) & 0xFF) << 8) | (b(4) & 0xFF)
      val st = streams.get(sid)
      if (st == null) return
      kind match {
        case 0x01 => st._2.write(b, 9, b.length - 9)
        case 0x02 =>
          streams.remove(sid)
          serve(st._1, st._2.toByteArray, sid)
        case 0x03 => streams.remove(sid)
        case _ =>
      }
    }

    def serve(req: Map[String, Any], body: Array[Byte], sid: Int): Unit = {
      try {
        val method = req("method").toString
        var path = req.get("path").map(_.toString).getOrElse("/")
        var target = s"http://127.0.0.1:$port"
        if (routes != null) {
          routeFor(routes, path) match {
            case Some((addr, p)) => target = "http://" + addr; path = p
            case None            => notFound(sid); return
          }
        }
        val rb = HttpRequest.newBuilder()
          .uri(URI.create(s"$target$path"))
          .timeout(Duration.ofSeconds(120))
        req.get("headers").foreach { h =>
          h.asInstanceOf[Map[String, List[String]]].foreach { case (k, vs) =>
            if (k != null && !HOP.contains(k.toLowerCase)) vs.foreach(v => rb.header(k, v))
          }
        }
        val noBody = method == "GET" || method == "HEAD"
        rb.method(method,
          if (noBody) HttpRequest.BodyPublishers.noBody() else HttpRequest.BodyPublishers.ofByteArray(body))
        val resp =
          try http.send(rb.build(), HttpResponse.BodyHandlers.ofByteArray())
          catch { case e: Exception =>
            localError(sid, e.getMessage)
            return
          }
        val sb = new StringBuilder
        var first = true
        resp.headers().map.forEach { (k: String, vs: java.util.List[String]) =>
          val lk = k.toLowerCase
          if (!HOP(lk) && lk != "content-length") {
            vs.forEach { (v: String) =>
              if (!first) sb.append(',')
              first = false
              sb.append('"').append(MiniJson.esc(k)).append("\":[\"")
                .append(MiniJson.esc(v)).append("\"]")
            }
          }
        }
        val hdrJson = sb.toString
        ws.sendText("{\"type\":\"res\",\"streamId\":" + sid + ",\"status\":" + resp.statusCode()
          + ",\"headers\":{" + hdrJson + "}}", true).join()
        val payload = resp.body()
        var i = 0
        while (i < payload.length) {
          val n = math.min(MAXP, payload.length - i)
          val f = new Array[Byte](9 + n)
          f(0) = 0x01
          putSid(f, sid); putLen(f, n)
          System.arraycopy(payload, i, f, 9, n)
          ws.sendBinary(ByteBuffer.wrap(f), true).join()
          i += n
        }
        ctl(0x02, sid)
      } catch {
        case _: Exception => try ctl(0x03, sid) catch { case _: Exception => () }
      }
    }

    def localError(sid: Int, msg: String): Unit = {
      ws.sendText(s"""{"type":"res","streamId":$sid,"status":502,"headers":{"Content-Type":["text/html; charset=utf-8"]}}""", true).join()
      val body = localErrorPage(Option(msg).getOrElse("error")).getBytes
      val f = new Array[Byte](9 + body.length)
      f(0) = 0x01
      putSid(f, sid); putLen(f, body.length)
      System.arraycopy(body, 0, f, 9, body.length)
      ws.sendBinary(ByteBuffer.wrap(f), true).join()
      ctl(0x02, sid)
    }

    /** No route matched: answer 404 at the SDK edge (PROTOCOL.md §2). */
    def notFound(sid: Int): Unit = {
      ws.sendText(s"""{"type":"res","streamId":$sid,"status":404,"headers":{"Content-Type":["text/plain; charset=utf-8"]}}""", true).join()
      val body = "404 page not found (no route matches this path)\n".getBytes
      val f = new Array[Byte](9 + body.length)
      f(0) = 0x01
      putSid(f, sid); putLen(f, body.length)
      System.arraycopy(body, 0, f, 9, body.length)
      ws.sendBinary(ByteBuffer.wrap(f), true).join()
      ctl(0x02, sid)
    }

    // Themed 502 page shown when the local app is down (same HTML as the other SDKs).
    def localErrorPage(msg: String): String = {
      val esc = msg.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
      s"""<!doctype html><html><head><meta charset="utf-8">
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

    def ctl(kind: Byte, sid: Int): Unit = {
      val f = new Array[Byte](9)
      f(0) = kind
      putSid(f, sid)
      ws.sendBinary(ByteBuffer.wrap(f), true).join()
    }

    def putSid(f: Array[Byte], sid: Int): Unit = {
      f(1) = (sid >>> 24).toByte; f(2) = (sid >>> 16).toByte
      f(3) = (sid >>> 8).toByte; f(4) = sid.toByte
    }

    def putLen(f: Array[Byte], n: Int): Unit = {
      f(5) = (n >>> 24).toByte; f(6) = (n >>> 16).toByte
      f(7) = (n >>> 8).toByte; f(8) = n.toByte
    }
  }

  private val localHttp = HttpClient.newBuilder()
    .connectTimeout(Duration.ofSeconds(10))
    .proxy(java.net.ProxySelector.of(null))
    .build()
  private val wsHttp = HttpClient.newBuilder()
    .connectTimeout(Duration.ofSeconds(15))
    .build()

  /** Local route: path prefix -> local addr ("host:port"). */
  case class Route(prefix: String, addr: String, strip: Boolean = false)

  /** Validate + compile a route table: trims trailing slashes ("/" stays),
   *  rejects duplicates and malformed prefixes, sorts longest-first. */
  def normalizeRoutes(routes: Seq[Route]): Array[Route] = {
    val out = scala.collection.mutable.ArrayBuffer[Route]()
    val seen = scala.collection.mutable.HashSet[String]()
    for (i <- routes.indices) {
      val r = routes(i)
      require(r.prefix != null && r.prefix.nonEmpty, s"etunnel: route[$i]: prefix is required (use \"/\" for the fallback route)")
      require(r.addr != null && r.addr.nonEmpty, s"etunnel: route[$i]: addr is required")
      require(r.prefix.charAt(0) == '/', s"etunnel: route[$i]: prefix \"${r.prefix}\" must start with '/'")
      var p = r.prefix
      while (p.length > 1 && p.endsWith("/")) p = p.substring(0, p.length - 1)
      require(!seen.contains(p), s"etunnel: route[$i]: duplicate prefix \"$p\"")
      seen += p
      out += Route(p, r.addr, r.strip)
    }
    out.sortBy(-_.prefix.length).toArray
  }

  /** Resolve "path?query" (segment boundaries; strip keeps the query
   *  byte-for-byte). None when nothing matches. */
  def routeFor(routes: Array[Route], pathAndQuery: String): Option[(String, String)] = {
    val qi = pathAndQuery.indexOf('?')
    val path = if (qi >= 0) pathAndQuery.substring(0, qi) else pathAndQuery
    val query = if (qi >= 0) pathAndQuery.substring(qi) else ""
    routes.find(r => r.prefix == "/" || path == r.prefix || path.startsWith(r.prefix + "/")).map { r =>
      var p = path
      if (r.strip && r.prefix != "/") p = if (path == r.prefix) "/" else path.substring(r.prefix.length)
      (r.addr, p + query)
    }
  }

  def connect(server: String, localPort: Int, token: String = null, subdomain: String = null,
              resume: String = null, routes: Seq[Route] = null,
              edgeProbeInterval: Long = 0, edgeProbeUrl: String = null,
              policy: String = null): Tunnel = {
    if (policy != null && policy.nonEmpty) MiniJson.read(policy) // must be a JSON object
    val http = localHttp
    val norm = if (routes != null) normalizeRoutes(routes) else null
    if (norm != null && norm.isEmpty) throw new IllegalArgumentException("etunnel: routes must not be empty")
    val h = new Handler(http, localPort, norm)
    val ws = wsHttp
      .newWebSocketBuilder()
      .subprotocols("etunnel-v1")
      .connectTimeout(Duration.ofSeconds(15))
      .buildAsync(URI.create(server), h)
      .join()
    h.ws = ws
    lastWs = ws

    val hello = new StringBuilder("{\"type\":\"hello\",\"proto\":1")
    if (subdomain != null) hello.append(",\"subdomain\":\"").append(MiniJson.esc(subdomain)).append('"')
    if (token != null) hello.append(",\"token\":\"").append(MiniJson.esc(token)).append('"')
    // resume: server-signed token from a previous welcome; the server then
    // hands back the same subdomain instead of allocating a new one.
    if (resume != null && resume.nonEmpty)
      hello.append(",\"resume\":\"").append(MiniJson.esc(resume)).append('"')
    if (policy != null && policy.nonEmpty)
      hello.append(",\"policy\":").append(policy)
    hello.append(",\"client\":\"etunnel-scala/").append(VERSION).append("\",\"version\":\"").append(VERSION).append("\"}")
    ws.sendText(hello.toString, true).join()

    // Timed wait (issue #51): a bare await() hung forever if the server never
    // sent welcome after completing the handshake.
    if (!h.welcome.await(15, java.util.concurrent.TimeUnit.SECONDS)) {
      try ws.sendClose(WebSocket.NORMAL_CLOSURE, "welcome timeout") catch { case _: Exception => }
      throw new RuntimeException("etunnel: no welcome within 15 SECONDS")
    }
    if (h.err != null) {
      // client_outdated is terminal - the CLI supervisor must not retry it.
      if (h.errCode == "client_outdated") throw new ClientOutdatedException(s"etunnel: ${h.err}")
      throw new RuntimeException(s"etunnel: ${h.err}")
    }
    // Edge liveness probe (PROTOCOL.md 3a): negative interval = disabled. The
    // base override is trimmed of trailing slashes like the Go SDK.
    val url = h.info("url").toString
    val resumeTok = h.info.get("resumeToken").map(_.toString).getOrElse("")
    val hostname = h.info.get("hostname").map(_.toString).getOrElse("")
    val intervalMs = if (edgeProbeInterval == 0) DefaultEdgeProbeIntervalMs else edgeProbeInterval
    val base = Option(edgeProbeUrl).map(_.replaceAll("/+$", "")).getOrElse("")
    val t = new Tunnel(url, resumeTok, hostname)
    if (intervalMs >= 0) t.probe = new EdgeProbe(ws, url, hostname, intervalMs, base)
    t
  }

  // --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
  //   val creds = Etunnel.login("https://t.etun.uk")  // opens the browser
  // Persist creds.apiToken; pass it as the token option on future connects.
  final case class LoginResult(apiToken: String, subdomains: List[String], plan: String)

  def login(server: String, opener: Option[String => Unit] = None, timeoutSec: Long = 600): LoginResult = {
    val base = server.replaceAll("/+$", "")
    require(base.nonEmpty, "etunnel: login: server required")
    val srv = com.sun.net.httpserver.HttpServer.create(new java.net.InetSocketAddress("127.0.0.1", 0), 0)
    val q = new java.util.concurrent.ArrayBlockingQueue[String](1)
    val port = srv.getAddress.getPort
    srv.createContext("/", ex => {
      val code = Option(ex.getRequestURI.getQuery).filter(_ => ex.getRequestURI.getPath == "/callback").filter(_.startsWith("code="))
      val body = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>".getBytes("UTF-8")
      ex.getResponseHeaders.set("Content-Type", "text/html; charset=utf-8")
      ex.sendResponseHeaders(if (code.isDefined) 200 else 404, body.length)
      val os = ex.getResponseBody; os.write(body); os.close()
      code.foreach(c => q.offer(java.net.URLDecoder.decode(c.substring(5), "UTF-8")))
    })
    srv.start()
    try {
      val http = java.net.http.HttpClient.newBuilder().connectTimeout(java.time.Duration.ofSeconds(30)).build()
      val start = MiniJson.read(etLoginPostJson(http, base + "/auth/cli/start",
        s"""{"redirect_uri":"http://127.0.0.1:$port/callback"}"""))
      val authUrl = start.get("auth_url").map(_.toString).getOrElse(throw new IllegalStateException("etunnel: login: empty start payload"))
      val deviceCode = start.get("device_code").map(_.toString).getOrElse(throw new IllegalStateException("etunnel: login: empty start payload"))
      var opened = false
      opener match {
        case Some(f) => f(authUrl); opened = true
        case None if !java.awt.GraphicsEnvironment.isHeadless() =>
          try { java.awt.Desktop.getDesktop().browse(java.net.URI.create(authUrl)); opened = true }
          catch { case _: Exception => }
        case _ =>
      }
      if (!opened) System.err.println("etunnel: authorize in your browser: " + authUrl)
      val code = Option(q.poll(timeoutSec, java.util.concurrent.TimeUnit.SECONDS)).getOrElse(throw new IllegalStateException("etunnel: login timed out"))
      if (code.isEmpty) throw new IllegalStateException("etunnel: login timed out")
      val creds = MiniJson.read(etLoginPostJson(http, base + "/auth/cli/exchange",
        s"""{"device_code":"$deviceCode","code":"$code"}"""))
      val tok = creds.get("api_token").map(_.toString).getOrElse("")
      if (tok.isEmpty) throw new IllegalStateException("etunnel: login: no api_token in exchange response")
      val subs = creds.get("subdomains") match {
        case Some(l: List[_]) => l.map(_.toString)
        case Some(jl: java.util.List[_]) => scala.jdk.CollectionConverters.ListHasAsScala(jl).asScala.toList.map(_.toString)
        case _ => Nil
      }
      LoginResult(tok, subs, creds.get("plan").map(_.toString).getOrElse(""))
    } finally srv.stop(0)
  }

  private def etLoginPostJson(http: java.net.http.HttpClient, url: String, jsonBody: String): String = {
    val req = java.net.http.HttpRequest.newBuilder(java.net.URI.create(url))
      .header("Content-Type", "application/json")
      .POST(java.net.http.HttpRequest.BodyPublishers.ofString(jsonBody)).build()
    val resp = http.send(req, java.net.http.HttpResponse.BodyHandlers.ofString())
    if (resp.statusCode() != 200) throw new IllegalStateException(s"etunnel: login: HTTP ${resp.statusCode()} from $url: ${resp.body().take(200)}")
    resp.body()
  }
}

object Main {
  /** Exponential backoff step, capped at 30s. */
  private def nextDelay(delay: Long): Long = math.min(30000L, delay * 2)

  /** +/-20% jitter so many clients don't retry in lockstep. */
  private def jitter(delay: Long): Long = (delay * (0.8 + scala.util.Random.nextDouble() * 0.4)).toLong

  private def closed(ws: WebSocket): Boolean = ws == null || ws.isInputClosed || ws.isOutputClosed

  def main(args: Array[String]): Unit = {
    val server = sys.env.getOrElse("ETUNNEL_SERVER", "wss://t.etun.uk/tunnel")
    // #358: ETUNNEL_LOCAL accepts port or host:port (sdk/README.md contract).
    // The SDK dials 127.0.0.1, so loopback forms map to the port and any
    // other host gets a clean error instead of the old NumberFormatException
    // on "127.0.0.1:3000".toInt.
    val localRaw = (args.headOption orElse sys.env.get("ETUNNEL_LOCAL")).getOrElse("3000").trim
    val port: Int = localRaw match {
      case p if p.matches("\\d+") && p.toInt >= 1 && p.toInt <= 65535 => p.toInt
      case h if h.startsWith("127.0.0.1:") || h.startsWith("localhost:") =>
        val pp = h.substring(h.lastIndexOf(':') + 1)
        if (pp.matches("\\d+") && pp.toInt >= 1 && pp.toInt <= 65535) pp.toInt
        else throw new IllegalArgumentException(
          s"etunnel: ETUNNEL_LOCAL \"$h\" must be a port (1-65535) or 127.0.0.1:port")
      case other =>
        throw new IllegalArgumentException(
          s"etunnel: ETUNNEL_LOCAL \"$other\": only a port or 127.0.0.1:port / localhost:port is supported by this SDK")
    }
    val token = sys.env.get("ETUNNEL_TOKEN").orNull
    val subdomain = sys.env.get("ETUNNEL_SUBDOMAIN").orNull

    if (sys.env.get("ETUNNEL_RECONNECT").contains("0")) {
      // original single-shot behavior
      try {
        val tunnel = Etunnel.connect(server, port, token, subdomain, edgeProbeInterval = Etunnel.envEdgeProbeIntervalMs)
        // connect() returns the Tunnel case class - printing it whole emitted
        // "TUNNEL_URL: Tunnel(http://..., <resumeToken>)".
        println(Etunnel.tunnelUrlLine(tunnel))
      } catch {
        case e: Exception =>
          System.err.println(s"etunnel: ${e.getMessage}")
          sys.exit(1)
      }
      Thread.currentThread().join()
      return
    }

    val stopped = new java.util.concurrent.atomic.AtomicBoolean(false)
    Runtime.getRuntime.addShutdownHook(new Thread(() => stopped.set(true), "etunnel-shutdown"))

    var delay = 500L
    var resume = "" // server-signed token: reclaim the same subdomain on reconnect
    while (!stopped.get()) {
      var tunnel: Etunnel.Tunnel = null
      try tunnel = Etunnel.connect(server, port, token, subdomain, if (resume.isEmpty) null else resume,
        edgeProbeInterval = Etunnel.envEdgeProbeIntervalMs)
      catch {
        case e: Etunnel.ClientOutdatedException =>
          System.err.println(s"etunnel: ${e.getMessage}")
          sys.exit(1) // terminal: retrying an outdated client cannot succeed
        case e: Exception => System.err.println(s"etunnel: ${e.getMessage}")
      }

      if (tunnel == null) {
        if (stopped.get()) return
        try Thread.sleep(jitter(delay)) catch { case _: InterruptedException => return }
        delay = nextDelay(delay)
      } else {
        delay = 500L // reset after a successful connect
        if (tunnel.resumeToken.nonEmpty) resume = tunnel.resumeToken
        println(Etunnel.tunnelUrlLine(tunnel))

        val ws = Etunnel.lastWs
        while (!stopped.get() && !closed(ws)) {
          try Thread.sleep(200) catch { case _: InterruptedException => return }
        }
        if (stopped.get()) return

        System.err.println("etunnel: disconnected, reconnecting")
        try Thread.sleep(jitter(delay)) catch { case _: InterruptedException => return }
        delay = nextDelay(delay)
      }
    }
  }
}
