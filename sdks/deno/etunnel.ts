// etunnel SDK for Deno (built-in WebSocket, zero dependencies).
// Buffer-based protocol client (see node/etunnel.js for the full notes).
//
// const t = await connect('wss://t.etun.uk/tunnel', 3000);
// console.log(t.url);

import { brotliCompressSync, brotliDecompressSync, deflateSync, gzipSync } from 'node:zlib';

const MAXP = 32768;

// SDK version reported in hello.version and used for the client string.
// Kept identical to deno.json by the release stamp chain
// (scripts/bump-release.py stamps this literal directly).
export const VERSION = '1.7.56';

// #243 M2: Go-parity resource limits (sdk/stream.go: maxClientStreams=256,
// SetReadLimit(128KiB)). A hostile or buggy server must not be able to OOM
// the client: refuse streams over the cap with an RST, RST a stream whose
// buffered request body passes MAX_STREAM_BODY, drop the socket on a single
// ws message above the read limit.
const MAX_STREAMS = 256;
const MAX_STREAM_BODY = 16 * 1024 * 1024;
const MAX_WS_MSG = 128 * 1024;
// #243 M3: client-side keepalive (Go pingLoop parity) - ping every 30s and
// drop the tunnel when neither pongs nor traffic arrive for 150s; without it
// a NAT blackhole keeps the client believing the tunnel is alive.
const PING_INTERVAL = 30 * 1000;
const PING_DEADLINE = 150 * 1000;

// Edge liveness (PROTOCOL.md §3a, sdk/edge.go parity): ping/pong only proves
// the control socket is alive. The public hostname can stop routing while the
// socket stays up - the edge peer lost the session, a load balancer landed
// elsewhere, or a middlebox rewrote Host on the way in. The SDK therefore
// probes its own URL periodically and makes the result observable
// (tunnel.edgeState, onLog), closing the tunnel only when the edge itself says
// it no longer knows the hostname (a reconnect re-lands it).
// EDGE_HEALTH_PATH is answered by the edge itself and never forwarded to the
// tunnel (a local app cannot forge it, the probe costs the tunnel no stream).
export const EDGE_HEALTH_PATH = '/.well-known/etunnel-health';
// EDGE_HEADER marks a genuine edge answer (200 or 404). Anything without it -
// a captive portal, a transparent proxy's error page - is "unreachable", not
// "tunnel unknown".
export const EDGE_HEADER = 'X-Etunnel-Edge';
const EDGE_PROBE_INTERVAL = 60 * 1000; // opts.edgeProbeInterval, 0 = this
const EDGE_PROBE_TIMEOUT = 10 * 1000; // bounds one probe request
const EDGE_PROBE_FIRST_DELAY = 3 * 1000; // caps the wait before the very first probe: min(interval, this)
const EDGE_PROBE_FAIL_LOG_EVERY = 5 * 60 * 1000; // "edge still unreachable" cadence after the transition line
const EDGE_LOST_THRESHOLD = 2; // consecutive marked 404s that close the tunnel (tolerates one cluster hand-off)

/**
 * Result of the most recent edge probe (PROTOCOL.md §3a): `unknown` until the
 * first probe completes (or when probes are disabled), `ok` when the edge
 * answered for this tunnel's hostname, `unreachable` when the probe did not
 * reach an etunnel edge from this host.
 */
export type EdgeState = 'unknown' | 'ok' | 'unreachable';

function frame(kind: number, id: number, payload: Uint8Array): Uint8Array {
  const p = payload || new Uint8Array(0);
  const b = new Uint8Array(9 + p.length);
  b[0] = kind;
  new DataView(b.buffer).setUint32(1, id);
  new DataView(b.buffer).setUint32(5, p.length);
  b.set(p, 9);
  return b;
}

const HOP = new Set(['connection', 'proxy-connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization', 'te', 'trailer', 'transfer-encoding', 'upgrade']);

// #286 helpers: does `buf` still carry `coding`, or did fetch hand us the
// plain entity while the header still declares the coding?
function bodyIsPlain(coding: string, buf: Uint8Array): boolean {
  try {
    if (coding === 'gzip' || coding === 'x-gzip') return !(buf.length >= 2 && buf[0] === 0x1f && buf[1] === 0x8b);
    if (coding === 'deflate') return !(buf.length >= 1 && buf[0] === 0x78); // zlib wrapper
    if (coding === 'br') { brotliDecompressSync(buf); return true; }        // decoded OK => plain
  } catch { /* malformed as `coding` => it is still coded */ }
  return false;
}

// Recompress a plain entity back into the coding the local service declared.
// Returns null when we cannot honor the coding - the caller then drops the
// Content-Encoding header instead of shipping a mismatch.
function restoreCoded(coding: string, buf: Uint8Array): Uint8Array | null {
  try {
    if (coding === 'gzip' || coding === 'x-gzip') return gzipSync(buf);
    if (coding === 'deflate') return deflateSync(buf);
    if (coding === 'br') return brotliCompressSync(buf);
  } catch { /* fall through: caller drops the declaration */ }
  return null;
}

/**
 * Options for {@linkcode connect}.
 */
export interface Options {
  /** Multi-target route table: several local services under one public
   * hostname, dispatched by URL path prefix (see normalizeRoutes). */
  routes?: Route[];
  /** API key from {@linkcode login} or /api/register; unlocks paid features. */
  token?: string;
  /** Request a specific subdomain (requires a paid plan token). */
  subdomain?: string;
  /** Client identification string sent in the hello message. */
  client?: string;
  /** Resume token from a previous tunnel; reclaims its subdomain. */
  resume?: string;
  /** Per-tunnel edge protection (JSON object string: basicAuth / allowIPs /
   *  webhooks), enforced by the server before any stream is opened. */
  policy?: string;
  /** Called with the close reason when the tunnel drops. */
  onClose?: (reason: string) => void;
  /** Injected WebSocket constructor (the CLI supervisor captures the session socket this way) instead of patching the global, which is unsafe when several connects race on shared event loops. */
  wsFactory?: (url: string) => WebSocket;
  /** Edge probe override: dial this base URL (e.g. `http://127.0.0.1:8080`) instead of the public `welcome.url`; the probe still asks for the tunnel's own hostname. Default: none. */
  edgeProbeUrl?: string;
  /** Edge probe cadence in ms: 0/omitted = 60000, negative = probes disabled. First probe after min(interval, 3 s). */
  edgeProbeInterval?: number;
  /** Receives the SDK's log lines (edge reachable/unreachable, ...); default: `console.error('etunnel: ...')`. */
  onLog?: (message: string) => void;
}

/** parsePolicy converts the JSON-object string into the object hello.policy
 *  carries; JSON.stringify would otherwise send it as a quoted string. */
function parsePolicy(p?: string): Record<string, unknown> | undefined {
  if (!p) return undefined;
  const v: unknown = JSON.parse(p);
  if (v === null || typeof v !== 'object' || Array.isArray(v)) {
    throw new Error('etunnel: policy must be a JSON object');
  }
  return v as Record<string, unknown>;
}

/**
 * A live tunnel: one WebSocket connection multiplexing HTTP streams to the
 * exposed local service.
 */
export interface Tunnel {
  /** Public HTTPS URL of the tunnel. */
  url: string;
  /** Hostname the tunnel is served under. */
  hostname: string;
  /** Subdomain the tunnel is served under. */
  subdomain: string;
  /** Server-signed token: pass back as opts.resume to reclaim the subdomain. */
  resumeToken?: string;
  /** Plan name, e.g. "Free". */
  plan: string;
  /** Result of the most recent edge probe: `unknown` until the first probe (or when disabled). */
  readonly edgeState: EdgeState;
  /** Tears the tunnel down (and stops auto-reconnect, if any). */
  close(reason?: string): void;
}

function pickHostPort(local: string | number): { host: string; port: number } {
  if (/^\d+$/.test(String(local))) return { host: '127.0.0.1', port: Number(local) };
  const m = /^(\[[^\]]+\]|[^:]+):(\d+)$/.exec(String(local));
  // #243 L7: keep IPv6 brackets; wrap bare IPv6 literals.
  if (m) return { host: m[1], port: Number(m[2]) };
  const h = String(local);
  if (h.includes(':') && !h.startsWith('[')) return { host: `[${h}]`, port: 80 };
  return { host: h, port: 80 };
}

/**
 * Expose a local service through an etunnel server and get a public HTTPS URL.
 *
 * ```ts
 * import { connect } from "jsr:@ggcode/etunnel";
 * const t = await connect("wss://t.etun.uk/tunnel", 3000);
 * console.log(t.url); // https://<random>.t.etun.uk
 * ```
 *
 * @param server  Tunnel server WebSocket URL, e.g. `wss://t.etun.uk/tunnel`.
 * @param local   Local address to expose: a port number or `host:port`.
 * @param opts    Optional token/subdomain/reconnect settings.
 * @returns The live tunnel; {@linkcode Tunnel.close} tears it down.
 */

// --- Multi-target local routing (mirrors sdk/route.go semantics) --------
export interface Route { prefix: string; addr: string; strip?: boolean; }
export function normalizeRoutes(routes: Route[]): Route[] {
  const out: Route[] = [];
  const seen = new Set<string>();
  for (let i = 0; i < routes.length; i++) {
    const r = routes[i];
    if (!r || typeof r.prefix !== 'string' || r.prefix === '') {
      throw new Error(`etunnel: route[${i}]: PathPrefix is required (use "/" for the fallback route)`);
    }
    if (!r.addr) throw new Error(`etunnel: route[${i}]: Addr is required`);
    let p = r.prefix;
    if (p[0] !== '/') throw new Error(`etunnel: route[${i}]: PathPrefix "${p}" must start with '/'`);
    while (p.length > 1 && p.endsWith('/')) p = p.slice(0, -1);
    if (seen.has(p)) throw new Error(`etunnel: route[${i}]: duplicate PathPrefix "${p}"`);
    seen.add(p);
    out.push({ prefix: p, addr: r.addr, strip: !!r.strip });
  }
  out.sort((a, b) => b.prefix.length - a.prefix.length);
  return out;
}
export function routeFor(routes: Route[], pathAndQuery: string): { addr: string; path: string } | null {
  const qi = pathAndQuery.indexOf('?');
  const path = qi >= 0 ? pathAndQuery.slice(0, qi) : pathAndQuery;
  const query = qi >= 0 ? pathAndQuery.slice(qi) : '';
  for (const r of routes) {
    if (!(r.prefix === '/' || path === r.prefix || path.startsWith(r.prefix + '/'))) continue;
    let p = path;
    if (r.strip) p = r.prefix === '/' ? path : (path === r.prefix ? '/' : path.slice(r.prefix.length));
    return { addr: r.addr, path: p + query };
  }
  return null;
}

export async function connect(server: string, local: string | number, opts: Options = {}): Promise<Tunnel> {
  // #243 L5: an explicit undefined/null local must not silently target
  // 127.0.0.1:80 - fail like the node and python SDKs.
  if (local === undefined || local === null) throw new Error('etunnel: local address is required');
  const routes = opts.routes ? normalizeRoutes(opts.routes) : null;

  const { host, port } = pickHostPort(local);
  const ws = opts.wsFactory ? opts.wsFactory(server) : new WebSocket(server, 'etunnel-v1');
  // #337-1 (HIGH): handshake-failure paths (proto gate, welcome timeout,
  // error frames) close the socket asynchronously; the close handler and
  // the teardown path touch this state, so it must exist before the ws
  // object does - declaration order used to TDZ-crash the embedder.
  const streams = new Map<number, { req: any; body: Uint8Array[]; size: number }>();
  let closed = false;

  // #243 M3: single teardown path shared by explicit close() and the ping
  // timeout below, so the pinger never outlives the socket.
  let pinger: ReturnType<typeof setInterval> | null = null;
  // Edge probe loop state (same TDZ rule as above: declared before any socket
  // callback can run). edgeState is exposed as tunnel.edgeState.
  let edgeTimer: ReturnType<typeof setTimeout> | null = null; // pending probe-loop sleep, cleared on close
  let edgeWake: (() => void) | null = null; // resolves that sleep early so the loop exits with the tunnel
  let edgeAbort: AbortController | null = null; // in-flight probe, aborted on close
  let edgeState: EdgeState = 'unknown';
  const edgeIntervalNum = Number(opts.edgeProbeInterval);
  const edgeInterval = Number.isFinite(edgeIntervalNum) ? edgeIntervalNum : EDGE_PROBE_INTERVAL;
  const edgeProbeBase = opts.edgeProbeUrl ? String(opts.edgeProbeUrl).replace(/\/+$/, '') : '';
  // #243 L3: a transport drop (no bye, no ping timeout) must still reach
  // the embedder - closeTunnel is a no-op when already closed.
  ws.onclose = () => { if (!closed) closeTunnel('connection lost'); };
  ws.binaryType = 'arraybuffer'; // default is "blob" in Deno

  await new Promise<void>((res, rej) => {
    ws.onopen = () => res();
    ws.onerror = () => rej(new Error('ws: connect failed'));
  });

  ws.send(JSON.stringify({ type: 'hello', proto: 1, subdomain: opts.subdomain, token: opts.token, client: opts.client || `etunnel-deno/${VERSION}`, version: VERSION, resume: opts.resume || undefined, policy: parsePolicy(opts.policy) }));

  const info = await new Promise<any>((res, rej) => {
    const to = setTimeout(() => {
      // #243 M4: a timed-out handshake must not leave a zombie socket.
      try { ws.close(); } catch { /* gone */ }
      rej(Object.assign(new Error('etunnel: welcome timeout (15s) - server accepted the socket but never sent welcome'), { code: 'sdk_timeout' }));
    }, 15000);
    ws.onmessage = (ev) => {
      // #243 M1: malformed text frames are ignored (Go DecodeControl
      // parity); a bare parse would crash the process.
      let m: any;
      try {
        m = JSON.parse(String(ev.data));
      } catch { return; }
      if (m.type === 'welcome') {
        // #322-6/#330-2: reject newer protocol versions loudly (PROTOCOL.md
        // §3) - decoding v2 traffic as v1 produces silent garbage.
        if (m.proto > 1) {
          clearTimeout(to);
          ws.close();
          rej(Object.assign(new Error(`etunnel: server speaks protocol v${m.proto}; update the SDK`), { code: 'proto_version' }));
          return;
        }
        clearTimeout(to);
        res(m);
      }
      else if (m.type === 'error') { clearTimeout(to); rej(Object.assign(new Error(`etunnel: server rejected: ${m.code}: ${m.message || ''}`), { code: m.code })); }
    };
  });

  let lastPong = Date.now(); // #243 M3: last pong received from the server
  let lastActivity = Date.now(); // #243 M3: last inbound ws message of any kind

  function trySend(buf: Uint8Array): void { try { ws.send(buf); } catch { /* gone */ } }

  // Edge probe log lines go to opts.onLog when given, else stderr like the
  // reconnect supervisor ("etunnel: ...").
  function log(msg: string): void {
    if (opts.onLog) { try { opts.onLog(msg); } catch { /* a broken sink must not kill the loop */ } }
    else console.error('etunnel: ' + msg);
  }

  // Stops the keepalive pinger and the edge probe loop (timer + in-flight
  // request); shared by closeTunnel and the server-bye path so neither loop
  // outlives the socket.
  function stopLoops(): void {
    if (pinger !== null) clearInterval(pinger);
    if (edgeTimer !== null) clearTimeout(edgeTimer);
    edgeTimer = null;
    if (edgeWake !== null) { const wake = edgeWake; edgeWake = null; wake(); }
    if (edgeAbort !== null) { try { edgeAbort.abort(); } catch { /* already settled */ } edgeAbort = null; }
  }

  function closeTunnel(reason: string): void {
    if (closed) return;
    closed = true;
    stopLoops();
    try { ws.send(JSON.stringify({ type: 'bye', reason })); } catch { /* gone */ }
    try { ws.close(); } catch { /* gone */ }
    opts.onClose?.(reason);
  }

  ws.onmessage = (ev) => {
    // #243 M2: 128KiB read limit - control JSON is small and frames cap at
    // 32KiB, so a bigger ws message is a protocol violation (Go tears the
    // socket down via SetReadLimit).
    const size = typeof ev.data === 'string' ? ev.data.length : (ev.data as ArrayBuffer).byteLength;
    if (size > MAX_WS_MSG) { closeTunnel('read limit exceeded'); return; }
    lastActivity = Date.now();
    if (typeof ev.data === 'string') {
      let m: any;
      try { m = JSON.parse(ev.data); } catch { return; } // #243 M1 + #322-2 converged: unknown control types are ignored; malformed KNOWN frames are fatal server-side (PROTOCOL.md §3) - the client stays alive by skipping
      if (m.type === 'req') {
        // #243 M2: refuse a replayed live id or a stream beyond the cap
        // (Go registerClientStream parity) and tell the server with an RST.
        if (streams.has(m.streamId) || streams.size >= MAX_STREAMS) {
          trySend(frame(0x03, m.streamId, new Uint8Array(0)));
          return;
        }
        streams.set(m.streamId, { req: m, body: [], size: 0 });
      }
      else if (m.type === 'ping') ws.send(JSON.stringify({ type: 'pong', ts: m.ts }));
      else if (m.type === 'pong') lastPong = Date.now(); // #243 M3
      else if (m.type === 'bye') {
        closed = true;
        stopLoops();
        opts.onClose?.(m.reason);
        try { ws.close(); } catch { /* gone */ }
      }
      return;
    }
    const b = new Uint8Array(ev.data as ArrayBuffer);
    const kind = b[0];
    const dv = new DataView(b.buffer, b.byteOffset, b.byteLength);
    const id = dv.getUint32(1);
    const payload = b.subarray(9, 9 + dv.getUint32(5));
    const st = streams.get(id);
    if (!st) return;
    if (kind === 0x01) {
      // #243 M2: bound the buffered request body; over the limit the stream
      // is refused with an RST instead of buffering the server into our RAM.
      st.size += payload.length;
      if (st.size > MAX_STREAM_BODY) { streams.delete(id); trySend(frame(0x03, id, new Uint8Array(0))); return; }
      st.body.push(payload);
    }
    else if (kind === 0x02) { streams.delete(id); handle(st, id); }
    else if (kind === 0x03) streams.delete(id);
  };

  // #243 M3: keepalive loop - ping every 30s; when neither a pong nor any
  // traffic has been seen for 150s the tunnel is dead (NAT blackhole) and
  // the socket is torn down so the supervisor can reconnect.
  pinger = setInterval(() => {
    if (closed) { if (pinger !== null) clearInterval(pinger); return; }
    try { ws.send(JSON.stringify({ type: 'ping', ts: Math.floor(Date.now() / 1000) })); } catch { return; }
    if (Date.now() - lastPong > PING_DEADLINE && Date.now() - lastActivity > PING_DEADLINE) closeTunnel('ping timeout');
  }, PING_INTERVAL);

  // Edge probe loop (PROTOCOL.md §3a). Sleeps between probes with a timer the
  // teardown path clears and resolves, so the loop exits with the tunnel and
  // leaks nothing; probes are chained (next sleep starts after the answer), so
  // a slow probe never overlaps the next one.
  function edgeSleep(ms: number): Promise<void> {
    return new Promise<void>((res) => {
      edgeWake = res;
      edgeTimer = setTimeout(() => { edgeTimer = null; edgeWake = null; res(); }, ms);
    });
  }

  // probeEdge performs one probe and classifies the answer (EDGE_PROBE.md
  // table). `lost` is true only for a marked 404 from the edge; every other
  // failure is unreachable. Uses the runtime's default fetch (environment
  // proxies honoured), never the local-service transport.
  async function probeEdge(): Promise<{ state: EdgeState; lost: boolean; err: string }> {
    const base = edgeProbeBase;
    const url = (base || info.url) + EDGE_HEALTH_PATH;
    const headers: Record<string, string> = { Accept: 'application/json', 'Cache-Control': 'no-store', 'User-Agent': `etunnel-edge-probe/${VERSION}` };
    if (base) {
      // Dial the override, but ask for the tunnel's own hostname: the edge
      // routes (and vouches) by Host, not by IP. LIMITATION: `Host` is a
      // forbidden request header in fetch - Deno's fetch (like undici in
      // Node) silently drops it from init.headers, so the override is probed
      // for whatever the dialed address itself maps to. It is still passed so
      // a runtime or fetch polyfill that allows it honours it.
      headers.Host = info.hostname;
    }
    const ac = new AbortController();
    edgeAbort = ac;
    const timer = setTimeout(() => ac.abort(), EDGE_PROBE_TIMEOUT);
    try {
      const resp = await fetch(url, { headers, signal: ac.signal });
      try { await resp.body?.cancel(); } catch { /* release the connection; the body is not needed */ }
      if (!resp.headers.get(EDGE_HEADER)) return { state: 'unreachable', lost: false, err: `etunnel: edge probe: ${info.hostname} answered ${resp.status} without ${EDGE_HEADER} (not an etunnel edge)` };
      if (resp.status === 200) return { state: 'ok', lost: false, err: '' };
      if (resp.status === 404) return { state: 'unknown', lost: true, err: `etunnel: edge probe: ${info.hostname}: edge reports no tunnel for this hostname` };
      return { state: 'unreachable', lost: false, err: `etunnel: edge probe: ${info.hostname}: unexpected status ${resp.status}` };
    } catch (e) {
      const err = ac.signal.aborted ? `request timed out after ${EDGE_PROBE_TIMEOUT / 1000}s` : ((e as Error)?.message || String(e));
      return { state: 'unreachable', lost: false, err: `etunnel: edge probe: ${err}` };
    } finally {
      clearTimeout(timer);
      if (edgeAbort === ac) edgeAbort = null;
    }
  }

  async function edgeProbeLoop(interval: number): Promise<void> {
    let delay = Math.min(interval, EDGE_PROBE_FIRST_DELAY);
    let lost = 0;
    let lastFailLog = 0;
    while (!closed) {
      await edgeSleep(delay);
      if (closed) return;
      delay = interval;
      const r = await probeEdge();
      if (closed) return; // torn down while the probe was in flight
      lost = r.lost ? lost + 1 : 0;
      if (r.state !== edgeState) {
        edgeState = r.state;
        if (r.state === 'ok') log(`edge reachable: ${info.hostname} routes to this tunnel`);
        else if (r.state === 'unreachable') {
          log(`edge unreachable: ${r.err} (the public URL may not work from this host; tunnel kept)`);
          lastFailLog = Date.now();
        }
      } else if (r.state === 'unreachable' && Date.now() - lastFailLog >= EDGE_PROBE_FAIL_LOG_EVERY) {
        log(`edge still unreachable: ${r.err}`);
        lastFailLog = Date.now();
      }
      if (lost >= EDGE_LOST_THRESHOLD) {
        log(`edge does not know this tunnel (${lost} consecutive probes): closing so a reconnect re-lands it`);
        closeTunnel('edge lost tunnel');
        return;
      }
    }
  }
  // edgeProbeInterval: 0/omitted = 60 s, negative = disabled.
  if (edgeInterval >= 0 && typeof fetch === 'function') edgeProbeLoop(edgeInterval || EDGE_PROBE_INTERVAL).catch(() => { /* probe errors are classified, never thrown */ });

  async function handle(st: { req: any; body: Uint8Array[] }, id: number) {
    const body = concat(st.body);
    const headers: Record<string, string | string[]> = {};
    for (const [k, vs] of Object.entries(st.req.headers || {})) {
      if (HOP.has(k.toLowerCase())) continue;
      headers[k] = vs as string[]; // #243 M6: keep arrays - comma-joining corrupts multi-value headers
    }
    let resp: Response;
    try {
      let dialAddr = `${host}:${port}`;
      let dialPath: string = st.req.path;
      if (routes) {
        const hit = routeFor(routes, dialPath);
        if (!hit) {
          ws.send(JSON.stringify({ type: 'res', streamId: id, status: 404, headers: { 'Content-Type': ['text/plain; charset=utf-8'] } }));
          ws.send(frame(0x01, id, new TextEncoder().encode('404 page not found (no route matches this path)\n')));
          ws.send(frame(0x02, id, new Uint8Array(0)));
          return;
        }
        dialAddr = hit.addr;
        dialPath = hit.path;
      }
      resp = await fetch(`http://${dialAddr}${dialPath}`, {
        method: st.req.method,
        // fetch accepts string[] header values; the DOM HeadersInit type
        // does not know that yet (#243 M6).
        headers: headers as unknown as Record<string, string>,
        // Copy into a Uint8Array<ArrayBuffer>: newer Deno lib.dom types only
        // accept that as BodyInit, while concat() returns the looser
        // Uint8Array<ArrayBufferLike>.
        body: ['GET', 'HEAD'].includes(st.req.method) ? undefined : new Uint8Array(body),
      });
    } catch (e) {
      ws.send(JSON.stringify({ type: 'res', streamId: id, status: 502, headers: { 'Content-Type': ['text/html; charset=utf-8'] } }));
      ws.send(frame(0x01, id, new TextEncoder().encode(localErrorPage((e as Error).message))));
      ws.send(frame(0x02, id, new Uint8Array(0)));
      return;
    }
    const rh: Record<string, string[]> = {};
    resp.headers.forEach((v, k) => { if (!HOP.has(k.toLowerCase())) (rh[k] = rh[k] || []).push(v); });
    // #286: Deno fetch decompresses gzip/deflate/br transparently yet still
    // exposes Content-Encoding on resp.headers - keep the declared coding
    // and the replayed entity consistent (PROTOCOL.md §2 identity-body
    // invariant); restore the coding, or drop the declaration if we cannot.
    let buf: Uint8Array = new Uint8Array(await resp.arrayBuffer());
    const ceKey = Object.keys(rh).find((k) => k.toLowerCase() === 'content-encoding');
    if (ceKey && buf.length > 0) {
      const coding = (rh[ceKey][rh[ceKey].length - 1] || '').split(',')[0].trim().toLowerCase();
      if (bodyIsPlain(coding, buf)) {
        const restored = restoreCoded(coding, buf);
        if (restored) buf = restored;
        else delete rh[ceKey];
      }
    }
    ws.send(JSON.stringify({ type: 'res', streamId: id, status: resp.status, headers: rh }));
    for (let i = 0; i < buf.length; i += MAXP) ws.send(frame(0x01, id, buf.subarray(i, Math.min(i + MAXP, buf.length))));
    ws.send(frame(0x02, id, new Uint8Array(0)));
  }

  function concat(parts: Uint8Array[]): Uint8Array {
    const n = parts.reduce((a, p) => a + p.length, 0);
    const out = new Uint8Array(n);
    let o = 0;
    for (const p of parts) { out.set(p, o); o += p.length; }
    return out;
  }

  return {
    url: info.url,
    hostname: info.hostname,
    subdomain: info.subdomain,
    resumeToken: info.resumeToken || '',
    plan: info.plan || '',
    get edgeState(): EdgeState { return edgeState; },
    close(reason = 'client closed') { closeTunnel(reason); },
  };
}

// CLI supervisor: keep the tunnel up across drops (ETUNNEL_RECONNECT=0 opts out).
const RETRY_MIN = 500;
const RETRY_MAX = 30000;

// Jittered exponential backoff: 500ms doubling to a 30s ceiling, +/-20% noise
// so a fleet of clients does not stampede after a server restart.
function retryDelay(attempt: number): number {
  const base = Math.min(RETRY_MIN * Math.pow(2, attempt), RETRY_MAX);
  return Math.round(base * (0.8 + Math.random() * 0.4));
}

// connect() does not expose its socket, so capture the WebSocket it constructs
// (the global is only patched for the duration of the call) and watch that.
async function connectWatched(
  server: string,
  local: string | number,
  opts: Options,
): Promise<{ tunnel: Tunnel; ws: WebSocket | null }> {
  // #243 M5: capture the socket through the documented wsFactory hook
  // instead of patching the global WebSocket, which races when several
  // connects share one event loop (node already made this move).
  const box: { ws: WebSocket | null } = { ws: null };
  const watched: Options = {
    ...opts,
    wsFactory: (u: string) => {
      const s = opts.wsFactory ? opts.wsFactory(u) : new WebSocket(u, 'etunnel-v1');
      box.ws = s;
      return s;
    },
  };
  return { tunnel: await connect(server, local, watched), ws: box.ws };
}

// Resolve once the session is over: explicit close(), server bye, or a drop.
function waitClosed(ws: WebSocket | null): Promise<void> {
  return new Promise<void>((res) => {
    if (!ws || ws.readyState === 3) return res();
    ws.addEventListener('close', () => res(), { once: true });
  });
}

async function supervise(server: string, local: string | number, opts: Options): Promise<void> {
  let stopped = false;
  let tunnel: Tunnel | null = null;
  const shutdown = (sig: string): void => {
    if (stopped) return;
    stopped = true; // never reconnect after a signal
    if (tunnel) { try { tunnel.close('received ' + sig); } catch { /* gone */ } }
    Deno.exit(0);
  };
  Deno.addSignalListener('SIGINT', () => shutdown('SIGINT'));
  Deno.addSignalListener('SIGTERM', () => shutdown('SIGTERM'));

  let resume = ''; // server-signed token: reclaim the same subdomain on reconnect
  for (let attempt = 0; !stopped; ) {
    try {
      const { tunnel: t, ws } = await connectWatched(server, local, { ...opts, resume });
      tunnel = t;
      resume = t.resumeToken || resume;
      console.log('TUNNEL_URL: ' + t.url);
      attempt = 0; // a working session resets the backoff to 500ms
      await waitClosed(ws);
      if (stopped) return;
      console.error('etunnel: tunnel closed, reconnecting');
    } catch (e) {
      if (stopped) return;
      console.error('etunnel:', (e as Error).message);
    }
    const wait = retryDelay(attempt++);
    console.error('etunnel: retrying in ' + wait + 'ms');
    await new Promise<void>((res) => setTimeout(res, wait));
  }
}

if (import.meta.main) {
  const server = Deno.env.get('ETUNNEL_SERVER') || 'wss://t.etun.uk/tunnel';
  const local = Deno.env.get('ETUNNEL_LOCAL') || Deno.args[0] || '3000';
  const opts: Options = {
    token: Deno.env.get('ETUNNEL_TOKEN'),
    subdomain: Deno.env.get('ETUNNEL_SUBDOMAIN'),
  };
  // ETUNNEL_EDGE_PROBE_INTERVAL_MS (tests shorten the edge probe cadence): 0 = 60 s, negative = off.
  const probeEvery = Deno.env.get('ETUNNEL_EDGE_PROBE_INTERVAL_MS');
  if (probeEvery !== undefined) opts.edgeProbeInterval = Number(probeEvery);
  try {
    if (Deno.env.get('ETUNNEL_RECONNECT') === '0') {
      // legacy: connect once, disconnect ends the process
      const t = await connect(server, local, opts);
      console.log('TUNNEL_URL: ' + t.url);
    } else {
      await supervise(server, local, opts);
    }
  } catch (e) {
    console.error('etunnel:', (e as Error).message);
    Deno.exit(1);
  }
}

// localErrorPage renders the themed 502 shown when the local app is down.
function localErrorPage(msg: string): string {
  const esc = String(msg).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
  return `<!doctype html><html><head><meta charset="utf-8">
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
<div class="k">error</div><div class="v err">${esc}</div>
</div>
<div class="tip"><span class="pulse"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href="https://etun.uk">etunnel</a></footer>
</main></body></html>`;
}

// --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
// await login('https://t.etun.uk') -> { api_token, subdomains, plan, expires_at }
// Persist the result; pass api_token as opts.token on future connect() calls.
/**
 * Result of {@linkcode login}: the account's API key and entitlements.
 * Persist it; pass `api_token` as {@linkcode Options.token} on later connects.
 */
export interface Credentials {
  /** The account API key (prefix et_). */
  api_token: string;
  /** Custom subdomains the account owns, or null. */
  subdomains: string[] | null;
  /** Account plan tier, e.g. "free". */
  plan: string;
  /** When the key lapses; 0 = never (no refresh needed). */
  expires_at: number;
}

/**
 * Options for {@linkcode login}.
 */
export interface LoginOptions {
  /** Override how the authorization URL is opened. */
  openBrowser?: (url: string) => void;
  /** How long to wait for browser approval (default 5 min). */
  timeoutMs?: number;
}

/** Open the authorization URL in the system browser across runtimes: Deno native, Node/Bun via node:child_process, headless fallback prints the URL. */
function defaultOpenBrowser(u: string): void {
  const g = globalThis as { Deno?: { build: { os: string }; Command: new (cmd: string, opts: { args: string[]; stdout: string; stderr: string }) => { spawn(): void } }; process?: { platform: string; versions?: Record<string, string> } };
  if (g.Deno?.build) {
    const cmd = g.Deno.build.os === 'darwin' ? 'open' : g.Deno.build.os === 'windows' ? 'rundll32 url.dll,FileProtocolHandler' : 'xdg-open';
    new g.Deno.Command(cmd, { args: [u], stdout: 'null', stderr: 'null' }).spawn(); // fire-and-forget
    return;
  }
  if (g.process?.versions) {
    import('node:child_process')
      .then((cp) => {
        const plat = g.process!.platform;
        const cmd = plat === 'darwin' ? 'open' : plat === 'win32' ? 'rundll32 url.dll,FileProtocolHandler' : 'xdg-open';
        cp.spawn(cmd, [u], { stdio: 'ignore', detached: true }).unref();
      })
      .catch(() => console.log('etunnel: authorize in your browser: ' + u));
    return;
  }
  console.log('etunnel: authorize in your browser: ' + u);
}

/**
 * Interactive CLI login (RFC 8252 loopback style): opens the browser for
 * approval and returns the account's API key - no key copying.
 *
 * ```ts
 * import { login, connect } from "jsr:@ggcode/etunnel";
 * const creds = await login("https://t.etun.uk");
 * const t = await connect("wss://t.etun.uk/tunnel", 3000, { token: creds.api_token });
 * ```
 *
 * @param server  Server origin, e.g. `https://t.etun.uk`.
 * @param opts    Timeout and browser-open customization.
 */
export async function login(server: string, opts: LoginOptions = {}): Promise<Credentials> {
  const base = String(server || '').replace(/\/+$/, '');
  if (!base) throw new Error('etunnel: login: server required');
  const timeoutMs = opts.timeoutMs ?? 10 * 60 * 1000;
  let deviceCode = '';
  const ac = new AbortController();
  const timer = setTimeout(() => ac.abort(new Error('etunnel: login timed out')), timeoutMs);

  const code = await new Promise<string>((resolve, reject) => {
    let settled = false;
    const srv = Deno.serve({ hostname: '127.0.0.1', port: 0, signal: ac.signal }, (req) => {
      const u = new URL(req.url);
      const c = u.searchParams.get('code');
      if (u.pathname !== '/callback' || !c) return new Response('not found', { status: 404 });
      settled = true;
      clearTimeout(timer);
      setTimeout(() => srv.unref(), 500); // let the response flush, then stop listening
      resolve(c);
      return new Response('<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>', { headers: { 'Content-Type': 'text/html; charset=utf-8' } });
    });
    srv.finished.catch((e) => { if (!settled) { clearTimeout(timer); reject(e); } });
    (async () => {
      try {
        const redirectUri = 'http://127.0.0.1:' + (srv.addr as { port: number }).port + '/callback';
        const r = await fetch(base + '/auth/cli/start', {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ redirect_uri: redirectUri }), signal: ac.signal,
        });
        if (!r.ok) throw new Error('etunnel: login start: HTTP ' + r.status + ' ' + (await r.text()).slice(0, 200));
        const start = await r.json() as { auth_url?: string; device_code?: string };
        if (!start.auth_url || !start.device_code) throw new Error('etunnel: login: empty start payload');
        deviceCode = start.device_code;
        const open = opts.openBrowser || defaultOpenBrowser;
        try { open(start.auth_url); } catch { /* headless: the URL is printed below */ }
        console.error('etunnel: authorize in your browser: ' + start.auth_url);
      } catch (e) { if (!settled) { clearTimeout(timer); try { srv.unref(); } catch { /* gone */ } reject(e); } }
    })();
  });

  const r2 = await fetch(base + '/auth/cli/exchange', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ device_code: deviceCode, code }),
  });
  if (!r2.ok) throw new Error('etunnel: login exchange: HTTP ' + r2.status + ' ' + (await r2.text()).slice(0, 200));
  const creds = await r2.json() as Credentials;
  if (!creds.api_token) throw new Error('etunnel: login: no api_token in exchange response');
  return creds;
}
