// Regression (#286, TS): undici decodes brotli but keeps Content-Encoding;
// the SDK must restore the coding (or drop the declaration) and must never
// replay a stale Content-Length.
//
// Run: node --experimental-strip-types tests/test_brotli_content_length.ts
process.argv[1] = ""; // keep the module import from starting the CLI supervisor
export {};
const { connect } = await import("../etunnel.ts");
const zlib = (await import("node:zlib")).default;
const http = (await import("node:http")).default;

const original = Buffer.from("etunnel brotli identity-body payload - ".repeat(200));
const br = zlib.brotliCompressSync(original);
const WELCOME = JSON.stringify({ type: "welcome", url: "https://x.t.test", plan: "free" });

const local = http.createServer((req: any, res: any) => {
  res.writeHead(200, {
    "Content-Encoding": "br",
    "Content-Type": "text/plain; charset=utf-8",
    "Content-Length": String(br.length), // deliberately stale after decode/re-encode
  });
  res.end(br);
});

class FakeWS {
  binaryType = "arraybuffer";
  sent: Array<string | Buffer> = [];
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: string | ArrayBuffer }) => void) | null = null;
  onerror: ((e: any) => void) | null = null;
  onclose: (() => void) | null = null;
  constructor() {
    queueMicrotask(() => this.onopen?.());
  }
  send(d: string | Uint8Array): boolean {
    const buf = typeof d === "string" ? d : Buffer.from(d);
    this.sent.push(buf);
    if (typeof buf === "string" && buf.includes('"hello"')) {
      queueMicrotask(() => this.onmessage?.({ data: WELCOME }));
    }
    return true;
  }
  close() { this.onclose?.(); return true; }
}

function fail(msg: string): never {
  console.log("FAIL: " + msg);
  local.close();
  process.exit(1);
}

await new Promise<void>((ok) => local.listen(0, "127.0.0.1", ok));
const port = (local.address() as any).port;
let ws: FakeWS;
const tun = await connect("ws://injected.invalid/tunnel", port, {
  wsFactory: () => (ws = new FakeWS()) as any,
  edgeProbeInterval: -1,
});
const pump = (data: string | ArrayBuffer) => ws.onmessage?.({ data });
pump(JSON.stringify({ type: "req", streamId: 1, method: "GET", path: "/", headers: { "Accept-Encoding": ["br"] } }));
const fin = Buffer.alloc(9);
fin[0] = 0x02;
fin.writeUInt32BE(1, 1);
pump(fin.buffer.slice(fin.byteOffset, fin.byteOffset + fin.byteLength));
await new Promise((ok) => setTimeout(ok, 300));

const resMsg = ws.sent.find((m) => typeof m === "string" && m.includes('"type":"res"'));
if (!resMsg) fail("no res sent");
const res = JSON.parse(resMsg as string);
const hdrs = Object.fromEntries(Object.entries(res.headers || {}).map(([k, v]: [string, any]) => [k.toLowerCase(), v]));
if (hdrs["content-encoding"]?.[0] !== "br") fail("Content-Encoding br lost: " + JSON.stringify(res.headers));
if ("content-length" in hdrs) fail("stale Content-Length crossed the wire");

const frames = (ws.sent as Buffer[]).filter((m) => Buffer.isBuffer(m) && m.length >= 9 && m[0] === 0x01 && m.readUInt32BE(1) === 1);
const body = Buffer.concat(frames.map((f) => f.subarray(9, 9 + f.readUInt32BE(5))));
let decoded: Buffer;
try {
  decoded = zlib.brotliDecompressSync(body);
} catch {
  fail("wire body is not valid brotli although Content-Encoding: br was kept");
}
if (!decoded.equals(original)) fail(`decoded body mismatch (${decoded.length} vs ${original.length} bytes)`);

console.log(`PASS: TS brotli replay is decodable, stale Content-Length stripped (${body.length}B br)`);
local.close();
tun.close("test done");
process.exit(0);
