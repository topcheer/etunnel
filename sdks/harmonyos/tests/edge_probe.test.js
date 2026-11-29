'use strict';
// Edge liveness probe tests (PROTOCOL.md "3a. Edge liveness probe",
// sdks/testtools/EDGE_PROBE.md cases 1-4) for the HarmonyOS SDK under Node.
// tests/edge_probe.sh compiles the real Etunnel.ets (tsc, like run.sh) and
// points SDK_JS at it; the fixture is the shared fake edge started by
// sdks/testtools/edge-common.sh (EDGE_WS / EDGE_URL / EDGE_CTRL / EDGE_HITS).
// The fixture's welcome url points at its fake edge, so no override is
// needed. console.warn - the SDK's log channel for the probe - is captured.
const assert = require('node:assert/strict');
const fs = require('node:fs');

const sdk = require(process.env.SDK_JS);
const EDGE_WS = process.env.EDGE_WS;
const EDGE_CTRL = process.env.EDGE_CTRL;
const EDGE_HITS = process.env.EDGE_HITS;
const EDGE_URL = process.env.EDGE_URL;
assert.ok(EDGE_WS && EDGE_CTRL && EDGE_HITS && EDGE_URL,
  'EDGE_WS/EDGE_URL/EDGE_CTRL/EDGE_HITS must come from sdks/testtools/edge-common.sh');

// production cadence is 60s (first probe 3s); the test shortens it
const INTERVAL = 200;
const HOSTNAME = 'fake.t.test'; // the fixture's welcome.hostname

const sleep = (ms) => new Promise((res) => setTimeout(res, ms));
const ctrl = (s) => fs.writeFileSync(EDGE_CTRL, s ? s + '\n' : '');
const hits = () => fs.readFileSync(EDGE_HITS, 'utf8').split('\n').filter((l) => l.trim().length > 0).length;

async function waitFor(ms, cond, what) {
  const deadline = Date.now() + ms;
  while (Date.now() < deadline) {
    if (cond()) return;
    await sleep(25);
  }
  throw new Error('timeout after ' + ms + 'ms waiting for ' + what);
}

const warns = [];
const origWarn = console.warn;
console.warn = (...args) => warns.push(args.join(' '));

async function open(opts) {
  const closed = [];
  const t = await sdk.connect(EDGE_WS, '3000', Object.assign({ edgeProbeInterval: INTERVAL }, opts, {
    onClose: (reason) => closed.push(reason)
  }));
  return { t, closed };
}

async function case1() {
  ctrl('');
  warns.length = 0;
  const { t, closed } = await open();
  await waitFor(5000, () => t.edgeState() === 'ok', 'edgeState ok');
  assert.ok(hits() >= 1, 'edge_hits >= 1, got ' + hits());
  assert.deepEqual(closed, [], 'tunnel must stay open');
  assert.equal(t.edgeState(), 'ok');
  assert.ok(warns.some((l) => l.includes('edge reachable: ' + HOSTNAME + ' routes to this tunnel')), warns.join('\n'));
  t.close('done');
  console.log('PASS: edge probe case 1: marked 200 -> edgeState=ok, tunnel open, edge_hits=' + hits());
}

async function case2() {
  ctrl('');
  warns.length = 0;
  const { t, closed } = await open();
  await waitFor(5000, () => t.edgeState() === 'ok', 'edgeState ok');
  ctrl('status=404');
  await waitFor(5000, () => closed.length > 0, 'tunnel close');
  assert.equal(closed[0], 'edge lost tunnel');
  assert.ok(warns.some((l) => l.includes(
    'edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it')), warns.join('\n'));
  console.log("PASS: edge probe case 2: marked 404 x2 -> tunnel closed with reason 'edge lost tunnel'");
}

async function case3() {
  ctrl('mark=0');
  warns.length = 0;
  const { t, closed } = await open();
  try {
    await waitFor(7000, () => t.edgeState() === 'unreachable' && hits() >= 2, 'edgeState unreachable after >= 2 hits');
    await sleep(1000); // the tunnel must be kept while the edge is unreachable
    assert.deepEqual(closed, [], 'tunnel must stay open');
    assert.ok(warns.some((l) => l.includes('edge unreachable: ') &&
      l.includes('(the public URL may not work from this host; tunnel kept)')), warns.join('\n'));
    ctrl('mark=1');
    await waitFor(5000, () => t.edgeState() === 'ok', 'edgeState ok again');
    assert.ok(warns.some((l) => l.includes('edge reachable: ' + HOSTNAME + ' routes to this tunnel')), warns.join('\n'));
    console.log('PASS: edge probe case 3: unmarked answer -> unreachable (tunnel kept), mark=1 -> ok again');
  } finally {
    t.close('done');
  }
}

async function case4() {
  // the stub opens a fresh connection per request (the SDK destroys every
  // client), so the fixture closing its listener = connection refused
  ctrl('down=1');
  await sleep(400); // the fixture closes the edge listener within 100ms of seeing down=1
  warns.length = 0;
  const { t, closed } = await open();
  try {
    await waitFor(8000, () => t.edgeState() === 'unreachable', 'edgeState unreachable');
    await sleep(1000);
    assert.deepEqual(closed, [], 'tunnel must stay open');
    assert.ok(warns.some((l) => l.includes('edge unreachable: ')), warns.join('\n'));
    console.log('PASS: edge probe case 4: edge down (listener closed) -> unreachable, tunnel kept');
  } finally {
    t.close('done');
  }
}

(async () => {
  // watchdog: a stalled tunnel must not hang the harness
  const timer = setTimeout(() => {
    console.error('FAIL: edge probe tests did not finish within 90s');
    process.exit(1);
  }, 90000);
  await case1();
  await case2();
  await case3();
  await case4();
  clearTimeout(timer);
  console.warn = origWarn;
  process.exit(0);
})().catch((e) => {
  console.error('FAIL: ' + (e && e.stack ? e.stack : e) + '\nconsole.warn seen:\n  ' + warns.join('\n  '));
  process.exit(1);
});
