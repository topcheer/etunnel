// Edge liveness probe (PROTOCOL.md 3a, sdks/testtools/EDGE_PROBE.md) against
// the shared fake-edge fixture (sdks/testtools/wssserver -edge). Driven by
// tests/edge_probe.sh, which sources sdks/testtools/edge-common.sh and exports
// EDGE_WS (tunnel endpoint), EDGE_URL (fake edge), EDGE_CTRL, EDGE_HITS.
// Offline only: everything talks to 127.0.0.1.
//
// Two phases, each on its own fixture (Deno.args / argv[2]):
//   main  cases 1, 2, 3, 5 (5 = edgeProbeUrl override + request headers)
//   down  case 4: the edge listener is closed BEFORE the first probe, so no
//         pooled keep-alive connection to the old listener can answer it
//         (fetch reuses idle connections, which survive the listener close).
(globalThis as { process: { argv: string[] } }).process.argv[1] = ''; // keep the SDK's CLI auto-run block out of the test
import { readFileSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
const { connect, VERSION, EDGE_HEALTH_PATH } = await import('../etunnel.ts');

const WS = process.env.EDGE_WS || '';
const CTRL = process.env.EDGE_CTRL || '';
const HITS = process.env.EDGE_HITS || '';
const PHASE = process.argv[2] || '';
if (!WS || !CTRL || !HITS || !process.env.EDGE_URL || !PHASE) {
  console.log('FAIL: EDGE_WS/EDGE_URL/EDGE_CTRL/EDGE_HITS or phase not set - run tests/edge_probe.sh');
  process.exit(1);
}

// Watchdog: a leaked timer or a hung probe must fail the test, not hang CI
// (unref'd, so it never keeps the process alive by itself).
setTimeout(() => { console.log('FAIL: watchdog (90 s)'); process.exit(1); }, 90 * 1000).unref();

// Short interval so every case finishes in seconds; the first probe fires
// after min(interval, 3 s) = 150 ms.
const INTERVAL = 150;
const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));
const hits = () => readFileSync(HITS, 'utf8').split('\n').filter(Boolean);
const ctrl = (text: string) => writeFileSync(CTRL, text ? text + '\n' : '');
async function waitFor<T>(fn: () => T | null | false, ms: number): Promise<T | null> {
  const end = Date.now() + ms;
  for (;;) {
    const v = fn();
    if (v) return v;
    if (Date.now() > end) return null;
    await sleep(25);
  }
}

type Tunnel = Awaited<ReturnType<typeof connect>>;
async function openTunnel(extra: Record<string, unknown> = {}) {
  const t: { logs: string[]; closed: string | null; sent: string[]; tunnel: Tunnel } = { logs: [], closed: null, sent: [], tunnel: null as unknown as Tunnel };
  t.tunnel = await connect(WS, 3000, {
    edgeProbeInterval: INTERVAL,
    onLog: (m: string) => { t.logs.push(m); },
    onClose: (r: string) => { t.closed = r; },
    // wsFactory hook: record every frame the SDK sends (the bye frame in case 2).
    wsFactory: (u: string) => {
      const s: any = new WebSocket(u, 'etunnel-v1');
      const send = s.send.bind(s);
      s.send = (d: unknown) => { t.sent.push(String(d)); return send(d); };
      return s as WebSocket;
    },
    ...extra,
  });
  return t;
}
const sentBye = (t: { sent: string[] }, reason: string) => t.sent.some((f) => { try { const m = JSON.parse(f); return m.type === 'bye' && m.reason === reason; } catch { return false; } });

const LOST_LOG = 'edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it';

type Fail = (n: string, why: string) => void;

async function main(fail: Fail) {
  const pass = (n: string) => console.log(`PASS ${n}`);

  // 1) default answer (200 + marker): state ok, tunnel still open, edge_hits >= 1
  ctrl('');
  const before1 = hits().length;
  const t1 = await openTunnel();
  const initial = t1.tunnel.edgeState;
  const ok1 = await waitFor(() => t1.tunnel.edgeState === 'ok', 10000);
  const seen1 = hits().slice(before1);
  if (initial !== 'unknown') fail('1', `edgeState before the first probe: ${initial}`);
  else if (!ok1) fail('1', `edgeState never became ok (${t1.tunnel.edgeState})`);
  else if (seen1.length < 1) fail('1', 'no probe hit the fake edge');
  else if (!seen1.every((l) => l === 'GET ' + EDGE_HEALTH_PATH)) fail('1', `unexpected hit lines: ${JSON.stringify(seen1)}`);
  else if (t1.closed !== null) fail('1', `tunnel closed: ${t1.closed}`);
  else if (!t1.logs.includes(`edge reachable: ${t1.tunnel.hostname} routes to this tunnel`)) fail('1', `no reachable log: ${JSON.stringify(t1.logs)}`);
  else pass('1');
  t1.tunnel.close();
  // The loop must stop with the tunnel: with a 150 ms interval, a leaked loop
  // would add ~3 hits during this 500 ms pause.
  const hitsAtClose = hits().length;
  await sleep(500);
  if (hits().length !== hitsAtClose) fail('1', `probe loop outlived close(): ${hits().length - hitsAtClose} extra hits`);

  // 2) status=404: tunnel closes within 5 s with reason exactly 'edge lost tunnel'
  ctrl('status=404');
  const t2 = await openTunnel();
  const closed2 = await waitFor(() => t2.closed !== null, 5000);
  if (!closed2) fail('2', 'tunnel did not close within 5 s');
  else if (t2.closed !== 'edge lost tunnel') fail('2', `close reason: ${t2.closed}`);
  else if (!t2.logs.includes(LOST_LOG)) fail('2', `no pre-close log: ${JSON.stringify(t2.logs)}`);
  else if (!sentBye(t2, 'edge lost tunnel')) fail('2', `no bye frame with reason 'edge lost tunnel': ${JSON.stringify(t2.sent.slice(-3))}`);
  else pass('2');
  if (!t2.closed) t2.tunnel.close();
  await sleep(100);

  // 3) fresh tunnel, mark=0: unreachable after >= 2 hits, stays open 1 s; mark=1 -> ok
  ctrl('mark=0');
  const before3 = hits().length;
  const t3 = await openTunnel();
  await waitFor(() => hits().length - before3 >= 2, 10000);
  const seen3 = hits().length - before3;
  if (seen3 < 2) fail('3', `only ${seen3} probe hits`);
  else if (t3.tunnel.edgeState !== 'unreachable') fail('3', `edgeState after ${seen3} unmarked hits: ${t3.tunnel.edgeState}`);
  else if (!t3.logs.some((l) => l.startsWith('edge unreachable: ') && l.endsWith('(the public URL may not work from this host; tunnel kept)'))) fail('3', `no unreachable log: ${JSON.stringify(t3.logs)}`);
  else {
    await sleep(1000);
    if (t3.closed !== null) fail('3', `tunnel closed while unreachable: ${t3.closed}`);
    else if (t3.tunnel.edgeState !== 'unreachable') fail('3', `edgeState changed while unmarked: ${t3.tunnel.edgeState}`);
    else {
      ctrl('mark=1');
      const ok3 = await waitFor(() => t3.tunnel.edgeState === 'ok', 10000);
      if (!ok3) fail('3', `edgeState never recovered (${t3.tunnel.edgeState})`);
      else if (!t3.logs.includes(`edge reachable: ${t3.tunnel.hostname} routes to this tunnel`)) fail('3', `no recovery log: ${JSON.stringify(t3.logs)}`);
      else pass('3');
    }
  }
  t3.tunnel.close();
  await sleep(100);

  // 5) edgeProbeUrl override + request headers: dial a local recorder instead
  //    of the welcome URL; it must still be a GET of EDGE_HEALTH_PATH with the
  //    protocol headers. Host: fetch forbids overriding it - reported, not asserted.
  const seen5: { method?: string; path?: string; host?: string; accept?: string; cc?: string; ua?: string }[] = [];
  const rec = createServer((req, res) => {
    seen5.push({ method: req.method, path: req.url, host: req.headers.host, accept: req.headers.accept, cc: req.headers['cache-control'], ua: req.headers['user-agent'] });
    res.setHeader('X-Etunnel-Edge', '1');
    res.setHeader('Content-Type', 'application/json');
    res.end('{"ok":true}\n');
  });
  await new Promise<void>((r) => rec.listen(0, '127.0.0.1', () => r()));
  const recPort = (rec.address() as { port: number }).port;
  const t5 = await openTunnel({ edgeProbeUrl: `http://127.0.0.1:${recPort}` });
  const ok5 = await waitFor(() => t5.tunnel.edgeState === 'ok' && seen5.length > 0, 10000);
  const h5 = seen5[0] || {};
  if (!ok5) fail('5', `override never reached ok (${t5.tunnel.edgeState}), hits ${JSON.stringify(seen5)}`);
  else if (h5.method !== 'GET' || h5.path !== EDGE_HEALTH_PATH) fail('5', `request line ${h5.method} ${h5.path}`);
  else if (h5.accept !== 'application/json' || h5.cc !== 'no-store') fail('5', `headers ${JSON.stringify(h5)}`);
  else if (h5.ua !== `etunnel-edge-probe/${VERSION}`) fail('5', `User-Agent ${h5.ua}`);
  else {
    pass('5');
    console.log(`INFO 5: override saw Host=${h5.host} (${h5.host === t5.tunnel.hostname ? 'honoured' : "dropped by this runtime's fetch, as documented"})`);
  }
  t5.tunnel.close();
  await new Promise<void>((r) => rec.close(() => r()));
}

async function down(fail: Fail) {
  // 4) down=1 (listener closes): unreachable, tunnel stays open. The control
  //    file is set before connect so the fresh listener is gone before the
  //    first probe.
  ctrl('down=1');
  await sleep(400);
  const t4 = await openTunnel();
  const un4 = await waitFor(() => t4.tunnel.edgeState === 'unreachable', 10000);
  if (!un4) fail('4', `edgeState never became unreachable (${t4.tunnel.edgeState})`);
  else {
    await sleep(1000);
    if (t4.closed !== null) fail('4', `tunnel closed while the edge is down: ${t4.closed}`);
    else if (!t4.logs.some((l) => l.startsWith('edge unreachable: '))) fail('4', `no unreachable log: ${JSON.stringify(t4.logs)}`);
    else console.log('PASS 4');
  }
  t4.tunnel.close();
}

let fails = 0;
const fail: Fail = (n, why) => { fails++; console.log(`FAIL ${n}: ${why}`); };
try {
  if (PHASE === 'main') await main(fail);
  else if (PHASE === 'down') await down(fail);
  else { console.log(`FAIL: unknown phase ${PHASE}`); process.exit(1); }
} catch (e) {
  fail('runner', `crashed: ${(e as Error)?.stack || e}`);
}

if (fails) { console.log(`ts edge_probe tests (${PHASE}): FAIL (${fails})`); process.exit(1); }
console.log(`ts edge_probe tests (${PHASE}): PASS`);
process.exit(0);
