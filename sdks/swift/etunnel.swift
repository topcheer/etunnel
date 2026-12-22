// etunnel SDK for Swift (Foundation only, run as a script).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
//
// Run: swift etunnel.swift 3000
import Foundation

/// SDK version reported in hello.version (stamped by scripts/bump-release.py).
public let etunnelSDKVersion = "1.7.56"

// --- Edge liveness probe (PROTOCOL.md 3a; mirrors sdk/edge.go) ---
// ping/pong only proves the control socket is alive. The public hostname can
// stop routing while the socket stays up - the edge peer lost the session, a
// load balancer landed elsewhere, a middlebox rewrote Host on the way in. The
// SDK therefore probes its own URL periodically and makes the result observable
// (edgeState, onLog), closing the tunnel only when the edge itself says it no
// longer knows the hostname (a reconnect re-lands it).

/// EDGE_HEALTH_PATH is the probe path answered by the edge itself (never
/// forwarded to the local app).
public let EDGE_HEALTH_PATH = "/.well-known/etunnel-health"
/// EDGE_HEADER marks a genuine edge answer (200 or 404). Anything without it - a
/// captive portal, a transparent proxy's error page - is "unreachable", not
/// "tunnel unknown".
public let EDGE_HEADER = "X-Etunnel-Edge"
/// How often a tunnel verifies its public hostname (edgeProbeInterval 0 = this).
public let DEFAULT_EDGE_PROBE_INTERVAL: TimeInterval = 60
/// Bounds one probe request.
public let EDGE_PROBE_TIMEOUT: TimeInterval = 10
/// Caps the wait before the very first probe, so a short interval in tests is
/// not stretched by the production delay.
let edgeProbeFirstDelay: TimeInterval = 3
/// How many consecutive "tunnel unknown" answers from the edge close the tunnel.
let edgeLostThreshold = 2
/// Bounds how often a persistently unreachable edge is reported after the first
/// transition line.
let edgeProbeFailLogEvery: TimeInterval = 5 * 60

/// What the last edge probe established about the public hostname.
public enum EdgeState: String, Sendable {
    /// No probe has completed yet (fresh tunnel, or probes disabled).
    case unknown
    /// The edge answered for this tunnel's hostname.
    case ok
    /// The probe did not reach an etunnel edge from this host (offline, DNS,
    /// captive portal, proxy). Visitors may still be fine - the tunnel stays up.
    case unreachable
}
#if canImport(AppKit)
import AppKit
#endif

let MAXP = 32768

func frame(_ kind: UInt8, _ id: UInt32, _ payload: [UInt8]) -> [UInt8] {
    var b = [UInt8](repeating: 0, count: 9 + payload.count)
    b[0] = kind
    b[1] = UInt8((id >> 24) & 0xFF); b[2] = UInt8((id >> 16) & 0xFF)
    b[3] = UInt8((id >> 8) & 0xFF); b[4] = UInt8(id & 0xFF)
    let n = UInt32(payload.count)
    b[5] = UInt8((n >> 24) & 0xFF); b[6] = UInt8((n >> 16) & 0xFF)
    b[7] = UInt8((n >> 8) & 0xFF); b[8] = UInt8(n & 0xFF)
    for (i, x) in payload.enumerated() { b[9 + i] = x }
    return b
}

let hopHeaders: Set<String> = ["connection", "transfer-encoding", "keep-alive",
    "upgrade", "content-length", "host", "proxy-connection"]

actor StreamStore {
    var streams: [UInt32: (req: [String: Any], body: [[UInt8]])] = [:]
    func put(_ sid: UInt32, _ req: [String: Any]) { streams[sid] = (req, []) }
    func append(_ sid: UInt32, _ chunk: [UInt8]) -> Bool {
        guard streams[sid] != nil else { return false }
        streams[sid]!.body.append(chunk)
        return true
    }
    func take(_ sid: UInt32) -> (req: [String: Any], body: [[UInt8]])? {
        defer { streams[sid] = nil }
        return streams[sid]
    }
    func drop(_ sid: UInt32) { streams[sid] = nil }
}

/// Multi-target local route (PROTOCOL.md §2): path prefix -> local addr.
public struct EtunnelRoute {
    let prefix: String
    let addr: String
    var strip: Bool = false
}

private func routeError(_ msg: String) -> NSError {
    NSError(domain: "etunnel", code: 4, userInfo: [NSLocalizedDescriptionKey: msg])
}

/// Validate + compile a route table: trims trailing slashes ("/" stays),
/// rejects duplicates and malformed prefixes, sorts longest-first.
public func etunnelNormalizeRoutes(_ routes: [EtunnelRoute]) throws -> [EtunnelRoute] {
    var out: [EtunnelRoute] = []
    var seen = Set<String>()
    for (i, r) in routes.enumerated() {
        guard !r.prefix.isEmpty else { throw routeError("etunnel: route[\(i)]: prefix is required (use \"/\" for the fallback route)") }
        guard !r.addr.isEmpty else { throw routeError("etunnel: route[\(i)]: addr is required") }
        guard r.prefix.hasPrefix("/") else { throw routeError("etunnel: route[\(i)]: prefix \"\(r.prefix)\" must start with '/'") }
        var p = r.prefix
        while p.count > 1 && p.hasSuffix("/") { p.removeLast() }
        guard !seen.contains(p) else { throw routeError("etunnel: route[\(i)]: duplicate prefix \"\(p)\"") }
        seen.insert(p)
        out.append(EtunnelRoute(prefix: p, addr: r.addr, strip: r.strip))
    }
    return out.sorted { $0.prefix.count > $1.prefix.count }
}

/// Resolve "path?query" (segment boundaries; strip keeps the query
/// byte-for-byte). nil when nothing matches.
public func etunnelRouteFor(_ routes: [EtunnelRoute], _ pathAndQuery: String) -> (addr: String, path: String)? {
    let qi = pathAndQuery.firstIndex(of: "?")
    let path = qi.map { String(pathAndQuery[..<$0]) } ?? pathAndQuery
    let query = qi.map { String(pathAndQuery[$0...]) } ?? ""
    for r in routes {
        guard r.prefix == "/" || path == r.prefix || path.hasPrefix(r.prefix + "/") else { continue }
        var p = path
        if r.strip && r.prefix != "/" { p = path == r.prefix ? "/" : String(path.dropFirst(r.prefix.count)) }
        return (r.addr, p + query)
    }
    return nil
}

public final class Etunnel: @unchecked Sendable {
    let task: URLSessionWebSocketTask
    let localHost: String
    let localPort: Int
    let routes: [EtunnelRoute]? // nil = single-target (pre-routes behaviour)
    let session: URLSession
    let store = StreamStore()
  private let stateLock = NSLock()
  private var closedFlag = false
  /// Server-signed resume token from the welcome message. Feeding it back on
  /// reconnect keeps the same subdomain instead of a fresh random one.
  public private(set) var resumeToken: String = ""

  // --- edge liveness probe (PROTOCOL.md 3a) ---
  /// Probe base URL override ("" = the public URL the server handed out). When
  /// set, it is dialled but the request still carries Host: <hostname>.
  let edgeProbeUrl: String
  /// Probe cadence: 0 = 60s default, negative = disabled.
  let edgeProbeInterval: TimeInterval
  /// Public URL and hostname from the welcome frame (the probe target / the
  /// Host the edge routes by).
  public private(set) var publicURL: String = ""
  public private(set) var hostname: String = ""
  /// Log sink for probe transitions; nil = stderr (what the CLI shows).
  public var onLog: (@Sendable (String) -> Void)?
  private var edgeProbeTask: Task<Void, Never>?
  private var _edgeState: EdgeState = .unknown
  private var _closeReason: String = ""

  /// Result of the most recent edge probe.
  public var edgeState: EdgeState {
    stateLock.lock()
    defer { stateLock.unlock() }
    return _edgeState
  }

  /// Why the tunnel was closed: our own close(reason:) or the server's bye.
  public var closeReason: String {
    stateLock.lock()
    defer { stateLock.unlock() }
    return _closeReason
  }

  func setEdgeState(_ s: EdgeState) {
    stateLock.lock()
    _edgeState = s
    stateLock.unlock()
  }

  func setCloseReason(_ r: String) {
    stateLock.lock()
    if _closeReason.isEmpty { _closeReason = r }
    stateLock.unlock()
  }

  /// True once the receive loop is over (socket error, close or bye).
  /// The CLI supervisor polls it to decide when to reconnect.
  public var isClosed: Bool {
    stateLock.lock()
    defer { stateLock.unlock() }
    return closedFlag
  }

  func markClosed() {
    stateLock.lock()
    closedFlag = true
    stateLock.unlock()
  }

    public init?(server: String, local: String, routes rawRoutes: [EtunnelRoute]? = nil,
                edgeProbeUrl: String = "", edgeProbeInterval: TimeInterval = 0) {
        var probeBase = edgeProbeUrl.trimmingCharacters(in: .whitespacesAndNewlines)
        while probeBase.hasSuffix("/") { probeBase.removeLast() }
        self.edgeProbeUrl = probeBase
        self.edgeProbeInterval = edgeProbeInterval
        if let rs = rawRoutes {
            guard let norm = try? etunnelNormalizeRoutes(rs), !norm.isEmpty else { return nil }
            self.routes = norm
        } else {
            self.routes = nil
        }
        if let i = local.lastIndex(of: ":"), let p = Int(local[local.index(after: i)...]) {
            self.localHost = String(local[..<i])
            self.localPort = p
        } else {
            self.localHost = "127.0.0.1"
            self.localPort = Int(local) ?? 3000
        }
        // A malformed ETUNNEL_SERVER used to crash here on URL(string:)! ;
        // the caller now gets nil and reports it instead of a process abort (#53).
        guard let u = URL(string: server), u.scheme != nil, u.host != nil else { return nil }
        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 15
        self.session = URLSession(configuration: cfg)
        self.task = session.webSocketTask(with: u, protocols: ["etunnel-v1"])
    }

    public func connect(token: String? = nil, subdomain: String? = nil, resume: String? = nil,
                        policy: String? = nil) async throws -> String {
        task.resume()
        var hello: [String: Any] = ["type": "hello", "proto": 1, "client": "etunnel-swift/\(etunnelSDKVersion)", "version": etunnelSDKVersion]
        if let t = token { hello["token"] = t }
        if let s = subdomain { hello["subdomain"] = s }
        if let r = resume, !r.isEmpty { hello["resume"] = r }
        if let p = policy, !p.isEmpty {
            // JSONSerialization embeds the object; a quoted string would be
            // rejected by the server as a malformed policy.
            guard let pd = p.data(using: .utf8),
                  let obj = try? JSONSerialization.jsonObject(with: pd),
                  obj is [String: Any] else {
                throw NSError(domain: "etunnel", code: 5,
                    userInfo: [NSLocalizedDescriptionKey: "etunnel: policy must be a JSON object"])
            }
            hello["policy"] = obj
        }
        let data = try JSONSerialization.data(withJSONObject: hello)
        try await task.send(.string(String(data: data, encoding: .utf8)!))
        for _ in 0..<30 {
            let msg = try await task.receive()
            if case .string(let text) = msg,
               let d = text.data(using: .utf8),
               let obj = try? JSONSerialization.jsonObject(with: d) as? [String: Any],
               let type = obj["type"] as? String {
                if type == "welcome" {
                    // Both-sides proto gate (PROTOCOL.md section 3): refuse a
                    // newer protocol instead of misdecoding it as v1.
                    if let proto = obj["proto"] as? Int, proto > 1 {
                        throw NSError(domain: "etunnel", code: 4,
                            userInfo: [NSLocalizedDescriptionKey:
                                "proto_version: server speaks protocol v\(proto); update the SDK"])
                    }
                    if let rt = obj["resumeToken"] as? String { resumeToken = rt }
                    // server-controlled field: as! here was a protocol-deviation
                    // crash (#53)
                    guard let u = obj["url"] as? String else {
                        throw NSError(domain: "etunnel", code: 3,
                            userInfo: [NSLocalizedDescriptionKey: "welcome missing url"])
                    }
                    publicURL = u
                    hostname = (obj["hostname"] as? String) ?? URL(string: u)?.host ?? ""
                    startLoop()
                    startEdgeProbe()
                    return u
                }
                if type == "error" {
                    throw NSError(domain: "etunnel", code: 1,
                        userInfo: [NSLocalizedDescriptionKey: "\(obj["code"] ?? ""): \(obj["message"] ?? "")"])
                }
            }
        }
        throw NSError(domain: "etunnel", code: 2, userInfo: [NSLocalizedDescriptionKey: "welcome timeout"])
    }

    func startLoop() {
        Task.detached { await self.loop() }
    }

  func loop() async {
    defer { markClosed() }
    while true {
            guard let msg = try? await task.receive() else { return }
            switch msg {
            case .string(let text):
                guard let d = text.data(using: .utf8),
                      let obj = (try? JSONSerialization.jsonObject(with: d)) as? [String: Any],
                      let type = obj["type"] as? String else { continue }
                switch type {
                case "req":
                    // a non-numeric streamId in the frame used to crash the
                    // process (#53)
                    guard let sidVal = obj["streamId"] as? Int else { continue }
                    let sid = UInt32(sidVal)
                    await store.put(sid, obj)
                case "ping":
                    let ts = obj["ts"] ?? 0
                    if let d2 = try? JSONSerialization.data(withJSONObject: ["type": "pong", "ts": ts]),
                       let s = String(data: d2, encoding: .utf8) {
                        try? await task.send(.string(s))
                    }
                case "bye":
                    setCloseReason((obj["reason"] as? String) ?? "server closed")
                    return
                default: break
                }
            case .data(let data):
                let b = [UInt8](data)
                guard b.count >= 9 else { continue }
                let sid = UInt32(b[1]) << 24 | UInt32(b[2]) << 16 | UInt32(b[3]) << 8 | UInt32(b[4])
                let n = Int(UInt32(b[5]) << 24 | UInt32(b[6]) << 16 | UInt32(b[7]) << 8 | UInt32(b[8]))
                let payload = Array(b[9..<min(9 + n, b.count)])
                switch b[0] {
                case 0x01:
                    _ = await store.append(sid, payload)
                case 0x02:
                    if let st = await store.take(sid) {
                        let body = st.body.flatMap { $0 }
                        Task.detached { await self.serve(st.req, body: body, sid: sid) }
                    }
                case 0x03:
                    await store.drop(sid)
                default: break
                }
            @unknown default: break
            }
        }
    }

    /// No route matched: answer 404 at the SDK edge (PROTOCOL.md §2).
    func notFound(_ sid: UInt32) async {
        let res: [String: Any] = ["type": "res", "streamId": Int(sid), "status": 404,
            "headers": ["Content-Type": ["text/plain; charset=utf-8"]]]
        if let d = try? JSONSerialization.data(withJSONObject: res),
           let s = String(data: d, encoding: .utf8) {
            try? await task.send(.string(s))
        }
        try? await task.send(.data(Data(frame(0x01, sid, Array("404 page not found (no route matches this path)\n".utf8)))))
        try? await task.send(.data(Data(frame(0x02, sid, []))))
    }

    func serve(_ req: [String: Any], body: [UInt8], sid: UInt32) async {
        let method = req["method"] as? String ?? "GET"
        var path = req["path"] as? String ?? "/"
        var base = "http://\(localHost):\(localPort)"
        if let rs = routes {
            guard let hit = etunnelRouteFor(rs, path) else {
                await notFound(sid)
                return
            }
            base = "http://\(hit.addr)"
            path = hit.path
        }
        guard let url = URL(string: base + path) else { return }
        var urlReq = URLRequest(url: url)
        urlReq.httpMethod = method
        urlReq.httpBody = (method == "GET" || method == "HEAD") ? nil : Data(body)
        if let hdrs = req["headers"] as? [String: [String]] {
            for (k, vs) in hdrs {
                if hopHeaders.contains(k.lowercased()) { continue }
                for v in vs { urlReq.addValue(v, forHTTPHeaderField: k) }
            }
        }
        // Restore the original public host (X-Forwarded-Host from the server):
        // a custom Host header makes the local service see its public name, so
        // absolute URLs and Origin/Host same-origin checks work through the
        // tunnel (Go SDK parity, sdk/stream.go). X-Forwarded-Host is kept.
        if let xfh = (req["headers"] as? [String: [String]])?["X-Forwarded-Host"]?.first,
           !xfh.isEmpty {
            urlReq.setValue(xfh, forHTTPHeaderField: "Host")
        }
        do {
            let (data, resp) = try await session.data(for: urlReq)
            // non-HTTP answers (captive portal, proxy error page) used to
            // crash the cast (#53)
            guard let http = resp as? HTTPURLResponse else { return }
            var hdrs: [String: [String]] = [:]
            for (k, v) in http.allHeaderFields {
                if let ks = k as? String, let vs = v as? String {
                    if hopHeaders.contains(ks.lowercased()) { continue }
                    hdrs[ks, default: []].append(vs)
                }
            }
            // URLSession decodes gzip/deflate/br transparently but keeps the
            // Content-Encoding header. Forwarding it with the decoded body
            // makes visitors gunzip plain bytes. Drop the declaration when
            // Foundation was the one that decoded; unknown codings (zstd, ...)
            // are passed through untouched.
            if let ceKey = hdrs.keys.first(where: { $0.lowercased() == "content-encoding" }) {
                let codings = (hdrs[ceKey] ?? []).joined(separator: ",")
                    .split(separator: ",")
                    .map { $0.trimmingCharacters(in: .whitespaces).lowercased() }
                let decodedByFoundation = !codings.isEmpty && codings.allSatisfy {
                    $0 == "gzip" || $0 == "x-gzip" || $0 == "deflate" || $0 == "br"
                }
                if decodedByFoundation { hdrs.removeValue(forKey: ceKey) }
            }
            let res: [String: Any] = ["type": "res", "streamId": Int(sid), "status": http.statusCode, "headers": hdrs]
            if let d = try? JSONSerialization.data(withJSONObject: res),
               let s = String(data: d, encoding: .utf8) {
                try? await task.send(.string(s))
            }
            var i = 0
            let bytes = [UInt8](data)
            while i < bytes.count {
                let n = min(MAXP, bytes.count - i)
                try? await task.send(.data(Data(frame(0x01, sid, Array(bytes[i..<(i + n)])))))
                i += n
            }
            try? await task.send(.data(Data(frame(0x02, sid, []))))
        } catch {
            let res: [String: Any] = ["type": "res", "streamId": Int(sid), "status": 502,
                "headers": ["Content-Type": ["text/html; charset=utf-8"]]]
            if let d = try? JSONSerialization.data(withJSONObject: res),
               let s = String(data: d, encoding: .utf8) {
                try? await task.send(.string(s))
            }
            let msg = localErrorPage(error.localizedDescription)
            try? await task.send(.data(Data(frame(0x01, sid, Array(msg.utf8)))))
            try? await task.send(.data(Data(frame(0x02, sid, []))))
        }
    }

    // Themed 502 page shown when the local app is down (same HTML as the other SDKs).
    func localErrorPage(_ msg: String) -> String {
        let esc = msg.replacingOccurrences(of: "&", with: "&amp;")
            .replacingOccurrences(of: "<", with: "&lt;")
            .replacingOccurrences(of: ">", with: "&gt;")
        return """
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
        <div class="k">error</div><div class="v err">\(esc)</div>
        </div>
        <div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
        the tunnel stays connected and keeps retrying for you.</div>
        <footer>powered by <a href="https://etun.uk">etunnel</a></footer>
        </main></body></html>
        """
    }

    public func close(reason: String = "client closed") {
        edgeProbeTask?.cancel()
        setCloseReason(reason)
        if let d = try? JSONSerialization.data(withJSONObject: ["type": "bye", "reason": reason]),
           let s = String(data: d, encoding: .utf8) {
            Task { try? await task.send(.string(s)) }
        }
        task.cancel(with: .normalClosure, reason: nil)
        // a fresh URLSession per connection was never invalidated: a long
        // reconnect loop accumulated them (#53)
        session.invalidateAndCancel()
    }

    // MARK: - edge liveness probe (PROTOCOL.md 3a)

    /// Starts the probe loop; it ends with the tunnel (no leaked task).
    func startEdgeProbe() {
        guard edgeProbeInterval >= 0 else { return } // negative disables
        let interval = edgeProbeInterval > 0 ? edgeProbeInterval : DEFAULT_EDGE_PROBE_INTERVAL
        edgeProbeTask = Task.detached { await self.edgeProbeLoop(interval: interval) }
    }

    func edgeProbeLoop(interval: TimeInterval) async {
        var delay = min(interval, edgeProbeFirstDelay)
        var lost = 0
        var lastFailLog = Date.distantPast
        while !isClosed {
            try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            if Task.isCancelled || isClosed { return }
            delay = interval
            let (state, tunnelLost, err) = await probeEdge()
            lost = tunnelLost ? lost + 1 : 0
            if state != edgeState {
                setEdgeState(state)
                switch state {
                case .ok:
                    logf("edge reachable: \(hostname) routes to this tunnel")
                case .unreachable:
                    logf("edge unreachable: \(err) (the public URL may not work from this host; tunnel kept)")
                    lastFailLog = Date()
                case .unknown:
                    break
                }
            } else if state == .unreachable, Date().timeIntervalSince(lastFailLog) >= edgeProbeFailLogEvery {
                logf("edge still unreachable: \(err)")
                lastFailLog = Date()
            }
            if lost >= edgeLostThreshold {
                logf("edge does not know this tunnel (\(lost) consecutive probes): closing so a reconnect re-lands it")
                close(reason: "edge lost tunnel")
                return
            }
        }
    }

    /// One probe, classified: tunnelLost only for a marked 404 from the edge;
    /// every other failure is unreachable.
    func probeEdge() async -> (state: EdgeState, tunnelLost: Bool, error: String) {
        let target = (edgeProbeUrl.isEmpty ? publicURL : edgeProbeUrl) + EDGE_HEALTH_PATH
        guard let u = URL(string: target) else {
            return (.unreachable, false, "etunnel: edge probe: bad probe URL \(target)")
        }
        var req = URLRequest(url: u)
        req.httpMethod = "GET"
        req.timeoutInterval = EDGE_PROBE_TIMEOUT
        req.setValue("application/json", forHTTPHeaderField: "Accept")
        req.setValue("no-store", forHTTPHeaderField: "Cache-Control")
        req.setValue("etunnel-edge-probe/\(etunnelSDKVersion)", forHTTPHeaderField: "User-Agent")
        if !edgeProbeUrl.isEmpty {
            // Dial the override, but ask for the tunnel's own hostname: the edge
            // routes (and vouches) by Host, not by IP.
            req.setValue(hostname, forHTTPHeaderField: "Host")
        }
        // The host's default network path (URLSession.shared: system proxy
        // settings honoured), not the local-service session: the probe must see
        // what a local browser would see. A hard 10s cap bounds the request.
        let result: Result<(Data, URLResponse), Error> = await withTaskGroup(
            of: Result<(Data, URLResponse), Error>.self) { group in
            group.addTask {
                do { return .success(try await URLSession.shared.data(for: req)) }
                catch { return .failure(error) }
            }
            group.addTask {
                try? await Task.sleep(nanoseconds: UInt64(EDGE_PROBE_TIMEOUT * 1_000_000_000))
                return .failure(URLError(.timedOut))
            }
            let first = await group.next() ?? .failure(URLError(.timedOut))
            group.cancelAll()
            return first
        }
        switch result {
        case .failure(let e):
            return (.unreachable, false, "etunnel: edge probe: \(e.localizedDescription)")
        case .success(let (_, resp)):
            guard let http = resp as? HTTPURLResponse else {
                return (.unreachable, false, "etunnel: edge probe: \(hostname) answered without HTTP (not an etunnel edge)")
            }
            if (http.value(forHTTPHeaderField: EDGE_HEADER) ?? "").isEmpty {
                return (.unreachable, false,
                    "etunnel: edge probe: \(hostname) answered \(http.statusCode) without \(EDGE_HEADER) (not an etunnel edge)")
            }
            switch http.statusCode {
            case 200:
                return (.ok, false, "")
            case 404:
                return (.unknown, true, "etunnel: edge probe: \(hostname): edge reports no tunnel for this hostname")
            default:
                return (.unreachable, false, "etunnel: edge probe: \(hostname): unexpected status \(http.statusCode)")
            }
        }
    }

    /// Probe transitions go to onLog when set, else to stderr like the CLI.
    func logf(_ message: String) {
        let line = "etunnel: \(message)"
        if let sink = onLog {
            sink(line)
            return
        }
        FileHandle.standardError.write((line + "\n").data(using: .utf8)!)
    }
}

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
//   let creds = try etunnelLogin("https://t.etun.uk")   // opens the browser
//   // -> LoginCredentials(apiToken, subdomains, plan). Persist it and pass
//   //    apiToken as the token option on future Etunnel.connect calls.
public struct LoginCredentials {
    public let apiToken: String
    public let subdomains: [String]
    public let plan: String
}

public func etunnelLogin(_ server: String, openBrowser: ((String) -> Void)? = nil,
                         timeout: TimeInterval = 600,
                         queue: DispatchQueue = .global()) throws -> LoginCredentials {
    let baseClean = String(server.reversed().drop(while: { $0 == "/" }).reversed())
    precondition(!baseClean.isEmpty, "etunnel: login: server required")

    // 1) claim an ephemeral loopback port with a POSIX socket
    let fd = socket(AF_INET, SOCK_STREAM, 0)
    guard fd >= 0 else { throw NSError(domain: "etunnel", code: 1, userInfo: [NSLocalizedDescriptionKey: "etunnel: login: socket() failed"]) }
    defer { close(fd) }
    var addr = sockaddr_in()
    addr.sin_family = sa_family_t(AF_INET)
    addr.sin_addr.s_addr = inet_addr("127.0.0.1")
    addr.sin_port = 0
    var on: Int32 = 1
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, socklen_t(MemoryLayout<Int32>.size))
    guard bind(fd, sockaddr_cast(&addr), socklen_t(MemoryLayout<sockaddr_in>.size)) == 0,
          listen(fd, 1) == 0 else {
        throw NSError(domain: "etunnel", code: 2, userInfo: [NSLocalizedDescriptionKey: "etunnel: login: bind/listen failed"])
    }
    var bound = sockaddr_in()
    var len = socklen_t(MemoryLayout<sockaddr_in>.size)
    getsockname(fd, sockaddr_cast(&bound), &len)
    let port = Int(bound.sin_port.bigEndian)

    // 2) start the device flow
    let sem = DispatchSemaphore(value: 0)
    var startPayload: [String: Any] = [:]
    var startErr: Error?
    postJson("\(baseClean)/auth/cli/start", ["redirect_uri": "http://127.0.0.1:\(port)/callback"]) { r in
        switch r {
        case .success(let d): startPayload = d
        case .failure(let e): startErr = e
        }
        sem.signal()
    }
    sem.wait()
    if let e = startErr { throw e }
    guard let authUrl = startPayload["auth_url"] as? String,
          let deviceCode = startPayload["device_code"] as? String else {
        throw NSError(domain: "etunnel", code: 3, userInfo: [NSLocalizedDescriptionKey: "etunnel: login: empty start payload"])
    }

    // 3) open the browser (URL printed when headless)
    var opened = false
    if let opener = openBrowser {
        opener(authUrl); opened = true
    } else if let u = URL(string: authUrl) {
        #if canImport(AppKit)
        opened = NSWorkspace.shared.open(u) // macOS; on Linux the task below is the fallback
        #endif
    }
    if !opened {
        #if os(Linux)
        _ = try? Process.run(URL(fileURLWithPath: "/usr/bin/xdg-open"), arguments: [authUrl])
        #endif
        FileHandle.standardError.write("etunnel: authorize in your browser: \(authUrl)\n".data(using: .utf8)!)
    }

    // 4) block on the single callback (poll the socket with a deadline)
    let deadline = Date().addingTimeInterval(timeout)
    var code = ""
    while code.isEmpty {
        if Date() > deadline {
            throw NSError(domain: "etunnel", code: 4, userInfo: [NSLocalizedDescriptionKey: "etunnel: login timed out"])
        }
        var fds = pollfd(fd: fd, events: Int16(POLLIN), revents: 0)
        _ = poll(&fds, 1, 1000)
        var client = sockaddr_in(); var clen = socklen_t(MemoryLayout<sockaddr_in>.size)
        let cfd = accept(fd, sockaddr_cast(&client), &clen)
        guard cfd >= 0 else { continue }
        defer { close(cfd) }
        var buf = [UInt8](repeating: 0, count: 4096)
        let n = recv(cfd, &buf, buf.count, 0)
        let req = String(bytes: buf[0..<max(0, n)], encoding: .utf8) ?? ""
        if let q = req.split(separator: " ").dropFirst().first,
           let kv = q.split(separator: "?").dropFirst().first {
            for pair in kv.split(separator: "&") where pair.hasPrefix("code=") {
                code = String(pair.dropFirst("code=".count)).removingPercentEncoding ?? String(pair.dropFirst("code=".count))
            }
        }
        let body = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>"
        let resp = "HTTP/1.0 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)"
        _ = resp.withCString { send(cfd, $0, strlen($0), 0) }
    }

    // 5) exchange
    var exPayload: [String: Any] = [:]
    var exErr: Error?
    let sem2 = DispatchSemaphore(value: 0)
    postJson("\(baseClean)/auth/cli/exchange", ["device_code": deviceCode, "code": code]) { r in
        switch r {
        case .success(let d): exPayload = d
        case .failure(let e): exErr = e
        }
        sem2.signal()
    }
    sem2.wait()
    if let e = exErr { throw e }
    guard let token = exPayload["api_token"] as? String, !token.isEmpty else {
        throw NSError(domain: "etunnel", code: 5, userInfo: [NSLocalizedDescriptionKey: "etunnel: login: no api_token in exchange response"])
    }
    let subs = (exPayload["subdomains"] as? [Any])?.map { String(describing: $0) } ?? []
    return LoginCredentials(apiToken: token, subdomains: subs, plan: exPayload["plan"] as? String ?? "")
}

private func sockaddr_cast(_ p: UnsafeMutablePointer<sockaddr_in>) -> UnsafeMutablePointer<sockaddr> {
    UnsafeMutableRawPointer(p).assumingMemoryBound(to: sockaddr.self)
}

private func postJson(_ url: String, _ body: [String: String], done: @escaping (Result<[String: Any], Error>) -> Void) {
    var req = URLRequest(url: URL(string: url)!)
    req.httpMethod = "POST"
    req.setValue("application/json", forHTTPHeaderField: "Content-Type")
    let flat = body.map { "\"\($0.key)\":\"\($0.value)\"" }.joined(separator: ",")
    req.httpBody = "{\(flat)}".data(using: .utf8)
    URLSession.shared.dataTask(with: req) { data, resp, err in
        if let err = err { return done(.failure(err)) }
        let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard let data = data, status == 200,
              let obj = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] else {
            let snippet = String(data: data ?? Data(), encoding: .utf8)?.prefix(200) ?? ""
            return done(.failure(NSError(domain: "etunnel", code: 6, userInfo: [NSLocalizedDescriptionKey: "etunnel: login: HTTP \(status): \(snippet)"])))
        }
        done(.success(obj))
    }.resume()
}
