//! etunnel SDK for Rust (library + `etunnel` CLI).
//!
//! Embed: `let t = etunnel::connect("wss://t.etun.uk/tunnel", 3000, None, None)?;`
//! then block on `t.done()` (or `t.close()`). Multi-target: `connect_routes`.
//! The binary (`src/main.rs`) is a thin wrapper over [`main_cli`], so
//! `cargo add etunnel` and `cargo install etunnel` share one code path (#417 E23).
// etunnel SDK for Rust (tungstenite + ureq).
// Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
use std::collections::HashMap;
use std::collections::hash_map::RandomState;
use std::hash::{BuildHasher, Hasher};
use std::io::Read;
use std::net::TcpStream;
use std::fmt;
use std::sync::atomic::{AtomicBool, AtomicU8, Ordering};
use std::sync::mpsc;
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use tungstenite::client::IntoClientRequest;
use tungstenite::handshake::client::Response;
use tungstenite::protocol::{Message, WebSocketConfig};
use tungstenite::stream::MaybeTlsStream;

const MAXP: usize = 32768;
/// Read tick for the socket: how long a blocking read may hold the lock
/// before the loop drains outbound messages (#53).
const READ_TICK_MS: u64 = 200;

// #243 M2: Go-parity resource limits (sdk/stream.go: maxClientStreams=256,
// SetReadLimit(128KiB)). A hostile or buggy server must not be able to OOM
// the client: refuse streams over the cap with an RST, RST a stream whose
// buffered request body passes MAX_STREAM_BODY, drop the socket on a single
// ws message above the read limit.
const MAX_STREAMS: usize = 256;
const MAX_STREAM_BODY: usize = 16 * 1024 * 1024;
const MAX_WS_MSG: usize = 128 * 1024;
// #243 M3: client-side keepalive (Go pingLoop parity) - ping every 30s and
// drop the tunnel when neither pongs nor traffic arrive for 150s; without it
// a NAT blackhole keeps the client believing the tunnel is alive.
const PING_INTERVAL_SECS: u64 = 30;
const PING_DEADLINE_SECS: u64 = 150;

/// SDK version reported in hello.version / the edge probe User-Agent.
pub const VERSION: &str = env!("CARGO_PKG_VERSION");

// Edge liveness probe (PROTOCOL.md "3a", Go sdk/edge.go parity): ping/pong
// only proves the control socket is alive - the public hostname can stop
// routing while the socket stays up. The tunnel therefore GETs its own URL
// every so often and makes the answer observable ([`EdgeState`]), closing
// only when the edge itself says it no longer knows the hostname.
/// `EDGE_HEALTH_PATH` is answered by the edge itself (never forwarded to the
/// tunnel).
pub const EDGE_HEALTH_PATH: &str = "/.well-known/etunnel-health";
/// `EDGE_HEADER` marks a genuine edge answer (200 or 404); anything without
/// it - captive portal, transparent proxy error page - is "unreachable".
pub const EDGE_HEADER: &str = "X-Etunnel-Edge";
/// Default probe interval ([`Options::edge_probe_interval`] = 0).
pub const DEFAULT_EDGE_PROBE_INTERVAL_SECS: f64 = 60.0;
/// Bound on one probe request.
pub const EDGE_PROBE_TIMEOUT: Duration = Duration::from_secs(10);
/// The first probe runs this long after `welcome` (or the interval, if shorter).
const EDGE_PROBE_FIRST_DELAY: Duration = Duration::from_secs(3);
/// How many consecutive "edge does not know this tunnel" answers close the
/// tunnel - two tolerates one in-flight cluster hand-off.
const EDGE_LOST_THRESHOLD: u32 = 2;
/// A persistently unreachable edge is re-reported at most this often.
const EDGE_PROBE_FAIL_LOG_EVERY: Duration = Duration::from_secs(5 * 60);
/// Close reason sent in the `bye` when the edge forgot the tunnel.
pub const EDGE_LOST_CLOSE_REASON: &str = "edge lost tunnel";

/// What the most recent edge probe established about the public hostname.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum EdgeState {
    /// No probe has completed yet (fresh tunnel, or probes disabled).
    Unknown,
    /// The edge answered for this tunnel's hostname.
    Ok,
    /// The probe did not reach an etunnel edge from this host (offline, DNS,
    /// captive portal, proxy). Visitors may still be fine - the tunnel stays up.
    Unreachable,
}

impl EdgeState {
    pub fn as_str(self) -> &'static str {
        match self {
            EdgeState::Unknown => "unknown",
            EdgeState::Ok => "ok",
            EdgeState::Unreachable => "unreachable",
        }
    }

    fn from_u8(v: u8) -> EdgeState {
        match v {
            1 => EdgeState::Ok,
            2 => EdgeState::Unreachable,
            _ => EdgeState::Unknown,
        }
    }

    fn to_u8(self) -> u8 {
        match self {
            EdgeState::Unknown => 0,
            EdgeState::Ok => 1,
            EdgeState::Unreachable => 2,
        }
    }
}

impl fmt::Display for EdgeState {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// Options for [`connect_with`]. Leave a field at its default to fall through
/// to the `ETUNNEL_*` environment variables / built-in defaults.
#[derive(Default, Clone, Debug)]
pub struct Options {
    pub token: Option<String>,
    pub subdomain: Option<String>,
    /// Per-tunnel edge protection as a JSON object string (basicAuth /
    /// allowIPs / webhooks), enforced by the server. A malformed value makes
    /// the server reject the handshake with bad_message.
    pub policy: Option<String>,
    /// Override the edge probe base URL (default: the tunnel's public URL).
    /// Only needed for self-hosted edges reachable under another name; the
    /// override is dialed, but `Host: <welcome.hostname>` is sent.
    pub edge_probe_url: Option<String>,
    /// Edge probe interval in seconds: 0 = 60s default, negative = disabled.
    pub edge_probe_interval: Option<f64>,
}

/// Edge probe settings after resolving options > `ETUNNEL_EDGE_PROBE_*` env >
/// defaults (`None` = probe disabled).
#[derive(Clone, Debug)]
struct EdgeProbeConfig {
    base: Option<String>,
    interval: Duration,
}

impl EdgeProbeConfig {
    /// Resolve the settings from the options and the environment.
    fn resolve(url_opt: Option<&str>, interval_opt: Option<f64>) -> Option<EdgeProbeConfig> {
        let env_nonempty = |k: &str| std::env::var(k).ok().filter(|v| !v.trim().is_empty());
        let base = url_opt
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(|s| s.trim_end_matches('/').to_string())
            .or_else(|| env_nonempty("ETUNNEL_EDGE_PROBE_URL").map(|v| v.trim_end_matches('/').to_string()));
        let interval = match interval_opt {
            Some(v) => v,
            None => match env_nonempty("ETUNNEL_EDGE_PROBE_INTERVAL") {
                Some(s) => match s.trim().parse::<f64>() {
                    Ok(v) => v,
                    Err(_) => {
                        eprintln!("etunnel: ETUNNEL_EDGE_PROBE_INTERVAL {:?} is not a number; using the 60s default", s);
                        0.0
                    }
                },
                None => 0.0,
            },
        };
        if interval < 0.0 {
            return None;
        }
        let interval = if interval == 0.0 { DEFAULT_EDGE_PROBE_INTERVAL_SECS } else { interval };
        Some(EdgeProbeConfig { base, interval: Duration::from_secs_f64(interval) })
    }

    /// Probe target: the override base or the public URL, plus the health path.
    fn target(&self, url: &str) -> String {
        match &self.base {
            Some(b) => format!("{}{}", b, EDGE_HEALTH_PATH),
            None => format!("{}{}", url.trim_end_matches('/'), EDGE_HEALTH_PATH),
        }
    }
}

/// #263: broadcasts tunnel termination (server bye, ping-timeout, reader
/// transport error) to every registered receiver - Go `Done()` parity so
/// embedding apps can observe tunnel death without polling.
#[derive(Default)]
pub struct DoneBroadcaster {
    txs: std::sync::Mutex<Vec<mpsc::Sender<()>>>,
}

impl DoneBroadcaster {
    pub fn new() -> Self {
        Self { txs: std::sync::Mutex::new(Vec::new()) }
    }
    /// Register a sender; it receives `()` when the tunnel ends.
    pub fn register(&self, tx: mpsc::Sender<()>) {
        self.txs.lock().unwrap_or_else(|p| p.into_inner()).push(tx);
    }
    /// Signal every registered receiver and drain the registry.
    pub fn signal(&self) {
        for tx in self.txs.lock().unwrap_or_else(|p| p.into_inner()).drain(..) {
            let _ = tx.send(());
        }
    }
}

pub struct Tunnel {
    pub url: String,
    /// Public hostname the server handed out (`welcome.hostname`).
    pub hostname: String,
    /// Server-signed resume token: pass it back on reconnect to reclaim the
    /// same subdomain instead of getting a fresh random one.
    pub resume_token: String,
    /// Set once the reader loop sees the connection end (error, close or bye).
    /// The CLI supervisor polls it to decide when to reconnect.
    pub closed: Arc<AtomicBool>,
    /// Outbound relay handle for close() (#243 M8): sending a bye here is
    /// flushed by the reader loop, which owns the socket lock.
    out: Option<mpsc::Sender<Message>>,
    /// Termination broadcaster (#263): fired by the reader thread (bye,
    /// transport error), the keepalive thread (ping timeout) and the edge
    /// probe (edge lost tunnel).
    done: Arc<DoneBroadcaster>,
    /// Latest edge probe result (EdgeState as u8).
    edge_state: Arc<AtomicU8>,
    /// Why the tunnel was closed locally ("client close", "edge lost tunnel").
    close_reason: Arc<Mutex<Option<String>>>,
}

impl Tunnel {
    /// Close tells the server we are going away (bye) so the subdomain is
    /// freed promptly, then marks the tunnel closed; the reader flushes the
    /// queue and exits when the server hangs up. Previously a no-op that
    /// leaked the connection until process exit (#243 M8).
    pub fn close(&self) {
        self.close_with("client close");
    }

    /// close_with tells the server we are going away with `reason` as the
    /// `bye` reason (Go `Close(reason)` parity); an empty reason means
    /// "client close". The edge probe uses [`EDGE_LOST_CLOSE_REASON`].
    pub fn close_with(&self, reason: &str) {
        let reason = if reason.is_empty() { "client close" } else { reason };
        *self.close_reason.lock().unwrap_or_else(|p| p.into_inner()) = Some(reason.to_string());
        if let Some(tx) = &self.out {
            tx.send(Message::Text(
                format!("{{\"type\":\"bye\",\"reason\":\"{}\"}}", json_escape(reason)).into(),
            ))
            .ok();
        }
        self.closed.store(true, Ordering::SeqCst);
    }

    /// close_reason returns why the tunnel was closed locally (Go
    /// `CloseReason()` parity): `"client close"` or `"edge lost tunnel"`;
    /// `None` while running or when the server/transport ended the tunnel.
    pub fn close_reason(&self) -> Option<String> {
        self.close_reason.lock().unwrap_or_else(|p| p.into_inner()).clone()
    }

    /// edge_state returns the result of the most recent edge probe.
    pub fn edge_state(&self) -> EdgeState {
        EdgeState::from_u8(self.edge_state.load(Ordering::SeqCst))
    }

    /// done() returns a receiver that fires when the tunnel ends - server
    /// bye, keepalive ping-timeout, or reader transport error (Go Done()
    /// parity, #263). Register before the tunnel ends; several receivers
    /// are fine, and a receiver taken after the end fires immediately.
    pub fn done(&self) -> mpsc::Receiver<()> {
        let (tx, rx) = mpsc::channel();
        if self.closed.load(Ordering::SeqCst) {
            let _ = tx.send(());
            return rx;
        }
        self.done.register(tx.clone());
        // Narrow race: the tunnel ended between the check and registration.
        if self.closed.load(Ordering::SeqCst) {
            let _ = tx.send(());
        }
        rx
    }
}

fn frame(kind: u8, sid: u32, payload: &[u8]) -> Message {
    let mut b = Vec::with_capacity(9 + payload.len());
    b.push(kind);
    b.extend_from_slice(&sid.to_be_bytes());
    b.extend_from_slice(&(payload.len() as u32).to_be_bytes());
    b.extend_from_slice(payload);
    Message::Binary(b.into())
}

// Minimal JSON helpers (control messages are simple, hand-rolled is enough).
fn json_escape(s: &str) -> String {
    s.replace('\\', "\\\\").replace('"', "\\\"").replace('\n', "\\n")
}



fn extract_str(json: &str, key: &str) -> Option<String> {
    let pat = format!("\"{}\":", key);
    let i = json.find(&pat)? + pat.len();
    let rest = &json[i..];
    let rest = rest.trim_start();
    if !rest.starts_with('"') {
        return None;
    }
    let mut out = String::new();
    let mut chars = rest[1..].chars();
    while let Some(c) = chars.next() {
        match c {
            '"' => break,
            '\\' => match chars.next() {
                Some('n') => out.push('\n'),
                Some('t') => out.push('\t'),
                Some(o) => out.push(o),
                None => break,
            },
            o => out.push(o),
        }
    }
    Some(out)
}

fn extract_num(json: &str, key: &str) -> Option<f64> {
    let pat = format!("\"{}\":", key);
    let i = json.find(&pat)? + pat.len();
    let rest = json[i..].trim_start();
    let end = rest
        .find(|c: char| !(c.is_ascii_digit() || c == '.' || c == '-'))
        .unwrap_or(rest.len());
    rest[..end].parse().ok()
}

// --- minimal JSON scanning for control messages ----------------------------
//
// The control messages are small and their shape is ours, so the SDK carries a
// tiny scanner instead of a JSON dependency. It must be correct enough to keep
// header names and values apart: the previous hand-rolled state machine never
// reset its current key, so every header after the first was appended to the
// first header's value list (cookies, Authorization and X-Forwarded-Host all
// vanished before the local request was built).

fn skip_ws(chars: &[char], i: &mut usize) {
    while *i < chars.len() && matches!(chars[*i], ' ' | '\t' | '\n' | '\r') {
        *i += 1;
    }
}

// parse_json_string reads one JSON string starting at chars[*i] (which must be
// '"'), decodes the usual escapes and advances past the closing quote.
fn parse_json_string(chars: &[char], i: &mut usize) -> Option<String> {
    if chars.get(*i) != Some(&'"') {
        return None;
    }
    *i += 1;
    let mut out = String::new();
    while *i < chars.len() {
        match chars[*i] {
            '"' => {
                *i += 1;
                return Some(out);
            }
            '\\' => {
                *i += 1;
                let esc = *chars.get(*i)?;
                *i += 1;
                match esc {
                    '"' => out.push('"'),
                    '\\' => out.push('\\'),
                    '/' => out.push('/'),
                    'b' => out.push('\u{8}'),
                    'f' => out.push('\u{c}'),
                    'n' => out.push('\n'),
                    'r' => out.push('\r'),
                    't' => out.push('\t'),
                    'u' => {
                        let mut cp = 0u32;
                        for _ in 0..4 {
                            let h = *chars.get(*i)?;
                            *i += 1;
                            cp = cp * 16 + h.to_digit(16)?;
                        }
                        // A surrogate pair encodes one code point.
                        if (0xD800..=0xDBFF).contains(&cp) {
                            if chars.get(*i) != Some(&'\\') || chars.get(*i + 1) != Some(&'u') {
                                return None;
                            }
                            *i += 2;
                            let mut lo = 0u32;
                            for _ in 0..4 {
                                let h = *chars.get(*i)?;
                                *i += 1;
                                lo = lo * 16 + h.to_digit(16)?;
                            }
                            if !(0xDC00..=0xDFFF).contains(&lo) {
                                return None;
                            }
                            cp = 0x10000 + ((cp - 0xD800) << 10) + (lo - 0xDC00);
                        }
                        out.push(char::from_u32(cp)?);
                    }
                    _ => return None,
                }
            }
            c => {
                out.push(c);
                *i += 1;
            }
        }
    }
    None
}

// skip_json_value consumes one JSON value of any shape (string, object, array,
// number, true/false/null) and advances past it.
fn skip_json_value(chars: &[char], i: &mut usize) -> bool {
    skip_ws(chars, i);
    let Some(c) = chars.get(*i).copied() else {
        return false;
    };
    if c == '"' {
        return parse_json_string(chars, i).is_some();
    }
    if c != '{' && c != '[' {
        while *i < chars.len()
            && !matches!(chars[*i], ',' | '}' | ']' | ' ' | '\t' | '\n' | '\r')
        {
            *i += 1;
        }
        return true;
    }
    let mut stack: Vec<char> = vec![c];
    *i += 1;
    while *i < chars.len() {
        match chars[*i] {
            '"' => {
                if parse_json_string(chars, i).is_none() {
                    return false;
                }
            }
            '{' => {
                stack.push('{');
                *i += 1;
            }
            '[' => {
                stack.push('[');
                *i += 1;
            }
            '}' => {
                if stack.pop() != Some('{') {
                    return false;
                }
                *i += 1;
                if stack.is_empty() {
                    return true;
                }
            }
            ']' => {
                if stack.pop() != Some('[') {
                    return false;
                }
                *i += 1;
                if stack.is_empty() {
                    return true;
                }
            }
            _ => *i += 1,
        }
    }
    false
}

// parse_headers_object reads {"Key":["v1","v2"],...} starting at chars[*i].
fn parse_headers_object(chars: &[char], i: &mut usize) -> HashMap<String, Vec<String>> {
    let mut out = HashMap::new();
    if chars.get(*i) != Some(&'{') {
        return out;
    }
    *i += 1;
    loop {
        skip_ws(chars, i);
        match chars.get(*i) {
            Some('}') => {
                *i += 1;
                return out;
            }
            Some('"') => {
                let Some(key) = parse_json_string(chars, i) else {
                    return out;
                };
                skip_ws(chars, i);
                if chars.get(*i) != Some(&':') {
                    return out;
                }
                *i += 1;
                skip_ws(chars, i);
                let mut vals: Vec<String> = Vec::new();
                match chars.get(*i) {
                    Some('[') => {
                        *i += 1;
                        loop {
                            skip_ws(chars, i);
                            match chars.get(*i) {
                                Some(']') => {
                                    *i += 1;
                                    break;
                                }
                                Some('"') => {
                                    let Some(v) = parse_json_string(chars, i) else {
                                        return out;
                                    };
                                    vals.push(v);
                                    skip_ws(chars, i);
                                    match chars.get(*i) {
                                        Some(',') => {
                                            *i += 1;
                                        }
                                        Some(']') => {
                                            *i += 1;
                                            break;
                                        }
                                        _ => return out,
                                    }
                                }
                                _ => return out,
                            }
                        }
                    }
                    Some('"') => {
                        let Some(v) = parse_json_string(chars, i) else {
                            return out;
                        };
                        vals.push(v);
                    }
                    _ => {
                        if !skip_json_value(chars, i) {
                            return out;
                        }
                    }
                }
                out.insert(key, vals);
                skip_ws(chars, i);
                match chars.get(*i) {
                    Some(',') => {
                        *i += 1;
                    }
                    Some('}') => {
                        *i += 1;
                        return out;
                    }
                    _ => return out,
                }
            }
            _ => return out,
        }
    }
}

// extract_headers finds the top-level "headers" member of a req message and
// parses its object. Looking at the top level (instead of `find("\"headers\":")`)
// keeps a header *value* that happens to contain that text from being parsed
// as the map.
fn extract_headers(json: &str) -> HashMap<String, Vec<String>> {
    let chars: Vec<char> = json.chars().collect();
    let mut i = 0usize;
    skip_ws(&chars, &mut i);
    if chars.get(i) != Some(&'{') {
        return HashMap::new();
    }
    i += 1;
    loop {
        skip_ws(&chars, &mut i);
        match chars.get(i) {
            Some('}') | None => return HashMap::new(),
            Some('"') => {
                let Some(key) = parse_json_string(&chars, &mut i) else {
                    return HashMap::new();
                };
                skip_ws(&chars, &mut i);
                if chars.get(i) != Some(&':') {
                    return HashMap::new();
                }
                i += 1;
                skip_ws(&chars, &mut i);
                if key == "headers" {
                    return parse_headers_object(&chars, &mut i);
                }
                if !skip_json_value(&chars, &mut i) {
                    return HashMap::new();
                }
                skip_ws(&chars, &mut i);
                if chars.get(i) == Some(&',') {
                    i += 1;
                    continue;
                }
                return HashMap::new();
            }
            _ => return HashMap::new(),
        }
    }
}

struct StreamBuf {
    method: String,
    path: String,
    headers: HashMap<String, Vec<String>>,
    body: Vec<u8>,
    size: usize, // #243 M2: buffered request-body byte count
}

pub fn connect(server: &str, local_port: u16, token: Option<&str>, subdomain: Option<&str>) -> Result<Tunnel, String> {
    connect_full(server, &format!("127.0.0.1:{}", local_port), token, subdomain)
}

pub fn connect_full(server: &str, local_addr: &str, token: Option<&str>, subdomain: Option<&str>) -> Result<Tunnel, String> {
    connect_local(server, Local::One(local_addr.to_string()), token, subdomain, None)
}

/// Route-aware connect: several local services under one public hostname
/// dispatched by URL path prefix (see route.rs).
pub fn connect_routes(server: &str, routes: Vec<Route>, token: Option<&str>, subdomain: Option<&str>, resume: Option<&str>) -> Result<Tunnel, String> {
    let mut routes = routes;
    route::normalize(&mut routes)?;
    connect_local(server, Local::Routes(routes), token, subdomain, resume)
}

/// Like [`connect_full`], plus an optional resume token from a previous
/// session so the server hands back the same subdomain after a drop.
pub fn connect_full_resume(server: &str, local_addr: &str, token: Option<&str>, subdomain: Option<&str>, resume: Option<&str>) -> Result<Tunnel, String> {
    connect_local(server, Local::One(local_addr.to_string()), token, subdomain, resume)
}

/// Options-object connect: token / subdomain plus the edge probe settings
/// ([`Options::edge_probe_url`], [`Options::edge_probe_interval`]); fields
/// left unset fall through to the `ETUNNEL_EDGE_PROBE_*` env handling and the
/// defaults. Same tunnel semantics as [`connect_full`].
pub fn connect_with(server: &str, local_addr: &str, opts: &Options) -> Result<Tunnel, String> {
    connect_inner(
        server,
        Local::One(local_addr.to_string()),
        opts.token.as_deref(),
        opts.subdomain.as_deref(),
        None,
        opts.policy.as_deref(),
        EdgeProbeConfig::resolve(opts.edge_probe_url.as_deref(), opts.edge_probe_interval),
    )
}

fn connect_local(server: &str, local: Local, token: Option<&str>, subdomain: Option<&str>, resume: Option<&str>) -> Result<Tunnel, String> {
    connect_inner(server, local, token, subdomain, resume, None, EdgeProbeConfig::resolve(None, None))
}

fn connect_inner(server: &str, local: Local, token: Option<&str>, subdomain: Option<&str>, resume: Option<&str>, policy: Option<&str>, edge_probe: Option<EdgeProbeConfig>) -> Result<Tunnel, String> {
    let mut request = server
        .into_client_request()
        .map_err(|e| format!("etunnel: bad url: {}", e))?;
    request.headers_mut().insert(
        "Sec-WebSocket-Protocol",
        "etunnel-v1".parse().unwrap(),
    );
    // #243 M2: enforce the 128KiB read limit at the transport - a single ws
    // message above it is a protocol violation and the read errors out,
    // tearing the tunnel down (Go SetReadLimit parity).
    let cfg = WebSocketConfig::default()
        .max_message_size(Some(MAX_WS_MSG))
        .max_frame_size(Some(MAX_WS_MSG));
    let (ws, _resp) = tungstenite::client::connect_with_config(request, Some(cfg), 3)
        .map_err(|e| format!("etunnel: connect: {}", e))?;

    // Bound every blocking read so the reader periodically releases the
    // socket lock and drains the outbound queue: holding the lock across an
    // unbounded read() blocked every sender (serve threads, pong) until the
    // next inbound frame arrived (#53 MED). MaybeTlsStream has no blanket
    // timeout setter, so drill into the concrete stream it wraps.
    //
    // #242: the tick is applied AFTER the welcome exchange. The handshake
    // loop below does not treat WouldBlock/TimedOut as retryable, so a 200ms
    // tick during the handshake turned any welcome that arrived later than
    // 200ms (cross-geo latency, busy server) into "read welcome: TimedOut" -
    // the Rust CLI was effectively unusable off localhost. During the
    // handshake we want no tick at all; the steady-state reader spawned
    // further down DOES handle the tick (it drops the lock and flushes), so
    // it keeps the #53 guarantee.
    fn apply_tick(ws: &tungstenite::WebSocket<MaybeTlsStream<TcpStream>>, tick: Option<Duration>) {
        let res = match ws.get_ref() {
            MaybeTlsStream::Plain(s) => s.set_read_timeout(tick),
            MaybeTlsStream::Rustls(s) => s.get_ref().set_read_timeout(tick),
            // other TLS backends: best-effort, the queue still drains between
            // frames whenever the peer is active
            #[allow(unreachable_patterns)]
            _ => Ok(()),
        };
        if let Err(e) = res {
            eprintln!("etunnel: read timeout not applied: {}", e);
        }
    }
    apply_tick(&ws, None); // handshake phase: no tick (#242)

    let ws = Arc::new(Mutex::new(ws));
    // Outbound relay: senders hand messages to the reader loop, which flushes
    // them between reads - nobody but the reader ever locks the socket for
    // writing, so frames also cannot interleave (#53).
    let (out_tx, out_rx) = mpsc::channel::<Message>();

    let mut hello = String::from("{\"type\":\"hello\",\"proto\":1");
    if let Some(s) = subdomain {
        hello.push_str(&format!(",\"subdomain\":\"{}\"", json_escape(s)));
    }
    if let Some(t) = token {
        hello.push_str(&format!(",\"token\":\"{}\"", json_escape(t)));
    }
    if let Some(r) = resume {
        if !r.is_empty() {
            hello.push_str(&format!(",\"resume\":\"{}\"", json_escape(r)));
        }
    }
    // policy: raw JSON object, from Options or ETUNNEL_POLICY. The server
    // validates it (bad_message on a malformed value), so it is appended
    // verbatim rather than quoted as a string.
    let policy = policy
        .map(str::trim)
        .filter(|p| !p.is_empty())
        .map(str::to_string)
        .or_else(|| std::env::var("ETUNNEL_POLICY").ok().map(|v| v.trim().to_string()).filter(|v| !v.is_empty()));
    if let Some(p) = policy {
        hello.push_str(",\"policy\":");
        hello.push_str(&p);
    }
    hello.push_str(&format!(
        ",\"version\":\"{}\",\"client\":\"etunnel-rust/{}\"}}",
        env!("CARGO_PKG_VERSION"),
        env!("CARGO_PKG_VERSION")
    ));
    ws.lock().unwrap().send(Message::Text(hello.into())).ok();

    let mut url = String::new();
    let mut hostname = String::new();
    let mut resume_token = String::new();
    loop {
        let msg = ws.lock().unwrap().read().map_err(|e| format!("read welcome: {}", e))?;
        if let Message::Text(t) = msg {
            let t = t.as_str();
            if let Some(u) = extract_str(t, "url") {
                if t.contains("\"type\":\"welcome\"") {
                    // #322-6: reject newer protocol versions loudly
                    // (PROTOCOL.md §3) - decoding v2 traffic as v1 produces
                    // silent garbage. A missing proto counts as v1 (parity
                    // with the Go SDK's gate).
                    if let Some(p) = extract_num(t, "proto") {
                        if p > 1.0 {
                            return Err(format!(
                                "etunnel: server speaks protocol v{}; update the SDK",
                                p
                            ));
                        }
                    }
                    url = u;
                    // welcome.hostname is what the edge routes (and vouches)
                    // by; fall back to the URL's authority when absent.
                    hostname = extract_str(t, "hostname").unwrap_or_default();
                    resume_token = extract_str(t, "resumeToken").unwrap_or_default();
                    break;
                }
            }
            if t.contains("\"type\":\"error\"") {
                let code = extract_str(t, "code").unwrap_or_default();
                let msg = extract_str(t, "message").unwrap_or_default();
                return Err(if msg.is_empty() {
                    format!("etunnel: {}", code)
                } else {
                    format!("etunnel: {}: {}", code, msg)
                });
            }
        }
    }

    let closed = Arc::new(AtomicBool::new(false));
    let done = Arc::new(DoneBroadcaster::new());
    let edge_state = Arc::new(AtomicU8::new(EdgeState::Unknown.to_u8()));
    let close_reason = Arc::new(Mutex::new(None));
    // #354/#357: one agent per tunnel, shared (Arc) across every serve
    // thread - connection reuse like Go's Transport (MaxIdleConns=100).
    let agent = build_production_agent();
    let ws2 = Arc::clone(&ws);
    let local = local; // Local (single or routed); serve() resolves per request
    let closed2 = Arc::clone(&closed);
    let done2 = Arc::clone(&done);
    // #243 M3: liveness bookkeeping shared by the reader (updates) and the
    // keepalive thread (checks).
    let last_pong = Arc::new(Mutex::new(std::time::Instant::now()));
    let last_activity = Arc::new(Mutex::new(std::time::Instant::now()));
    // Welcome received: arm the read tick for the steady-state reader (#242).
    // It handles WouldBlock/TimedOut by design (drops the lock, flushes), so
    // the #53 anti-head-of-line guarantee is preserved from here on.
    apply_tick(&ws2.lock().unwrap(), Some(Duration::from_millis(READ_TICK_MS)));
    // The reader thread gets its own clone; the original stays with the
    // Tunnel so close() can enqueue the bye (#243 M8).
    let reader_tx = out_tx.clone();
    let pong_ref = Arc::clone(&last_pong);
    let act_ref = Arc::clone(&last_activity);
    thread::spawn(move || {
        let mut streams: HashMap<u32, StreamBuf> = HashMap::new();
        let mut out_rx = out_rx;
        loop {
            let msg = {
                let mut w = ws2.lock().unwrap_or_else(|p| p.into_inner());
                match w.read() {
                    Ok(m) => Some(m),
                    Err(tungstenite::Error::Io(ref e))
                        if e.kind() == std::io::ErrorKind::WouldBlock
                            || e.kind() == std::io::ErrorKind::TimedOut => {
                        // read tick elapsed: drop the lock and flush senders
                        None
                    }
                    Err(_) => break,
                }
            };
            drain_outbox(&ws2, &mut out_rx);
            let Some(msg) = msg else { continue };
            *act_ref.lock().unwrap_or_else(|p| p.into_inner()) = std::time::Instant::now(); // #243 M3
            match msg {
                Message::Text(t) => {
                    let t = t.as_str().to_string();
                    if t.contains("\"type\":\"req\"") {
                        let sid = extract_num(&t, "streamId").unwrap_or(0.0) as u32;
                        // #243 M2: refuse a replayed live id or a stream beyond
                        // the cap (Go registerClientStream parity) with an RST.
                        if streams.contains_key(&sid) || streams.len() >= MAX_STREAMS {
                            reader_tx.send(frame(0x03, sid, b"")).ok();
                        } else {
                            streams.insert(sid, StreamBuf {
                                method: extract_str(&t, "method").unwrap_or_else(|| "GET".into()),
                                path: extract_str(&t, "path").unwrap_or_else(|| "/".into()),
                                headers: extract_headers(&t),
                                body: Vec::new(),
                                size: 0,
                            });
                        }
                    } else if t.contains("\"type\":\"ping\"") {
                        let ts = extract_num(&t, "ts").unwrap_or(0.0) as i64;
                        reader_tx.send(Message::Text(format!("{{\"type\":\"pong\",\"ts\":{}}}", ts).into())).ok();
                    } else if t.contains("\"type\":\"pong\"") {
                        *pong_ref.lock().unwrap_or_else(|p| p.into_inner()) = std::time::Instant::now(); // #243 M3
                    } else if t.contains("\"type\":\"bye\"") {
                        break;
                    }
                }
                Message::Binary(b) => {
                    if b.len() < 9 { drain_outbox(&ws2, &mut out_rx); continue; }
                    let kind = b[0];
                    let sid = u32::from_be_bytes([b[1], b[2], b[3], b[4]]);
                    let n = u32::from_be_bytes([b[5], b[6], b[7], b[8]]) as usize;
                    let payload = &b[9..(9 + n).min(b.len())];
                    let Some(st) = streams.get_mut(&sid) else { continue };
                    match kind {
                        0x01 => {
                            // #243 M2: bound the buffered request body; over
                            // the limit the stream is dropped and refused with
                            // an RST instead of buffering the server into our
                            // RAM.
                            st.size += payload.len();
                            if st.size > MAX_STREAM_BODY {
                                streams.remove(&sid);
                                reader_tx.send(frame(0x03, sid, b"")).ok();
                            } else {
                                st.body.extend_from_slice(payload);
                            }
                        }
                        0x02 => {
                            let st = streams.remove(&sid).unwrap();
                            let tx3 = reader_tx.clone();
                            let local3 = local.clone();
                            let agent3 = agent.clone(); // #357: shared pool
                            // #387: the guard is constructed BEFORE the
                            // spawn and moved into the thread - a serve panic
                            // or spawn unwind releases the slot in Drop.
                            let Some(slot) = ServeSlot::acquire() else {
                                // #369: at the in-flight serve cap - refuse
                                // loudly (503 + RST) instead of stacking
                                // another blocked OS thread.
                                tx3.send(Message::Text(format!(
                                    "{{\"type\":\"res\",\"streamId\":{sid},\"status\":503,\"headers\":{{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}}}"
                                ).into())).ok();
                                tx3.send(frame(0x03, sid, b"")).ok();
                                continue;
                            };
                            thread::spawn(move || {
                                serve(tx3, agent3, local3, sid, st);
                                drop(slot);
                            });
                        }
                        0x03 => { streams.remove(&sid); }
                        _ => {}
                    }
                }
                Message::Close(_) => break,
                _ => {}
            }
        }
        closed2.store(true, Ordering::SeqCst);
        done2.signal(); // #263: tunnel death is observable
    });

    let done3 = Arc::clone(&done);
    // #243 M3: client keepalive (Go pingLoop parity): ping every 30s through
    // the outbound relay; when neither a pong nor any traffic has been seen
    // for 150s the tunnel is dead (NAT blackhole) - send a Close so the
    // reader tears the socket down and the supervisor reconnects.
    {
        let ping_tx = out_tx.clone();
        let ping_closed = Arc::clone(&closed);
        let pong_ref = Arc::clone(&last_pong);
        let act_ref = Arc::clone(&last_activity);
        thread::spawn(move || loop {
            thread::sleep(Duration::from_secs(PING_INTERVAL_SECS));
            if ping_closed.load(Ordering::SeqCst) {
                return;
            }
            let ts = std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .map(|d| d.as_secs())
                .unwrap_or(0);
            if ping_tx
                .send(Message::Text(format!("{{\"type\":\"ping\",\"ts\":{}}}", ts).into()))
                .is_err()
            {
                return; // reader gone: nothing left to keep alive
            }
            let now = std::time::Instant::now();
            let pong_idle = now
                .duration_since(*pong_ref.lock().unwrap_or_else(|p| p.into_inner()))
                > Duration::from_secs(PING_DEADLINE_SECS);
            let act_idle = now
                .duration_since(*act_ref.lock().unwrap_or_else(|p| p.into_inner()))
                > Duration::from_secs(PING_DEADLINE_SECS);
            if pong_idle && act_idle {
                eprintln!("etunnel: ping timeout");
                ping_tx.send(Message::Close(None)).ok();
                ping_closed.store(true, Ordering::SeqCst);
                done3.signal(); // #263: tunnel death is observable
                return;
            }
        });
    }

    // Edge liveness probe (PROTOCOL.md 3a): runs on its own thread until the
    // tunnel closes; it never touches the socket itself - a lost tunnel is
    // announced through the outbound relay (bye, then Close) exactly like the
    // ping-timeout path above.
    if let Some(cfg) = edge_probe {
        spawn_edge_probe(EdgeProbe {
            config: cfg,
            target_url: url.clone(),
            hostname: hostname.clone(),
            closed: Arc::clone(&closed),
            done: Arc::clone(&done),
            out: out_tx.clone(),
            state: Arc::clone(&edge_state),
            close_reason: Arc::clone(&close_reason),
        });
    }

    let public_host = hostname_host(&hostname, &url);
    Ok(Tunnel {
        url,
        hostname: public_host,
        resume_token,
        closed,
        done,
        out: Some(out_tx),
        edge_state,
        close_reason,
    })
}

/// Everything the edge probe thread needs; it owns its own ureq agent (a
/// separate connection pool from the local-service agent).
struct EdgeProbe {
    config: EdgeProbeConfig,
    target_url: String,
    hostname: String,
    closed: Arc<AtomicBool>,
    done: Arc<DoneBroadcaster>,
    out: mpsc::Sender<Message>,
    state: Arc<AtomicU8>,
    close_reason: Arc<Mutex<Option<String>>>,
}

/// `welcome.hostname` as the probe should report it; when the server omitted
/// the field, derive it from the public URL's authority.
fn hostname_host(hostname: &str, url: &str) -> String {
    if !hostname.is_empty() {
        return hostname.to_string();
    }
    let rest = url.split_once("://").map(|(_, r)| r).unwrap_or(url);
    rest.split(|c| c == '/' || c == '?' || c == '#').next().unwrap_or(rest).to_string()
}

/// One probe agent per tunnel: default proxy handling (`Proxy::try_from_env`,
/// i.e. the environment's `HTTP(S)_PROXY`/`NO_PROXY`), 10s total budget,
/// 4xx/5xx as values - the probe classifies statuses itself.
fn build_edge_agent() -> ureq::Agent {
    ureq::Agent::config_builder()
        .http_status_as_error(false)
        .timeout_global(Some(EDGE_PROBE_TIMEOUT))
        .max_redirects(10)
        .build()
        .into()
}

/// Performs one probe and classifies the answer. `tunnel_lost` is true only
/// for a marked 404 from the edge; every other failure is unreachable.
fn probe_edge(agent: &ureq::Agent, target: &str, host_override: Option<&str>, hostname: &str) -> (EdgeState, bool, String) {
    let mut rb = ureq::http::Request::builder()
        .method("GET")
        .uri(target)
        .header("Accept", "application/json")
        .header("Cache-Control", "no-store")
        .header("User-Agent", format!("etunnel-edge-probe/{}", VERSION));
    if let Some(h) = host_override {
        // Dial the override, but ask for the tunnel's own hostname: the edge
        // routes (and vouches) by Host, not by IP.
        rb = rb.header("Host", h);
    }
    let req = match rb.body(()) {
        Ok(r) => r,
        Err(e) => return (EdgeState::Unreachable, false, format!("etunnel: edge probe: {}", e)),
    };
    let mut resp = match agent.run(req) {
        Ok(r) => r,
        Err(e) => return (EdgeState::Unreachable, false, format!("etunnel: edge probe: {}", e)),
    };
    // Drain a little so the connection can be reused; the body is irrelevant.
    let (parts, mut rbody) = resp.into_parts();
    let mut sink = Vec::new();
    let mut rd = rbody.into_reader();
    let _ = Read::take(&mut rd, 4 << 10).read_to_end(&mut sink);
    let status = parts.status.as_u16();
    let marked = parts.headers.get(EDGE_HEADER).is_some_and(|v| !v.as_bytes().is_empty());
    if !marked {
        return (
            EdgeState::Unreachable,
            false,
            format!(
                "etunnel: edge probe: {} answered {} without {} (not an etunnel edge)",
                hostname, status, EDGE_HEADER
            ),
        );
    }
    match status {
        200 => (EdgeState::Ok, false, String::new()),
        404 => (
            EdgeState::Unknown,
            true,
            format!("etunnel: edge probe: {}: edge reports no tunnel for this hostname", hostname),
        ),
        _ => (
            EdgeState::Unreachable,
            false,
            format!("etunnel: edge probe: {}: unexpected status {}", hostname, status),
        ),
    }
}

/// Edge probe loop: first probe after min(interval, 3s), then every interval,
/// until the tunnel closes. Mirrors Go's edgeProbeLoop: a marked 200 is `ok`,
/// a marked 404 counts towards the lost threshold, anything else is
/// `unreachable` (logged on transition, then at most every 5 minutes) and the
/// tunnel is kept. State transitions never touch the state on a marked 404.
fn spawn_edge_probe(p: EdgeProbe) {
    thread::spawn(move || {
        let agent = build_edge_agent();
        let target = p.config.target(&p.target_url);
        let host_override = p.config.base.as_deref().map(|_| p.hostname.as_str()).filter(|h| !h.is_empty());
        let interval = p.config.interval;
        let mut delay = interval.min(EDGE_PROBE_FIRST_DELAY);
        let mut lost: u32 = 0;
        let mut last_fail_log: Option<Instant> = None;
        loop {
            // Sliced sleep so a closing tunnel ends this thread promptly.
            let deadline = Instant::now() + delay;
            while Instant::now() < deadline {
                if p.closed.load(Ordering::SeqCst) {
                    return;
                }
                let rest = deadline.saturating_duration_since(Instant::now());
                thread::sleep(rest.min(Duration::from_millis(200)));
            }
            if p.closed.load(Ordering::SeqCst) {
                return;
            }
            delay = interval;

            let (state, tunnel_lost, err) = probe_edge(&agent, &target, host_override, &p.hostname);
            if tunnel_lost {
                lost += 1;
            } else {
                lost = 0;
            }
            let prev = EdgeState::from_u8(p.state.load(Ordering::SeqCst));
            if !tunnel_lost {
                if state != prev {
                    p.state.store(state.to_u8(), Ordering::SeqCst);
                    match state {
                        EdgeState::Ok => eprintln!("etunnel: edge reachable: {} routes to this tunnel", p.hostname),
                        EdgeState::Unreachable => {
                            eprintln!(
                                "etunnel: edge unreachable: {} (the public URL may not work from this host; tunnel kept)",
                                err
                            );
                            last_fail_log = Some(Instant::now());
                        }
                        EdgeState::Unknown => {}
                    }
                } else if state == EdgeState::Unreachable
                    && last_fail_log.map_or(true, |t| t.elapsed() >= EDGE_PROBE_FAIL_LOG_EVERY)
                {
                    eprintln!("etunnel: edge still unreachable: {}", err);
                    last_fail_log = Some(Instant::now());
                }
            }
            if lost >= EDGE_LOST_THRESHOLD {
                eprintln!(
                    "etunnel: edge does not know this tunnel ({} consecutive probes): closing so a reconnect re-lands it",
                    lost
                );
                p.out
                    .send(Message::Text(
                        format!("{{\"type\":\"bye\",\"reason\":\"{}\"}}", EDGE_LOST_CLOSE_REASON).into(),
                    ))
                    .ok();
                // Same teardown as the ping timeout: the reader flushes the
                // bye, then the Close frame ends the socket.
                p.out.send(Message::Close(None)).ok();
                *p.close_reason.lock().unwrap_or_else(|e| e.into_inner()) =
                    Some(EDGE_LOST_CLOSE_REASON.to_string());
                p.closed.store(true, Ordering::SeqCst);
                p.done.signal(); // #263: tunnel death is observable
                return;
            }
        }
    });
}

/// Reader-side flush of the outbound relay: sends every queued message on the
/// socket the reader owns (#53).
fn drain_outbox(ws: &Mutex<tungstenite::WebSocket<MaybeTlsStream<TcpStream>>>,
                rx: &mut mpsc::Receiver<Message>) {
    while let Ok(m) = rx.try_recv() {
        let mut w = ws.lock().unwrap_or_else(|p| p.into_inner());
        if w.send(m).is_err() {
            return;
        }
    }
}

/// Themed 502 page shown when the local app is down (same HTML as the other SDKs).
const ERR_PAGE_A: &str = r##"<!doctype html><html><head><meta charset="utf-8">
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
<div class="k">error</div><div class="v err">"##;

const ERR_PAGE_B: &str = r##"</div>
</div>
<div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href="https://etun.uk">etunnel</a></footer>
</main></body></html>"##;

fn escape_html(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            _ => out.push(c),
        }
    }
    out
}

fn local_error_page(msg: &str) -> String {
    format!("{}{}{}", ERR_PAGE_A, escape_html(msg), ERR_PAGE_B)
}

pub mod route;

use route::{parse_conf, parse_route_spec, Route};

/// Local dial target: one address (legacy) or a route table (multi-target).
#[derive(Clone)]
enum Local {
    One(String),
    Routes(Vec<Route>),
}

impl Local {
    fn resolve(&self, path: &str) -> Option<(String, String)> {
        match self {
            Local::One(a) => Some((a.clone(), path.to_string())),
            Local::Routes(rs) => route::route_for(rs, path),
        }
    }
}

/// #354/#357: one HTTP client configuration for the tunnel's lifetime -
/// 10s connect timeout (Go sdk/etunnel.go:215 parity; was: unbounded
/// hang on unreachable locals), redirects pinned at 10 (ureq 2 default
/// was 5, ureq 3 default is 10 - declared so there is no silent drift),
/// 4xx/5xx as values. ureq 3 Agents are internally Arc'd: cloning shares
/// the connection pool across serve threads.
///
/// #369 (MED): every serve() runs on its own OS thread, so ALL its waits
/// must be bounded - timeout_recv_response/timeout_recv_body stop a hung
/// or trickle-feeding local service from parking the thread forever.
/// max_idle_connections is set explicitly (100, matching the Go Transport
/// the comment referenced) instead of relying on defaults.
fn build_http_agent(connect_timeout: std::time::Duration,
                    recv_response: std::time::Duration,
                    recv_body: Option<std::time::Duration>,
                    per_io: std::time::Duration) -> ureq::Agent {
    ureq::Agent::config_builder()
        .http_status_as_error(false)
        .timeout_connect(Some(connect_timeout))
        .timeout_recv_response(Some(recv_response))
        // #382 (HIGH): NO total recv_body budget - ureq 3.5.2 semantics
        // (config.rs:909-924) make it a TOTAL duration, which falsely killed
        // slow-but-active bodies (>60s total with continuous data). The idle
        // bound is timeout_per_read/per_write below; ETUNNEL_BODY_TIMEOUT can
        // opt back into a total cap (None = unbounded, Go parity).
        .timeout_recv_body(recv_body)
        // #369: per-op wake-ups - budgets are checked at IO boundaries, so a
        // stalled socket read must time out periodically for recv_* to fire.
        .timeout_per_read(Some(per_io))
        .timeout_per_write(Some(per_io))
        .max_redirects(10)
        .max_idle_connections(100)
        .build()
        .into()
}

/// Production configuration: 10s connect / 30s response headers / unbounded
/// body (idle-bounded via per-read 15s). (#369: Go uses
/// ResponseHeaderTimeout=0 with cheap goroutines; Rust pays one OS thread
/// per in-flight serve, so the reads must be idle-bounded.)
/// ETUNNEL_BODY_TIMEOUT=<secs> opts into a total body cap (#382 escape hatch).
fn build_production_agent() -> ureq::Agent {
    let recv_body = std::env::var("ETUNNEL_BODY_TIMEOUT").ok()
        .and_then(|v| v.trim().parse::<u64>().ok())
        .map(std::time::Duration::from_secs);
    build_http_agent(
        std::time::Duration::from_secs(10),  // connect
        std::time::Duration::from_secs(30),  // response headers
        recv_body,                           // #382: None by default (Go parity)
        std::time::Duration::from_secs(15),  // per-IO wake-up (idle bound)
    )
}

/// #369 (MED): in-flight serve() threads are capped at MAX_STREAMS. serve
/// threads spawn AFTER the stream leaves the streams map (FIN dispatch), so
/// the map's own cap does not bound them - a hung local could otherwise
/// accumulate one blocked OS thread per abandoned stream. Over the cap the
/// visitor gets 503 + RST (Go reconnect.go-style refusal, not a silent drop).
static SERVE_IN_FLIGHT: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);

/// #387 (MED): RAII reservation - the slot is released in Drop, covering
/// serve() panics, spawn-failure unwinds and every early return (the manual
/// reserve/release pair left the unwind path uncovered).
struct ServeSlot;

impl ServeSlot {
    /// Reserve an in-flight serve slot. None = at capacity: caller must
    /// 503+RST.
    fn acquire() -> Option<Self> {
        SERVE_IN_FLIGHT
            .fetch_update(std::sync::atomic::Ordering::SeqCst, std::sync::atomic::Ordering::SeqCst, |n| {
                if n >= MAX_STREAMS { None } else { Some(n + 1) }
            })
            .is_ok()
            .then_some(Self)
    }
}

impl Drop for ServeSlot {
    fn drop(&mut self) {
        SERVE_IN_FLIGHT.fetch_sub(1, std::sync::atomic::Ordering::SeqCst);
    }
}

fn serve(tx: mpsc::Sender<Message>, agent: ureq::Agent, local: Local, sid: u32, st: StreamBuf) {
    let (addr, path) = match local.resolve(&st.path) {
        Some(hit) => hit,
        None => {
            // No route matches: a real 404 answered at the SDK edge.
            tx.send(Message::Text(format!(
                "{{\"type\":\"res\",\"streamId\":{},\"status\":404,\"headers\":{{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}}}", sid).into())).ok();
            tx.send(frame(0x01, sid, b"404 page not found (no route matches this path)\n")).ok();
            tx.send(frame(0x02, sid, b"")).ok();
            return;
        }
    };
    let hop = |k: &str| {
        matches!(k.to_ascii_lowercase().as_str(), "connection" | "transfer-encoding" | "keep-alive"
            | "upgrade" | "content-length" | "host" | "proxy-connection" | "te" | "trailer")
    };
    // #212: ureq 3 - explicit agent with http_status_as_error(false) so 4xx/
    // 5xx responses arrive as values (2.x Error::Status parity: error
    // responses keep their headers and body). #354: the agent (10s connect
    // timeout, shared tunnel-lifetime pool) is passed in from connect().
    let mut rb = ureq::http::Request::builder()
        .method(st.method.as_str())
        .uri(format!("http://{}{}", addr, path));
    for (k, vs) in &st.headers {
        if hop(k) { continue; }
        for v in vs {
            rb = rb.header(k, v);
        }
    }
    // Restore the original public host (X-Forwarded-Host from the server),
    // Go sdk/stream.go parity: the Host header the local service sees is its
    // public name, so absolute URLs and Origin/Host same-origin checks work
    // through the tunnel. X-Forwarded-Host itself is still forwarded above.
    if let Some(fh) = st
        .headers
        .iter()
        .find(|(k, _)| k.eq_ignore_ascii_case("X-Forwarded-Host"))
        .and_then(|(_, v)| v.first())
        .filter(|v| !v.is_empty())
    {
        rb = rb.header("Host", fh);
    }
    let body = st.body.clone();
    let resp = match rb.body(body) {
        Ok(req) => match agent.run(req) {
            Ok(r) => Some(r),
            Err(e) => {
                tx.send(Message::Text(format!(
                    "{{\"type\":\"res\",\"streamId\":{},\"status\":502,\"headers\":{{\"Content-Type\":[\"text/html; charset=utf-8\"]}}}}", sid).into())).ok();
                tx.send(frame(0x01, sid, local_error_page(&e.to_string()).as_bytes())).ok();
                tx.send(frame(0x02, sid, b"")).ok();
                None
            }
        },
        Err(e) => {
            tx.send(Message::Text(format!(
                "{{\"type\":\"res\",\"streamId\":{},\"status\":502,\"headers\":{{\"Content-Type\":[\"text/html; charset=utf-8\"]}}}}", sid).into())).ok();
            tx.send(frame(0x01, sid, local_error_page(&e.to_string()).as_bytes())).ok();
            tx.send(frame(0x02, sid, b"")).ok();
            None
        }
    };
    let Some(resp) = resp else { return };

    // #243 M7: bodies are buffered; a response over the cap must not end
    // with a clean FIN that fakes a complete 200 - detect and RST instead.
    const BODY_CAP: usize = 64 * 1024 * 1024;
    let mut truncated = false;
    // #212: single response path (http_status_as_error(false)) - 2xx and
    // 4xx/5xx both arrive here with headers + body (2.x had two branches).
    let (parts, mut rbody) = resp.into_parts();
    let status = parts.status.as_u16();
    let mut hdrs: Vec<(String, Vec<String>)> = Vec::new();
    // #243 M6: get_all(name) returns every value - single get() returns
    // only the first, losing repeated headers (Set-Cookie). Group them under
    // one JSON key: a duplicate member per value made the Go server's map
    // decode keep only the last cookie.
    for name in parts.headers.keys() {
        let name = name.as_str();
        if hop(name) { continue; }
        let vals: Vec<String> = parts
            .headers
            .get_all(name)
            .iter()
            .map(|v| String::from_utf8_lossy(v.as_bytes()).to_string())
            .collect();
        if !vals.is_empty() {
            hdrs.push((name.to_string(), vals));
        }
    }
    let mut buf = Vec::new();
    // #369: Body::into_reader() (not as_reader()) keeps ureq's budget
    // enforcement active - as_reader is the raw escape hatch that ignores
    // recv timeouts.
    let mut rd = rbody.into_reader();
    let body_read_result =
        std::io::Read::take(&mut rd, BODY_CAP as u64 + 1).read_to_end(&mut buf);
    if buf.len() > BODY_CAP {
        buf.truncate(BODY_CAP);
        truncated = true;
    }
    // #369: a body-phase read error (recv_body/per-read timeout on a hung
    // local) must NOT end as a clean FIN - the visitor would see a
    // "complete" 200 with a truncated body (#243 M7 semantics apply
    // mid-body too).
    let body_incomplete = body_read_result.is_err();
    if let Some(ref e) = body_read_result.err() {
        // #387: distinguish the failure class - an idle timeout means the
        // local stalled (per-read budget), a reset/EOF means it died.
        let kind = e.kind();
        let why = if matches!(kind, std::io::ErrorKind::TimedOut | std::io::ErrorKind::WouldBlock) {
            "idle timeout (per-read budget)"
        } else if matches!(kind, std::io::ErrorKind::ConnectionReset
                                | std::io::ErrorKind::UnexpectedEof
                                | std::io::ErrorKind::BrokenPipe) {
            "local connection closed"
        } else {
            "read failed"
        };
        eprintln!("etunnel: stream {}: body read incomplete: {} ({})", sid, why, e);
    }

    let hdr_json = hdrs
        .iter()
        .map(|(k, vs)| {
            let values = vs
                .iter()
                .map(|v| format!("\"{}\"", json_escape(v)))
                .collect::<Vec<_>>()
                .join(",");
            format!("\"{}\":[{}]", json_escape(k), values)
        })
        .collect::<Vec<_>>()
        .join(",");
    tx.send(Message::Text(format!(
        "{{\"type\":\"res\",\"streamId\":{},\"status\":{},\"headers\":{{{}}}}}", sid, status, hdr_json).into())).ok();
    for chunk in buf.chunks(MAXP) {
        tx.send(frame(0x01, sid, chunk)).ok();
    }
    if truncated || body_incomplete {
        // #243 M7 + #369: the visitor must see a reset, not a "complete" 200
        // with a missing tail (over-cap) or no tail at all (recv timeout).
        if body_incomplete {
            eprintln!("etunnel: stream {}: body read incomplete, sending RST", sid);
        } else {
            eprintln!("etunnel: stream {}: response exceeded the 64MiB buffer, sending RST", sid);
        }
        tx.send(frame(0x03, sid, b"")).ok();
    } else {
        tx.send(frame(0x02, sid, b"")).ok();
    }
}

fn backoff_ms(attempt: u32) -> u64 {
    // 500ms, 1s, 2s, ... capped at 30s, then ±20% jitter. The jitter mixes in
    // the RandomState seed instead of subsec_nanos alone: nanos-derived
    // jitter is predictable across processes started in the same millisecond
    // (#53 LOW).
    let base = (500u64 << attempt.min(6)).min(30_000);
    let r = RandomState::new().build_hasher().finish();
    base * (800 + r % 401) / 1000
}

pub fn main_cli() {
    // Args: [options] [local-port-or-addr]. Options (all optional):
    //   --route PREFIX=ADDR[,strip]   repeatable; switches to multi-target
    //   --config PATH                 key=value config with [route] blocks
    //   --server URL / --token KEY / --subdomain NAME
    // Precedence: flags > env (ETUNNEL_*) > --config file > defaults.
    let mut server_arg: Option<String> = None;
    let mut token_arg: Option<String> = None;
    let mut subdomain_arg: Option<String> = None;
    let mut route_specs: Vec<String> = Vec::new();
    let mut conf_path: Option<String> = None;
    let mut positional: Option<String> = None;
    let mut args = std::env::args().skip(1);
    while let Some(a) = args.next() {
        match a.as_str() {
            "--route" => route_specs.push(args.next().unwrap_or_else(|| { eprintln!("etunnel: --route needs PREFIX=ADDR[,strip]"); std::process::exit(2); })),
            "--config" => conf_path = Some(args.next().unwrap_or_else(|| { eprintln!("etunnel: --config needs a path"); std::process::exit(2); })),
            "--server" => server_arg = Some(args.next().unwrap_or_else(|| { eprintln!("etunnel: --server needs a URL"); std::process::exit(2); })),
            "--token" => token_arg = Some(args.next().unwrap_or_else(|| { eprintln!("etunnel: --token needs a key"); std::process::exit(2); })),
            "--subdomain" => subdomain_arg = Some(args.next().unwrap_or_else(|| { eprintln!("etunnel: --subdomain needs a name"); std::process::exit(2); })),
            "--help" | "-h" => {
                eprintln!("usage: etunnel [--server URL] [--token KEY] [--subdomain NAME] [local-port-or-addr]\n       etunnel [--config etunnel.conf] [--route PREFIX=ADDR[,strip]]...");
                std::process::exit(0);
            }
            other if other.starts_with("--") => { eprintln!("etunnel: unknown flag {}", other); std::process::exit(2); }
            other => positional = Some(other.to_string()),
        }
    }
    let conf = {
        let path = conf_path.clone().or_else(|| std::path::Path::new("etunnel.conf").exists().then(|| "etunnel.conf".to_string()));
        match path {
            Some(p) => match std::fs::read_to_string(&p) {
                Ok(text) => match parse_conf(&text) {
                    Ok(c) => c,
                    Err(e) => { eprintln!("etunnel: {}: {}", p, e); std::process::exit(2); }
                },
                Err(e) => { eprintln!("etunnel: read {}: {}", p, e); std::process::exit(2); }
            },
            None => parse_conf("").unwrap(),
        }
    };
    let server = server_arg
        .or_else(|| std::env::var("ETUNNEL_SERVER").ok())
        .or(conf.server)
        .unwrap_or_else(|| option_env!("ETUNNEL_BUILD_SERVER").unwrap_or("wss://t.etun.uk/tunnel").to_string());
    let token = token_arg
        .or_else(|| std::env::var("ETUNNEL_TOKEN").ok())
        .or(conf.token);
    let subdomain = subdomain_arg
        .or_else(|| std::env::var("ETUNNEL_SUBDOMAIN").ok())
        .or(conf.subdomain);
    // CLI --route specs win over config [route] blocks; a positional/local
    // only applies in single-target mode.
    let cli_routes: Result<Vec<Route>, String> = route_specs.iter()
        .map(|s| parse_route_spec(s)).collect();
    let cli_routes = match cli_routes {
        Ok(rs) => rs,
        Err(e) => { eprintln!("etunnel: {}", e); std::process::exit(2); }
    };
    let (local, routes) = if !cli_routes.is_empty() {
        if positional.is_some() { eprintln!("etunnel: positional <local-port-or-addr> cannot be combined with --route"); std::process::exit(2); }
        (None, cli_routes)
    } else if !conf.routes.is_empty() {
        (None, conf.routes)
    } else {
        let l = positional
            .or_else(|| std::env::var("ETUNNEL_LOCAL").ok())
            .unwrap_or_else(|| "3000".into());
        let l = if l.contains(':') { l } else { format!("127.0.0.1:{}", l) };
        let (host, port) = l.rsplit_once(':').unwrap();
        let port: u16 = port.parse().unwrap_or(3000);
        (Some(format!("{}:{}", host, port)), Vec::new())
    };
    if local.is_none() && routes.is_empty() {
        eprintln!("etunnel: nothing to expose (no --route, no config [route], no local address)");
        std::process::exit(2);
    }
    // ETUNNEL_RECONNECT=0 restores the one-shot behaviour (exit on first error).
    let reconnect = std::env::var("ETUNNEL_RECONNECT").map(|v| v != "0").unwrap_or(true);

    // SIGINT/SIGTERM keep their default disposition: the process dies at once,
    // so a stopped CLI never reconnects.
    let mut attempt: u32 = 0;
    // Carried across drops so a reconnect reclaims the same subdomain.
    let mut resume: Option<String> = None;
    loop {
        let connected = if !routes.is_empty() {
            connect_routes(&server, routes.clone(), token.as_deref(), subdomain.as_deref(), resume.as_deref())
        } else {
            connect_full_resume(&server, local.as_deref().unwrap(), token.as_deref(), subdomain.as_deref(), resume.as_deref())
        };
        match connected {
            Ok(t) => {
                println!("TUNNEL_URL: {}", t.url);
                attempt = 0;
                if !t.resume_token.is_empty() {
                    resume = Some(t.resume_token.clone());
                }
                if !reconnect {
                    // #243 L4 + #345: one-shot mode still SERVES traffic.
                    // Wait for the tunnel to close (reader exits on bye /
                    // transport error), then exit 0. Exiting immediately
                    // regressed the #53 serving path: the process quit
                    // before any request could be served, so e.g. the
                    // silent-send e2e saw a client that never answers.
                    while !t.closed.load(Ordering::SeqCst) {
                        thread::sleep(std::time::Duration::from_millis(200));
                    }
                    eprintln!("etunnel: connection closed");
                    std::process::exit(0);
                }
                while !t.closed.load(Ordering::SeqCst) {
                    thread::sleep(std::time::Duration::from_millis(200));
                }
                eprintln!("etunnel: connection lost, reconnecting");
            }
            Err(e) => {
                eprintln!("etunnel: {}", e);
                if !reconnect {
                    std::process::exit(1);
                }
            }
        }
        let delay = backoff_ms(attempt);
        attempt = attempt.saturating_add(1);
        eprintln!("etunnel: reconnect in {}ms", delay);
        thread::sleep(std::time::Duration::from_millis(delay));
    }
}

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
//   let creds = etunnel_login("https://t.etun.uk", None, 600).ok();
// Binds a random 127.0.0.1 port, opens the browser (prints the URL when the
// opener fails), waits for the one-time code (10-minute budget), exchanges
// it. Persist creds and pass it as the token option on future connects.
pub struct LoginCredentials {
    pub api_token: String,
    pub subdomains: Vec<String>,
    pub plan: String,
}

pub fn etunnel_login<F: Fn(&str) -> std::io::Result<()>>(
    server: &str,
    open_browser: Option<F>,
    timeout_secs: u64,
) -> Result<LoginCredentials, String> {
    use std::io::{Read, Write};
    let base = server.trim_end_matches('/');
    if base.is_empty() {
        return Err("etunnel: login: server required".into());
    }

    let srv = std::net::TcpListener::bind("127.0.0.1:0").map_err(|e| e.to_string())?;
    let port = srv.local_addr().map_err(|e| e.to_string())?.port();

    let start_body = format!("{{\"redirect_uri\":\"http://127.0.0.1:{port}/callback\"}}");
    // #354: login gets the same 10s connect bound (ureq 2's default was 30s).
    let agent = build_production_agent();
    let start = agent.post(&format!("{base}/auth/cli/start"))
        .header("Content-Type", "application/json")
        .send(start_body.as_bytes()) // #212: ureq 3 (send_string -> send)
        .map_err(|e| format!("etunnel: login start: {e}"))?
        .body_mut()
        .read_to_string()
        .map_err(|e| e.to_string())?;
    let auth_url = json_field(&start, "auth_url").ok_or("etunnel: login: empty start payload")?;
    let device_code = json_field(&start, "device_code").ok_or("etunnel: login: empty start payload")?;
    let mut opened = false;
    if let Some(opener) = &open_browser {
        if opener(&auth_url).is_ok() { opened = true; }
    }
    if !opened {
        let cmd = if cfg!(target_os = "macos") { "open" } else { "xdg-open" };
        if std::process::Command::new(cmd).arg(&auth_url).spawn().is_ok() {
            opened = true;
        }
    }
    if !opened {
        eprintln!("etunnel: authorize in your browser: {auth_url}");
    }

    srv.set_nonblocking(true).ok();
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(timeout_secs);
    let mut code = String::new();
    while code.is_empty() {
        if std::time::Instant::now() > deadline {
            return Err("etunnel: login timed out".into());
        }
        let (mut c, _) = match srv.accept() {
            Ok(x) => x,
            Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                std::thread::sleep(std::time::Duration::from_millis(100));
                continue;
            }
            Err(e) => return Err(e.to_string()),
        };
        let mut req = String::new();
        let _ = c.read_to_string(&mut req);
        if let Some(q) = req.split(' ').nth(1) {
            if let Some(kv) = q.split('?').nth(1) {
                for pair in kv.split('&') {
                    if let Some(v) = pair.strip_prefix("code=") {
                        code = v.to_string();
                    }
                }
            }
        }
        let body = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>";
        let _ = c.write_all(format!(
            "HTTP/1.0 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            body.len(), body).as_bytes());
    }
    drop(srv);

    let ex_body = format!("{{\"device_code\":\"{device_code}\",\"code\":\"{code}\"}}");
    let ex = agent.post(&format!("{base}/auth/cli/exchange"))
        .header("Content-Type", "application/json")
        .send(ex_body.as_bytes()) // #212: ureq 3 (send_string -> send)
        .map_err(|e| format!("etunnel: login exchange: {e}"))?
        .body_mut()
        .read_to_string()
        .map_err(|e| e.to_string())?;
    let api_token = json_field(&ex, "api_token").filter(|t| !t.is_empty())
        .ok_or("etunnel: login: no api_token in exchange response")?;
    let subdomains = json_string_array(&ex, "subdomains").unwrap_or_default();
    let plan = json_field(&ex, "plan").unwrap_or_default();
    Ok(LoginCredentials { api_token, subdomains, plan })
}

// Minimal extractors for the flat exchange payload (no JSON crate needed).
fn json_field(s: &str, key: &str) -> Option<String> {
    let pat = format!("\"{key}\":\"");
    let i = s.find(&pat)? + pat.len();
    let rest = &s[i..];
    let mut out = String::new();
    let mut esc = false;
    for ch in rest.chars() {
        if esc { out.push(ch); esc = false; continue; }
        match ch {
            '\\' => esc = true,
            '"' => return Some(out),
            _ => out.push(ch),
        }
    }
    None
}

fn json_string_array(s: &str, key: &str) -> Option<Vec<String>> {
    let pat = format!("\"{key}\":[");
    let i = s.find(&pat)? + pat.len();
    let rest = &s[i..];
    let end = rest.find(']')?;
    let inner = &rest[..end];
    Some(inner.split(',').map(|x| x.trim().trim_matches('"').to_string()).filter(|x| !x.is_empty()).collect())
}

#[cfg(test)]
mod login_e2e {
    use super::*;
    // E2E against sdks/testtools/loginserver (run via tests/test_login.sh,
    // which exports FX_ADDR). Skipped when the fixture is not up.
    #[test]
    fn loopback_login_start_grant_exchange() {
        let addr = match std::env::var("FX_ADDR") {
            Ok(a) if !a.is_empty() => a,
            _ => { eprintln!("SKIP: FX_ADDR not set"); return; }
        };
        let creds = etunnel_login(&format!("http://{addr}"), Some(|u: &str| {
            std::process::Command::new("curl").args(["-s", "-o", "/dev/null", u]).spawn().map(|_| ()).map_err(|e| e).ok();
            Ok(())
        }), 30).expect("login flow failed");
        assert_eq!(creds.api_token, "tok-123");
        assert_eq!(creds.subdomains, vec!["my-sub"]);
        assert_eq!(creds.plan, "pro");
    }
}

#[cfg(test)]
mod proto_gate_tests {
    use super::extract_num;

    #[test]
    fn extract_num_parses_welcome_proto() {
        assert_eq!(extract_num("{\"type\":\"welcome\",\"proto\":2,\"url\":\"https://x\"}", "proto"), Some(2.0));
        assert_eq!(extract_num("{\"type\":\"welcome\",\"proto\":1}", "proto"), Some(1.0));
        assert_eq!(extract_num("{\"type\":\"welcome\",\"url\":\"https://x\"}", "proto"), None);
    }

    #[test]
    fn proto_gate_rejects_above_v1() {
        // mirrors the gate in connect_local: a missing proto counts as v1
        let gate = |p: Option<f64>| p.unwrap_or(1.0) > 1.0;
        assert!(gate(extract_num("{\"type\":\"welcome\",\"proto\":2}", "proto")));
        assert!(!gate(extract_num("{\"type\":\"welcome\",\"proto\":1}", "proto")));
        assert!(!gate(extract_num("{\"type\":\"welcome\"}", "proto")));
    }
}

#[cfg(test)]
mod ureq3_serve_tests {
    // #212: focused coverage of the rewritten serve() (ureq 3 agent path) -
    // the wssserver shell e2e is environment-flaky (fails identically on
    // pristine main with ureq 2), so the http-client rewrite is verified
    // in-process: a real local HTTP server answers, serve() replays the
    // request through the ureq 3 agent, and the tunnel wire messages are
    // asserted from the outbound channel.
    use super::*;
    use std::io::{Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::sync::mpsc;

    fn serve_against(responder: fn(TcpStream)) -> (mpsc::Receiver<Message>, std::thread::JoinHandle<()>, u16) {
        let ln = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = ln.local_addr().unwrap().port();
        std::thread::spawn(move || {
            let (c, _) = ln.accept().unwrap();
            responder(c);
        });

        let mut st = StreamBuf {
            method: "GET".into(),
            path: "/x?y=1".into(),
            headers: HashMap::new(),
            body: Vec::new(),
            size: 0,
        };
        st.headers.insert("X-Probe".into(), vec!["yes".into()]);
        st.headers.insert("X-Multi".into(), vec!["a".into(), "b".into()]);

        let (tx, rx) = mpsc::channel();
        let local = Local::One(format!("127.0.0.1:{}", port));
        let handle = std::thread::spawn(move || serve(tx, build_production_agent(), local, 1, st));
        (rx, handle, port)
    }

    fn wire_msgs(rx: mpsc::Receiver<Message>) -> Vec<Message> {
        let mut out = Vec::new();
        while let Ok(m) = rx.recv_timeout(std::time::Duration::from_secs(5)) {
            let fin = matches!(m, Message::Binary(ref b) if b.first() == Some(&0x02));
            out.push(m);
            if fin {
                break; // FIN ends the exchange
            }
        }
        out
    }

    #[test]
    fn serve_replays_request_via_ureq3_and_forwards_response() {
        fn responder(mut c: TcpStream) {
            let mut buf = [0u8; 2048];
            let n = c.read(&mut buf).unwrap_or(0);
            let req = String::from_utf8_lossy(&buf[..n]).to_string();
            assert!(req.starts_with("GET /x?y=1 "), "method/path/query: {}", req);
            assert!(req.contains("x-probe: yes"), "lowercased probe header missing: {}", req);
            assert!(req.contains("x-multi: a"), "multi-value header (a): {}", req);
            assert!(req.contains("x-multi: b"), "multi-value header (b) lost (#243 M6): {}", req);
            let body = b"ureq3-ok";
            let resp = format!(
                "HTTP/1.1 200 OK\r\ncontent-length: {}\r\nx-reply: fine\r\n\r\n",
                body.len()
            );
            c.write_all(resp.as_bytes()).unwrap();
            c.write_all(body).unwrap();
        }

        let (rx, handle, _) = serve_against(responder as fn(TcpStream));
        let msgs = wire_msgs(rx);

        // res frame first
        let first = msgs.first().expect("expected res text frame");
        let Message::Text(t) = first else {
            panic!("expected res text frame")
        };
        assert!(t.contains("\"status\":200"), "status: {}", t);
        assert!(t.contains("\"x-reply\":[\"fine\"]"), "reply header: {}", t);
        // multi-value REQUEST header fidelity is asserted in the responder
        // above (x-multi: a AND b both arrive at the local service, #243 M6).

        // DATA frame with the exact body bytes
        let second = msgs.get(1).expect("expected DATA frame");
        let Message::Binary(b) = second else {
            panic!("expected DATA frame")
        };
        assert_eq!(b.first(), Some(&0x01));
        assert!(b.windows(8).any(|w| w == b"ureq3-ok"), "body bytes missing");

        // FIN last
        let third = msgs.get(2).expect("expected FIN frame");
        let Message::Binary(fin) = third else {
            panic!("expected FIN frame")
        };
        assert_eq!(fin.first(), Some(&0x02));
        handle.join().expect("serve thread must not panic (#212 rewrite)");
    }

    #[test]
    fn serve_502_on_refused_local() {
        // nothing listens on this port: ureq must surface a transport error
        // and serve() must answer 502 + error page instead of hanging.
        let (rx, handle, _) = serve_against(|mut c: TcpStream| {
            let mut buf = [0u8; 2048];
            let _ = c.read(&mut buf);
        });
        let msgs = wire_msgs(rx);
        match msgs.first() {
            Some(Message::Text(t)) => assert!(t.contains("\"status\":502"), "502 expected, got {}", t),
            _ => panic!("expected 502 res frame"),
        }
        handle.join().expect("serve thread must not panic on transport error");
    }

    #[test]
    fn serve_sets_local_host_to_x_forwarded_host() {
        // Host header parity with sdk/stream.go: the local app must see its
        // public host (X-Forwarded-Host from the server) as Host, and keep
        // receiving X-Forwarded-Host itself. ureq 3 honours a user-set Host.
        let ln = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = ln.local_addr().unwrap().port();
        let seen = Arc::new(Mutex::new(String::new()));
        let seen2 = Arc::clone(&seen);
        std::thread::spawn(move || {
            let (mut c, _) = ln.accept().unwrap();
            let mut buf = [0u8; 4096];
            let n = c.read(&mut buf).unwrap_or(0);
            *seen2.lock().unwrap() = String::from_utf8_lossy(&buf[..n]).to_string();
            let body = b"ok";
            let _ = c.write_all(
                format!("HTTP/1.1 200 OK\r\ncontent-length: {}\r\n\r\n", body.len()).as_bytes(),
            );
            let _ = c.write_all(body);
        });
        let mut st = StreamBuf {
            method: "GET".into(),
            path: "/".into(),
            headers: HashMap::new(),
            body: Vec::new(),
            size: 0,
        };
        st.headers.insert("X-Forwarded-Host".into(), vec!["dev.t.example".into()]);
        st.headers.insert("Host".into(), vec!["dev.t.example".into()]);
        let (tx, rx) = mpsc::channel();
        let handle = std::thread::spawn(move || {
            serve(tx, build_production_agent(), Local::One(format!("127.0.0.1:{}", port)), 1, st)
        });
        wire_msgs(rx);
        handle.join().unwrap();
        let raw = seen.lock().unwrap().to_lowercase();
        assert!(raw.contains("host: dev.t.example\r\n"), "local Host not the public host: {}", raw);
        assert!(raw.contains("x-forwarded-host: dev.t.example\r\n"), "X-Forwarded-Host dropped: {}", raw);
        assert!(!raw.contains("host: 127.0.0.1"), "Host still the local address: {}", raw);
    }
}

#[cfg(test)]
mod edge_probe_tests {
    use super::*;

    fn with_env<T>(k: &str, v: Option<&str>, f: impl FnOnce() -> T) -> T {
        let prev = std::env::var(k).ok();
        match v {
            Some(s) => std::env::set_var(k, s),
            None => std::env::remove_var(k),
        }
        let out = f();
        match prev {
            Some(s) => std::env::set_var(k, s),
            None => std::env::remove_var(k),
        }
        out
    }

    #[test]
    fn edge_state_strings() {
        assert_eq!(EdgeState::Unknown.as_str(), "unknown");
        assert_eq!(EdgeState::Ok.to_string(), "ok");
        assert_eq!(EdgeState::Unreachable.as_str(), "unreachable");
        for s in [EdgeState::Unknown, EdgeState::Ok, EdgeState::Unreachable] {
            assert_eq!(EdgeState::from_u8(s.to_u8()), s);
        }
    }

    #[test]
    fn edge_probe_config_resolution() {
        // defaults: 60s, no override; negative disables; option beats env
        let c = EdgeProbeConfig::resolve(None, None).expect("enabled by default");
        assert_eq!(c.interval, Duration::from_secs(60));
        assert!(c.base.is_none());
        assert!(EdgeProbeConfig::resolve(None, Some(-1.0)).is_none());
        let c = EdgeProbeConfig::resolve(Some("http://127.0.0.1:9/"), Some(0.5)).unwrap();
        assert_eq!(c.base.as_deref(), Some("http://127.0.0.1:9"));
        assert_eq!(c.interval, Duration::from_millis(500));
        assert_eq!(c.target("http://x"), "http://127.0.0.1:9".to_string() + EDGE_HEALTH_PATH);
        assert_eq!(EdgeProbeConfig::resolve(None, None).unwrap().target("http://x/"), "http://x".to_string() + EDGE_HEALTH_PATH);
        with_env("ETUNNEL_EDGE_PROBE_URL", Some("http://env-edge"), || {
            with_env("ETUNNEL_EDGE_PROBE_INTERVAL", Some("2"), || {
                let c = EdgeProbeConfig::resolve(None, None).unwrap();
                assert_eq!(c.base.as_deref(), Some("http://env-edge"));
                assert_eq!(c.interval, Duration::from_secs(2));
                let c = EdgeProbeConfig::resolve(Some("http://opt"), Some(1.0)).unwrap();
                assert_eq!(c.base.as_deref(), Some("http://opt"));
                assert_eq!(c.interval, Duration::from_secs(1));
            })
        });
        with_env("ETUNNEL_EDGE_PROBE_INTERVAL", Some("-5"), || {
            assert!(EdgeProbeConfig::resolve(None, None).is_none());
        });
    }

    #[test]
    fn hostname_falls_back_to_url_authority() {
        assert_eq!(hostname_host("dev.t.example", "https://x"), "dev.t.example");
        assert_eq!(hostname_host("", "https://dev.t.example/a?b"), "dev.t.example");
    }
}

#[cfg(test)]
mod connect_timeout_tests {
    // #354: the agent bounds connects - a blackhole local (non-routable
    // 10.255.255.1:81, SYN never answered) must surface a 502 within the
    // connect budget instead of parking serve() forever. Uses a 1s budget
    // (same config path as the production 10s) to keep the suite fast.
    use super::*;
    use std::sync::mpsc;

    #[test]
    fn connect_timeout_surfaces_502_on_blackhole_local() {
        let (tx, rx) = mpsc::channel();
        let st = StreamBuf {
            method: "GET".into(),
            path: "/".into(),
            headers: HashMap::new(),
            body: Vec::new(),
            size: 0,
        };
        // 10.255.255.1:81: in the TEST-NG net, SYNs to it are silently
        // dropped - exactly the hang the missing timeout caused (#354).
        let agent = build_http_agent(
            std::time::Duration::from_secs(1),
            std::time::Duration::from_secs(1), // #369 recv_response budget
            None, // #382: no total body budget (idle-bound only)
            std::time::Duration::from_millis(300), // per-IO wake-up
        );
        let handle = std::thread::spawn(move || {
            serve(tx, agent, Local::One("10.255.255.1:81".into()), 1, st)
        });

        let t0 = std::time::Instant::now();
        let mut saw_502 = false;
        while !saw_502 {
            let m = rx.recv_timeout(std::time::Duration::from_secs(6))
                .expect("serve() never answered within 6s - connect timeout missing (#354)");
            if let Message::Text(t) = &m {
                if t.contains("\"status\":502") {
                    saw_502 = true;
                }
            }
        }
        let elapsed = t0.elapsed();
        assert!(elapsed < std::time::Duration::from_secs(5),
            "502 took {:?} - connect timeout not bounding (#354)", elapsed);
        handle.join().expect("serve thread must not panic");
    }

    #[test]
    fn agent_config_is_pinned() {
        // #357: redirects pinned at 10; builder must accept the production
        // settings (10s connect) without drift.
        let _ = build_http_agent(
            std::time::Duration::from_secs(10),
            std::time::Duration::from_secs(30),
            None, // #382: no total body budget by default
            std::time::Duration::from_secs(15),
        );
    }
}

#[cfg(test)]
mod serve_bounds_tests {
    // #369 (MED) regressions: recv timeouts + in-flight serve cap.
    use super::*;
    use std::io::{Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::sync::mpsc;

    // local that accepts, reads the request head, sends response HEADERS
    // but never the promised body ("head only, no body returned")
    fn head_only_server() -> u16 {
        let ln = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = ln.local_addr().unwrap().port();
        std::thread::spawn(move || {
            let (mut c, _) = ln.accept().unwrap();
            let mut buf = [0u8; 2048];
            let _ = c.read(&mut buf);
            let _ = c.write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 4096\r\n\r\n");
            let _ = c.flush();
            std::thread::sleep(std::time::Duration::from_secs(30)); // body never comes
        });
        port
    }

    // local that accepts and never answers at all ("returns nothing at all")
    fn silent_server() -> u16 {
        let ln = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = ln.local_addr().unwrap().port();
        std::thread::spawn(move || {
            let (mut c, _) = ln.accept().unwrap();
            let mut buf = [0u8; 2048];
            let _ = c.read(&mut buf);
            std::thread::sleep(std::time::Duration::from_secs(30));
            drop(c);
        });
        port
    }

    fn run_serve_collect(port: u16, recv_response: u64, recv_body: Option<u64>) -> std::time::Duration {
        let (tx, rx) = mpsc::channel();
        let st = StreamBuf {
            method: "GET".into(),
            path: "/".into(),
            headers: HashMap::new(),
            body: Vec::new(),
            size: 0,
        };
        let agent = build_http_agent(
            std::time::Duration::from_secs(1),
            std::time::Duration::from_secs(recv_response),
            recv_body.map(std::time::Duration::from_secs),
            std::time::Duration::from_millis(300),
        );
        let h = std::thread::spawn(move || {
            serve(tx, agent, Local::One(format!("127.0.0.1:{}", port)), 1, st)
        });
        let t0 = std::time::Instant::now();
        let mut saw_rst = false;
        while !saw_rst {
            let m = rx.recv_timeout(std::time::Duration::from_secs(5))
                .expect("serve() never ended - body timeout missing (#369)");
            if let Message::Binary(ref b) = m {
                if b.first() == Some(&0x03) {
                    saw_rst = true;
                }
            }
        }
        h.join().expect("serve thread must exit after body timeout (#369)");
        t0.elapsed()
    }

    fn run_serve(port: u16, recv_response: u64, recv_body: Option<u64>) -> std::time::Duration {
        let (tx, rx) = mpsc::channel();
        let st = StreamBuf {
            method: "GET".into(),
            path: "/".into(),
            headers: HashMap::new(),
            body: Vec::new(),
            size: 0,
        };
        let agent = build_http_agent(
            std::time::Duration::from_secs(1),              // connect
            std::time::Duration::from_secs(recv_response),  // #369 recv_response
            recv_body.map(std::time::Duration::from_secs),  // #382: None = unbounded
            std::time::Duration::from_millis(300),          // per-IO wake-up
        );
        let h = std::thread::spawn(move || {
            serve(tx, agent, Local::One(format!("127.0.0.1:{}", port)), 1, st)
        });
        let t0 = std::time::Instant::now();
        let mut saw_502 = false;
        while !saw_502 {
            let m = rx.recv_timeout(std::time::Duration::from_secs(5))
                .expect("serve() never answered - recv timeouts missing (#369)");
            if let Message::Text(ref t) = m {
                if t.contains("\"status\":502") {
                    saw_502 = true;
                }
            }
        }
        h.join().expect("serve thread must exit after timeout (#369)");
        t0.elapsed()
    }

    #[test]
    fn head_only_local_body_timeout_ends_in_rst() {
        // #369 + #382: res(200) headers arrive, the body never does - the
        // visitor must get an RST (not a clean FIN) and the serve thread
        // must exit inside the per-read IDLE bound (no total body budget).
        let port = head_only_server();
        let d = run_serve_collect(port, 2, None);
        assert!(d < std::time::Duration::from_secs(4),
            "recv_body timeout not bounding: {:?}", d);
        // run_serve_collect already asserts the exchange terminated with RST
    }

    #[test]
    fn silent_local_502_within_recv_response_budget() {
        let port = silent_server();
        let d = run_serve(port, 1, None); // recv_response budget fires first here
        assert!(d < std::time::Duration::from_secs(4),
            "recv_response timeout not bounding: {:?}", d);
    }

    #[test]
    fn in_flight_serve_cap_reserves_and_releases() {
        // #387: ServeSlot acquire refuses at the cap and Drop releases
        // cleanly (also covers panic/spawn-failure unwinds). NOTE: other
        // tests in this binary hold slots concurrently (global counter), so
        // the assertions are written concurrency-safe: bounded acquisition,
        // an eventual refusal, and re-opening after release.
        let mut reserved: Vec<ServeSlot> = Vec::new();
        let mut refused = false;
        for _ in 0..MAX_STREAMS {
            match ServeSlot::acquire() {
                Some(slot) => reserved.push(slot),
                None => { refused = true; break; }
            }
        }
        assert!(reserved.len() >= 1, "at least one slot must be reservable");
        assert!(refused || reserved.len() == MAX_STREAMS,
            "slots neither refused nor at cap (held={}, refused={})", reserved.len(), refused);
        let reserved_count = reserved.len();
        drop(reserved);
        // after releasing everything we held, at least one slot re-opens
        let reopened = ServeSlot::acquire();
        assert!(reopened.is_some(), "release must re-open slots (#387)");
        drop(reopened);
        let _ = reserved_count;
    }
}

#[cfg(test)]
mod slow_body_tests {
    // #382 (HIGH) regression: a slow-but-ACTIVE body (continuous chunks,
    // total duration far beyond any total-duration budget) must complete
    // cleanly - the #369 recv_body total budget falsely killed exactly this
    // shape. The idle bound (per-read) does not fire because chunks keep
    // arriving inside the idle window.
    use super::*;
    use std::io::{Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::sync::mpsc;

    #[test]
    fn slow_active_body_completes_cleanly() {
        let ln = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = ln.local_addr().unwrap().port();
        let chunk = [b'x'; 200];
        std::thread::spawn(move || {
            let (mut c, _) = ln.accept().unwrap();
            let mut buf = [0u8; 2048];
            let _ = c.read(&mut buf);
            // 10 chunks x 200B, 200ms apart => 2.0s total body duration
            // (the #369 test-budget recv_body of 1s would have RST'd this
            // mid-stream; removal makes it complete)
            let _ = c.write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 2000\r\n\r\n");
            for _ in 0..10 {
                let _ = c.write_all(&chunk);
                let _ = c.flush();
                std::thread::sleep(std::time::Duration::from_millis(200));
            }
            std::thread::sleep(std::time::Duration::from_millis(300));
        });

        let (tx, rx) = mpsc::channel();
        let st = StreamBuf {
            method: "GET".into(),
            path: "/".into(),
            headers: HashMap::new(),
            body: Vec::new(),
            size: 0,
        };
        // same config path as production: connect 10s (unused here), recv
        // response 30s, NO total body budget, per-read idle bound 2s
        // (chunks arrive every 200ms - always inside the idle window)
        let agent = build_http_agent(
            std::time::Duration::from_secs(10),
            std::time::Duration::from_secs(30),
            None,
            std::time::Duration::from_secs(2),
        );
        let h = std::thread::spawn(move || {
            serve(tx, agent, Local::One(format!("127.0.0.1:{}", port)), 1, st)
        });

        let t0 = std::time::Instant::now();
        let mut body = Vec::new();
        let mut clean_fin = false;
        while t0.elapsed() < std::time::Duration::from_secs(10) {
            let m = match rx.recv_timeout(std::time::Duration::from_secs(6)) {
                Ok(m) => m,
                Err(_) => break,
            };
            match m {
                Message::Binary(ref b) => {
                    match b.first() {
                        Some(&0x01) => body.extend_from_slice(&b[9..]),
                        Some(&0x02) => { clean_fin = true; break; }
                        Some(&0x03) => { body.clear(); break; } // RST: budget misfire
                        _ => {}
                    }
                }
                _ => {}
            }
        }
        h.join().expect("serve thread must not panic");

        assert_eq!(body.len(), 2000, "slow body must arrive complete (got {} bytes)", body.len());
        assert!(body.iter().all(|&b| b == b'x'), "slow body content corrupted");
        assert!(clean_fin, "slow active body must end with a clean FIN, not an RST (#382)");
    }
}

#[cfg(test)]
mod header_parse_tests {
    use super::extract_headers;
    use std::collections::HashMap;

    fn hv(m: &HashMap<String, Vec<String>>, k: &str) -> Vec<String> {
        m.get(k).cloned().unwrap_or_default()
    }

    // Regression: the old state machine never reset its current key, so every
    // header after the first became a value of the first one. Rust clients
    // silently dropped Cookie/Authorization/Content-Type/X-Forwarded-Host.
    #[test]
    fn keeps_every_header_and_value() {
        let j = r#"{"type":"req","streamId":3,"method":"GET","path":"/x","headers":{"Accept":["*/*"],"Cookie":["s=1"],"Authorization":["Bearer t"],"X-Forwarded-Host":["a.example"]}}"#;
        let h = extract_headers(j);
        assert_eq!(h.len(), 4, "all header names survive: {h:?}");
        assert_eq!(hv(&h, "Accept"), vec!["*/*"]);
        assert_eq!(hv(&h, "Cookie"), vec!["s=1"]);
        assert_eq!(hv(&h, "Authorization"), vec!["Bearer t"]);
        assert_eq!(hv(&h, "X-Forwarded-Host"), vec!["a.example"]);
    }

    #[test]
    fn multi_value_and_escaped_values() {
        let j = r#"{"headers":{"Set-Cookie":["a=1; Path=/","b=2"],"X-Q":["say \"hi\" \\ ok"],"X-U":["caf\u00e9 \ud83d\ude00"]}}"#;
        let h = extract_headers(j);
        assert_eq!(hv(&h, "Set-Cookie"), vec!["a=1; Path=/", "b=2"]);
        assert_eq!(hv(&h, "X-Q"), vec![r#"say "hi" \ ok"#]);
        assert_eq!(hv(&h, "X-U"), vec!["café 😀"]);
    }

    #[test]
    fn ignores_headers_text_inside_other_values() {
        let j = r#"{"path":"/x?q=\"headers\":{bad}","headers":{"A":["1"]},"tail":{"headers":{"B":["2"]}}}"#;
        let h = extract_headers(j);
        assert_eq!(h.len(), 1, "only the top-level headers map is read: {h:?}");
        assert_eq!(hv(&h, "A"), vec!["1"]);
    }

    #[test]
    fn missing_or_empty_headers_is_empty() {
        assert!(extract_headers(r#"{"type":"req","streamId":1}"#).is_empty());
        assert!(extract_headers(r#"{"headers":{}}"#).is_empty());
    }
}
