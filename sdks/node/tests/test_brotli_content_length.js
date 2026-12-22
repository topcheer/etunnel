// Regression (#286, node): undici decompresses a brotli entity but still
// exposes Content-Encoding. The SDK must either restore the coding or drop the
// declaration; it must never replay a stale Content-Length. The old
// bodyIsPlain('br') branch was inverted, so plain bytes kept "Content-Encoding:
// br" and the browser failed to decode the page.
//
// Run: node tests/test_brotli_content_length.js
const http = require('node:http');
const zlib = require('node:zlib');
const assert = require('node:assert');
const { connect } = require('../etunnel.js');

const original = Buffer.from('etunnel brotli identity-body payload - '.repeat(200));
const br = zlib.brotliCompressSync(original);
const WELCOME = JSON.stringify({ type: 'welcome', url: 'https://x.t.test', plan: 'free' });

const local = http.createServer((req, res) => {
  res.writeHead(200, {
    'Content-Encoding': 'br',
    'Content-Type': 'text/plain; charset=utf-8',
    'Content-Length': String(br.length), // deliberately stale after decode/re-encode
  });
  res.end(br);
});

class FakeWS {
  constructor() {
    this.sent = [];
    queueMicrotask(() => this.onopen && this.onopen());
  }
  send(d) {
    const buf = typeof d === 'string' ? d : Buffer.from(d);
    this.sent.push(buf);
    if (typeof buf === 'string' && buf.includes('"hello"')) {
      queueMicrotask(() => this.onmessage && this.onmessage({ data: WELCOME }));
    }
    return true;
  }
  close() { if (this.onclose) this.onclose(); return true; }
}

function fail(msg) {
  console.log('FAIL: ' + msg);
  local.close();
  process.exit(1);
}

(async () => {
  await new Promise((ok) => local.listen(0, '127.0.0.1', ok));
  const port = local.address().port;
  let ws;
  const tun = await connect('ws://injected.invalid/tunnel', port, {
    wsFactory: () => (ws = new FakeWS()),
    edgeProbeInterval: -1,
  });
  const pump = (data) => ws.onmessage && ws.onmessage({ data });
  pump(JSON.stringify({ type: 'req', streamId: 1, method: 'GET', path: '/', headers: { 'Accept-Encoding': ['br'] } }));
  const fin = Buffer.alloc(9);
  fin[0] = 0x02;
  fin.writeUInt32BE(1, 1);
  pump(fin.buffer.slice(fin.byteOffset, fin.byteOffset + fin.byteLength));
  await new Promise((ok) => setTimeout(ok, 300));

  const resMsg = ws.sent.find((m) => typeof m === 'string' && m.includes('"type":"res"'));
  if (!resMsg) fail('no res sent');
  const res = JSON.parse(resMsg);
  const hdrs = Object.fromEntries(Object.entries(res.headers || {}).map(([k, v]) => [k.toLowerCase(), v]));
  if (!hdrs['content-encoding'] || hdrs['content-encoding'][0] !== 'br') {
    fail('Content-Encoding br lost: ' + JSON.stringify(res.headers));
  }
  if ('content-length' in hdrs) fail('stale Content-Length crossed the wire: ' + JSON.stringify(hdrs['content-length']));

  const dataFrames = ws.sent.filter((m) => Buffer.isBuffer(m) && m.length >= 9 && m[0] === 0x01 && m.readUInt32BE(1) === 1);
  const body = Buffer.concat(dataFrames.map((f) => f.subarray(9, 9 + f.readUInt32BE(5))));
  let decoded;
  try {
    decoded = zlib.brotliDecompressSync(body);
  } catch (e) {
    fail('wire body is not valid brotli although Content-Encoding: br was kept');
  }
  if (!decoded.equals(original)) fail(`decoded body mismatch (${decoded.length} vs ${original.length} bytes)`);

  const finSent = ws.sent.some((m) => Buffer.isBuffer(m) && m.length === 9 && m[0] === 0x02 && m.readUInt32BE(1) === 1);
  if (!finSent) fail('no FIN after body');

  console.log(`PASS: brotli replay is decodable, stale Content-Length stripped (${body.length}B br)`);
  local.close();
  tun.close('test done');
  process.exit(0);
})().catch((e) => fail(e && e.stack ? e.stack : String(e)));
