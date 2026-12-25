# etunnel wire protocol (v1)

One WebSocket connection per tunnel. Negotiated subprotocol: `etunnel-v1`.
The connection carries two kinds of messages:

- **Text messages** — JSON control messages (`{"type": ...}`)
- **Binary messages** — multiplexed stream frames with a fixed 9-byte header

The server is authoritative for hostnames, plans and lifetimes. Either side
may close at any time; the other side treats that as end-of-tunnel.

```mermaid
sequenceDiagram
    autonumber
    participant S as SDK client
    participant E as etunneld
    participant L as local service
    participant V as visitor

    S->>E: WS connect (subprotocol etunnel-v1)
    S->>E: hello {proto, token?, subdomain?, resume?}
    E-->>S: welcome {url, hostname, plan, expiresAt, resumeToken?}

    V->>E: HTTPS request (Host: sub.domain)
    E->>S: req {streamId, method, path, headers}
    E->>S: DATA frames + FIN (request body)
    S->>L: HTTP request
    L-->>S: response
    S->>E: res {streamId, status, headers}
    S->>E: DATA frames + FIN (response body)
    E-->>V: HTTP response

    E->>S: ping (every 30s)
    S->>E: pong
    S->>E: ping (every 30s, M3 client keepalive)
    E->>S: pong
    note over S,E: either side drops the tunnel when no pong and no traffic\narrive for ~150s (NAT blackhole detection)
    E->>S: bye {reason} (on TTL expiry / shutdown)
```

## Binary frame layout (big endian)

```
byte     0        frame kind
uint32   1..4     stream ID
uint32   5..8     payload length N
bytes    9..9+N   payload
```

| Kind | Name | Meaning |
|------|------|---------|
| 0x01 | DATA | a chunk of the stream body (request or response side) |
| 0x02 | FIN  | sender finished writing on this stream |
| 0x03 | RST  | abort the stream (peer gone / error) |

Constraints: N ≤ 32768 (`protocol.MaxPayload`); larger bodies are chunked across
DATA frames. Empty payloads are legal (typical for FIN). One frame per
WebSocket message: bytes trailing the frame inside the same message are a
malformed frame (#322-4), and an unknown kind byte, an oversize length or a
short payload all fail with `protocol.ErrBadFrame`. Client frames MUST be masked per
RFC 6455; server frames are unmasked. (Robustness: the server also accepts
frames delivered with the *text* opcode — it sniffs the first byte: JSON
control messages start with `{`, frames with a kind byte.)

## Control messages

### 1. Handshake

Transport prerequisites: the upgrade negotiates subprotocol `etunnel-v1`, the
first message must be a **text** `hello` within 15 s, and the HTTP upgrade
request must not carry an `Origin` header - browsers always send one, SDK
clients never do, so a handshake with `Origin` is refused with HTTP 403 before
the WebSocket is even accepted (#321: a cross-site page must not be able to
open anonymous tunnels against the visitor's per-IP quota). Browser-side
JavaScript cannot open a tunnel; run the Deno/Node SDK server-side.

Client → server:

```json
{"type":"hello","proto":1,"version":"1.7.40","subdomain":"optional","token":"optional",
 "client":"etunnel-x/1.0","resume":"optional"}
```

- `proto` must be `1`
- `version` is the SDK's own semver (`major.minor.patch`, e.g. `"1.7.40"`).
  Release servers apply the client version policy below: a missing or
  unparseable value is rejected with `client_outdated`, so every SDK must
  send it (the Go SDK sends `sdk.Version`, stamped from `VERSION`).
- `subdomain` requires an API key, not a paid plan: the free tier allows
  `CustomDomains: 1` (config.go), so a free key can claim one static subdomain.
  Tunnels with no key get a random `word-word-<6-char>` name (base32,
  visually-unambiguous alphabet). The quota is per tier; exceeding it is
  rejected with `limit_reached`. An authenticated request must also pass the
  ownership gate: the name has to be in the account's domain list (claimed at
  `/me` first), otherwise `subdomain_plan`.
- `token` is the API key from `/api/register`
- `resume` is the `resumeToken` from a **previous** `welcome`. When valid the
  server hands back the **same subdomain** the client had before the
  disconnect. #292: the token is bound to the identity that received it
  (account, or client IP for anonymous tunnels), resumed sessions keep their
  original TTL (resume never extends lifetime), and requested subdomains
  re-pass the same ownership/quota gates as a fresh `subdomain` request.
  Rejected (tampered/expired/foreign-identity) tokens fall through to the
  normal allocation path, so an old client that never sends it is unaffected.
  This is what makes a reconnect — including after a server restart — keep
  the hostname that was
  already shared with other people.
- `policy` (optional object) declares per-tunnel edge protection. The server
  evaluates it on every visitor request **before** opening a stream:
  - `basicAuth: "user:pass"` — HTTP Basic; wrong/missing credentials get
    `401` + `WWW-Authenticate` at the edge.
  - `allowIPs: ["1.2.3.4", "10.0.0.0/8"]` — source allowlist (plain IPs are
    treated as /32 or /128); outside gets `403`. The visitor IP is the
    socket address. Only when the server runs with
    `--trust-forwarded-for` / `TRUST_FORWARDED_FOR` (deployments behind a
    trusted reverse proxy that overwrites the forwarded headers) is the
    chain `CF-Connecting-IP` → `X-Real-IP` → first `X-Forwarded-For` hop
    honoured; otherwise those headers are attacker-controlled and ignored
    (#140).
  - `webhooks: [{provider, secret}]` with `provider` ∈ `stripe | github |
    gitlab`: requests carrying a known provider signature header are
    verified against the raw body (Stripe `t=…,v1=…` with 5-minute
    tolerance, GitHub `X-Hub-Signature-256`, GitLab `X-Gitlab-Token`);
    mismatch gets `401`, verified requests reach the local service with
    `X-Etunnel-Webhook: verified: <provider>`. Requests without any known
    signature header fall through to the other layers. Any inbound
    `X-Etunnel-*` header is stripped at the edge before policy evaluation, so
    the marker can only originate from a verified signature (issue #187).
  A malformed policy fails the handshake (protocol error). An omitted
  policy is exactly the legacy behavior. Secrets ride the WSS hello and
  live in server memory only — they are never persisted.

Server → client (success):

```json
{"type":"welcome","proto":1,"hostname":"quick-fox-k3f9qz.t.example.com",
 "subdomain":"quick-fox-k3f9qz","url":"https://quick-fox-k3f9qz.t.example.com",
 "expiresAt":1762548000,"plan":"Free","resumeToken":"eyJzdWIiOi..."}
```

`expiresAt` is unix seconds (0/absent = no TTL limit).

`resumeToken` is an **opaque, self-validating** token: the server signs
`subdomain|expiry|owner|sessionExpiry|custom` with HMAC-SHA256 keyed by
`SESSION_SECRET`, so no server-side session state is needed and the token
survives a server restart (client SDKs must treat it as a black box). The
signature binds the token to the identity that received it — the account
behind the tunnel, or the client IP for anonymous tunnels — so a leaked
token cannot be replayed by a different identity (#292). The signed session
expiry caps a chain of resume handshakes: resuming keeps the original TTL
instead of resetting it, and a token never outlives its session. Default
resume window is 30 minutes — enough to cover a restart plus several
backoff rounds. **Operational requirement:** a server that wants
resume-across-restarts must run with a stable `SESSION_SECRET`; without it
the key is generated per process and every token dies with the process (the
reconnect then falls back to a fresh random subdomain). **Migration (#292):**
tokens issued before the identity binding (payload `subdomain|expiry`) fail
verification and the reconnect falls back to a fresh subdomain — clients
holding a static subdomain simply re-request it via `subdomain`; no protocol
version bump needed.

Server → client (failure):

```json
{"type":"error","code":"subdomain_taken","message":"..."}
```

Error codes (complete registry; every SDK surfaces them with the
`etunnel: ` prefix, e.g. `etunnel: server rejected: subdomain_taken: ...`):

| code | meaning | retry |
|---|---|---|
| `bad_message` | malformed control frame (incl. invalid hello.policy) | fix client |
| `proto_version` | client speaks an older/newer protocol than the server | upgrade client |
| `client_outdated` | `hello.version` missing/unparseable, or older than the server's floor (see "Client version policy") | upgrade client (message names the download URL) |
| `unauthorized` | unknown/absent API token, token revoked mid-handshake, or account tier gone | fix token |
| `subdomain_taken` | requested subdomain is in use | pick another / resume |
| `subdomain_plan` | plan grants no static subdomain, or the name is not in the account's domain list | upgrade / claim at `/me` |
| `subdomain_invalid` | subdomain failed shape/reservation rules (`protocol.ValidateSubdomain`: 1-63 chars `[a-z0-9-]`, no edge hyphen, not reserved) | fix name |
| `limit_reached` | account-level concurrent tunnel limit, or the plan's custom-subdomain quota is used up | close one / upgrade |
| `too_many_tunnels` | anonymous per-IP tunnel limit, the per-network-prefix burst guard, or no free random name | auth or retry later |
| `ttl_expired` | tunnel TTL elapsed (normal shutdown) | reconnect |
| `ping_timeout` | heartbeat deadline missed | reconnect (resume token reclaims subdomain) |
| `server_shutdown` | server draining/restarting | reconnect |

Delivery: the server writes the `error` text frame and then closes the
WebSocket with close code **1008** (policy violation) and the error code as the
close reason (`wsErrorClose`). A client sees the `error` first; treat the
close frame as the end of the handshake either way.

Programming note: match on `code`, never on message text. Go exposes
`*etunnel.Error{Code, Message}`; node, deno and ts attach `err.code`; the
remaining SDKs prefix the code in the error string.

SDK-local failures (never sent by the server) carry `sdk_`-prefixed
codes in the same surface, keeping the namespaces disjoint (#160):
`sdk_connect` (dial failed - node also exposes the OS errno in the
message text), `sdk_timeout` (socket open, no welcome within 15s),
`sdk_parse` (undecodable welcome frame). Go equivalents are the
sentinel errors `ErrConnect`, `ErrWelcomeTimeout`, `ErrParseWelcome`
(`errors.Is`).

### Client version policy (`hello.version`)

A release server knows its own semver (`server.Version`, injected with
`-ldflags "-X github.com/topcheer/etunnel/server.Version=<VERSION>"`) and
gates `hello.version` with `-client-version-lag N` (default 10, `-1` disables).
With S = server and C = client (`major.minor.patch`, a missing patch is 0):

| case | result |
|---|---|
| C missing / unparseable | reject |
| C.major != S.major | reject unless C.major > S.major |
| same major, C.minor != S.minor | reject unless C.minor > S.minor |
| same major.minor, S.patch - C.patch > N | reject |
| anything else (same, newer, within N patches) | allow |

The **floor** is the oldest admitted SDK: same major.minor, patch
`max(S.patch - N, 0)` (server 1.7.40 with N=5 -> floor 1.7.35). A rejection is
an `error` frame with code `client_outdated`, close 1008, and one of

```
etunnel client did not report a valid version; this server runs <sv> and requires SDK >= <floor>. Upgrade: <url>
etunnel client <cv> is too old; this server runs <sv> and requires SDK >= <floor>. Upgrade: <url>
```

(`<url>` is `-client-download-url`, default `https://etun.uk`.) A
server built **without** the ldflags injection reports `server.Version =
"dev"`, which is not a semver: the policy switches itself off (one warning
line at startup), so dev builds and tests never reject anyone. Deployment
rule: enable the gate only after an SDK that sends `version` has shipped,
otherwise every older SDK is refused (see `deploy/RUNBOOK.md`).

### 2. Request forwarding (server → client)

When a visitor hits `https://<sub>.<domain>/path`, the server opens a stream
(odd stream IDs are server-originated) and sends:

```json
{"type":"req","streamId":1,"method":"POST","path":"/api/echo?x=1",
 "headers":{"Content-Type":["application/json"],"X-Forwarded-For":["203.0.113.9"], ...}}
```

followed by `DATA` frames carrying the request body and a `FIN` when the body
is complete (upgrade requests carry no body and get no FIN — the stream then
stays a bidirectional pipe, see §5).

Hop-by-hop headers (`Connection`, `Transfer-Encoding`, `Keep-Alive`, `Te`,
`Trailer`, `Proxy-*`) are stripped by the server — **except on upgrade
requests** (those carrying `Connection: Upgrade` / an `Upgrade` header),
where `Connection` and `Upgrade` are forwarded verbatim and `Sec-WebSocket-*`
headers pass through, so a 101 response turns the stream into a raw
bidirectional pipe (§5).

`etunneld` is the edge, so it **rewrites** rather than extends the forwarding
headers: any client-supplied `X-Forwarded-For`, `X-Forwarded-Host` or
`X-Real-Ip` is discarded and replaced with the observed peer address
(`X-Forwarded-For`), the public `Host` (`X-Forwarded-Host`) and the same peer
IP (`X-Real-Ip`), alongside `X-Forwarded-Proto`. `X-Forwarded-Host` is the
authoritative public host in every SDK. SDKs whose HTTP client allows a
`Host` override replay it as the request `Host` the local service sees (Go,
Python, Ruby, PHP, Perl, Rust, C, C++, Lua, Swift, Dart, C#, Android, Elixir);
`fetch`- and `java.net.http`-based SDKs cannot override `Host` (Node,
TypeScript, Deno, Java, Kotlin, Scala, Clojure; HarmonyOS undocumented), so
there the local service sees its own address as `Host` and apps must read
`X-Forwarded-Host` for absolute URLs and same-origin checks.

The client executes the request against the local service and answers:

```json
{"type":"res","streamId":1,"status":200,
 "headers":{"Content-Type":["application/json"]}}
```

followed by `DATA` frames with the response body and `FIN` at the end.

**The `res` body on the wire is always the identity entity body** (#286).
`DATA` payloads carry exactly the bytes the visitor should decode against
the declared headers - transfer codings never cross the tunnel.
`Transfer-Encoding` is hop-by-hop and never forwarded; `Content-Length` is
forwarded only when the local service declared it for the same entity. When
neither is present the server's own outbound hop re-frames the stream
(Go chunked-encodes HTTP/1.1; HTTP/2 frames are implicit), so any framing
bytes inside `DATA` reach the visitor as *undeclared* frames - gzip payloads
then fail gunzip with browser content-decode errors (the framed bytes end up
in front of the gzip stream, invisible behind the h2/CDN outer hop).

Every SDK replay stack must therefore obtain the response body through an
HTTP client that has already removed the transport framing (framing-aware
clients such as net/http / OkHttp / fetch / URLSession do this by
construction) or use `Connection: close` semantics so the local service
never chunks in the first place - and must not forward `Transfer-Encoding`
or a stale `Content-Length` in `res` headers. A replay stack that copies the
local response bytes verbatim (raw socket, no de-chunking) violates this
contract; the server detects the signature (framed bytes under headers that
declare no framing) and logs it, but relays bytes untouched. SDK test suites
pin the invariant with a gzip+chunked local fixture and assert the `DATA`
bytes equal the pure gzip stream.

Timeouts: the server waits ~30s for `res` (then answers the visitor with 504);
if the tunnel dies mid-exchange the visitor gets 502. A stream that stops
making progress is reset on its own (`RST`) instead of stalling the whole
tunnel.

```mermaid
stateDiagram-v2
    [*] --> Open: req
    Open --> Open: DATA (body chunks)
    Open --> HalfClosed: FIN (request body complete)
    HalfClosed --> Open: res + DATA
    Open --> HalfClosedResp: res + DATA
    HalfClosedResp --> Closed: FIN
    HalfClosed --> Closed: FIN
    Open --> Aborted: RST
    HalfClosed --> Aborted: RST
    Aborted --> [*]
    Closed --> [*]
```

#### Client-side multi-target routing (SDK option, protocol unchanged)

The server always routes by hostname to exactly one tunnel session. An SDK
may additionally expose several local services under that one hostname by
dispatching on `Req.Path` after the frame arrives (Go SDK: `Options.Routes`
of `{PathPrefix, Addr, StripPrefix}`; single-`LocalAddr` tunnels behave
exactly as before). Semantics every implementation must share:

- Longest prefix wins; matching is on segment boundaries (`/api` never
  matches `/apiv2`); a `/` route is the catch-all fallback.
- `StripPrefix` removes only the matched path part - the query string is
  carried over byte-for-byte; an exact-prefix hit bottoms out at `/`;
  stripping a `/` prefix is a no-op.
- No matching route (only possible when no `/` fallback is configured):
  the SDK answers `404` locally instead of dialing anything.

```json
{"type":"req","streamId":1,"method":"GET","path":"/api/v1/items?page=2"}
```

with routes `/api=127.0.0.1:8080,strip` and `/=:3000` dials `127.0.0.1:8080`
with path `/v1/items?page=2`; `/docs/x` matches `/` and dials `:3000` with
`/docs/x` unchanged.

### 3. Heartbeat

Either side may send `{"type":"ping","ts":<unix>}`; the peer answers
`{"type":"pong","ts":<same ts>}`. The server pings every 30s and closes the
tunnel (`ping_timeout`) if neither pongs nor traffic are seen for ~150s.

### 4. Teardown

Either side sends `{"type":"bye","reason":"ttl_expired"}` best-effort before
closing the socket. Notable reasons: `ttl_expired`, `ping_timeout`,
`server_shutdown`, `client closed`, `read closed`, `read limit exceeded`
(M2: node/TS/deno/python clients send this bye before dropping the socket
when a single WS message exceeds the 128 KiB read limit).

Reasons a server ends a tunnel proactively:

| Reason | Trigger |
|---|---|
| `ttl_expired` | plan lifetime elapsed (150m free / 72h starter / 30d pro) |
| `ping_timeout` | no pong/activity within the liveness window |
| `server_shutdown` | server draining (`Close` on every session during shutdown) |
| `kicked by admin` | Telegram `/kick <subdomain>`, account deletion / entitlement rollback |

Client-initiated `bye` reasons seen from the reference SDKs: `client closed`
(CLI exit), `app exiting` (embedding app), `read closed`, `write failed`,
`ping timeout`, `malformed control frame`, `server error: <message>`,
`edge lost tunnel` (see 3a).

### 3a. Edge liveness probe (HTTP, outside the WebSocket)

`ping`/`pong` only proves the control socket is alive. The public hostname
can stop routing while the socket stays up (edge peer lost the session,
load balancer landed elsewhere, a middlebox rewrote `Host`). Every SDK
therefore probes its own URL periodically:

```
GET https://<hostname>/.well-known/etunnel-health
```

The edge answers itself and never forwards the path to the tunnel (a local
app cannot forge it, the probe costs the tunnel no stream):

| Answer | Meaning | SDK behaviour |
|---|---|---|
| `200` + `X-Etunnel-Edge: 1` | the edge knows this tunnel | edge state = ok |
| `404` + `X-Etunnel-Edge: 1` | the edge does **not** know this tunnel | after 2 consecutive answers close the tunnel with `bye` reason `edge lost tunnel` so a reconnecting client re-lands it (resume token keeps the subdomain) |
| anything else (error, timeout, no marker header) | the probe did not reach an etunnel edge from the SDK host (DNS, offline, captive portal, transparent proxy) | edge state = unreachable; log it, keep the tunnel - visitors may still be fine |

Cadence: first probe ~3s after `welcome`, then every 60s; request timeout
10s. State transitions are logged once each (`edge unreachable: ...`, `edge
reachable again`).

### 5. WebSocket pass-through (101 upgrade)

If the local service answers `101 Switching Protocols`, the client reports
`{"type":"res","streamId":N,"status":101,"headers":{...Sec-WebSocket-*...}}`
and the stream becomes a raw bidirectional byte pipe: subsequent `DATA`
frames in both directions are the upgraded-protocol bytes. The server hijacks
the visitor connection and relays raw bytes. `FIN` from either side half
closes, `RST` aborts. (Supported by the Go SDK; buffer-based SDKs skip
upgrade forwarding.)

## Bandwidth & limits

- Free: 1 Mbps token bucket applied to the tunnel's combined proxy traffic
  (both directions); request streams are additionally bounded per tunnel
  (default 256 concurrent).
- Paid: 10 Mbps. Excess traffic waits (smooth shaping), it is not dropped.

### Wire limits every SDK must honour

| Limit | Value | Behaviour on violation |
|---|---|---|
| Control message size (text frame) | 64 KiB | Server reads with a 64 KiB bound; an oversize control frame closes the tunnel with close code 1009 and reason "control message too large (limit 64 KiB)". Keep control frames under the bound. |
| WebSocket read limit | 128 KiB | `SetReadLimit` on both sides; a larger frame fails the connection. |
| Hello timeout | 15 s | The server closes the connection if the first `hello` has not arrived. |
| Concurrent streams | 256 per tunnel | Server side (`-max-streams`, default 256): the visitor gets HTTP 429 and no `req` is ever sent. Client side (Go SDK `maxClientStreams`, 256): the client answers the `req` with an RST **frame** for that stream id (not a control message), so the server can distinguish "refused" from "still opening" and must not retry it. A conforming server never exceeds its own limit, so the client-side RST only fires against a buggy or hostile server. |
| Unknown control `type` | ignore | Both ends ignore unknown control types and unknown error codes (SDK clients always did; the server's read loop lands them in an ignore branch). Malformed *known* types remain fatal. |
| `welcome.proto` / `hello.proto` | `1` | The server requires `hello.proto == 1` exactly - any other value, including an omitted field (JSON zero), is `proto_version`. The Go SDK client rejects only a *strictly newer* `welcome.proto` (`ErrUnsupportedProto`) and accepts `0` as v1; the server always sends `1`. |
