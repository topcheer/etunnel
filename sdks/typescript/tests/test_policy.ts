// policy is a JSON-object string; it must reach hello as an object (not a
// quoted string) and a non-object must fail before the handshake.
// Run: node --experimental-strip-types tests/test_policy.ts
process.argv[1] = ""; // keep the module import from starting the CLI supervisor
export {};
const { connect } = await import("../etunnel.ts");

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
      queueMicrotask(() => this.onmessage?.({ data: JSON.stringify({ type: "welcome", proto: 1, url: "https://f", hostname: "f", subdomain: "f" }) }));
    }
    return true;
  }
  close() { this.onclose?.(); return true; }
}

let fails = 0;
const ck = (name: string, got: unknown, want: unknown) => {
  if (got !== want) { fails++; console.log(`FAIL ${name}: got ${JSON.stringify(got)} want ${JSON.stringify(want)}`); }
};

let ws: FakeWS;
const tun = await connect("wss://fake/tunnel", 3000, {
  wsFactory: () => (ws = new FakeWS()) as any,
  edgeProbeInterval: -1,
  policy: '{"basicAuth":"u:p"}',
});
const hello = JSON.parse(ws!.sent[0] as string);
ck("policy.straw", typeof hello.policy, "object");
ck("policy.basicAuth", hello.policy?.basicAuth, "u:p");
tun.close("test done");

// A non-object policy is rejected instead of being sent as a string.
try {
  await connect("wss://fake/tunnel", 3000, {
    wsFactory: () => new FakeWS() as any,
    edgeProbeInterval: -1,
    policy: "[1,2]",
  });
  fails++; console.log("FAIL: array policy accepted");
} catch (e) {
  ck("array policy rejected", (e as Error).message.includes("policy must be a JSON object"), true);
}

if (fails) { console.log(`FAIL: TS policy tests (${fails})`); process.exit(1); }
console.log("PASS: TS policy serialization");
process.exit(0);
