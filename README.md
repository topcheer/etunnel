# etunnel

<img src="assets/logo.svg" alt="etunnel" width="360">

[![npm](https://img.shields.io/npm/v/@easytunnel/et-sdk?label=npm%20%40easytunnel%2Fet-sdk)](https://www.npmjs.com/package/@easytunnel/et-sdk)
[![crates.io](https://img.shields.io/crates/v/etunnel?label=crates.io%20etunnel)](https://crates.io/crates/etunnel)
[![PyPI](https://img.shields.io/pypi/v/etunnel?label=PyPI%20etunnel)](https://pypi.org/project/etunnel/)
[![RubyGems](https://img.shields.io/gem/v/etunnel?label=RubyGems%20etunnel)](https://rubygems.org/gems/etunnel)
[![NuGet](https://img.shields.io/nuget/v/etunnel?label=NuGet%20etunnel)](https://www.nuget.org/packages/etunnel)
[![Hex](https://img.shields.io/hexpm/v/etunnel?label=Hex%20etunnel)](https://hex.pm/packages/etunnel)
[![LuaRocks](https://img.shields.io/badge/LuaRocks-ggcode.etunnel-8b4bb8?logo=lua)](https://luarocks.org/modules/topcheer/ggcode.etunnel)
[![pub.dev](https://img.shields.io/pub/v/etunnel?label=pub.dev%20etunnel)](https://pub.dev/packages/etunnel)
[![C/C++ · GitHub Releases](https://img.shields.io/github/v/release/topcheer/etunnel?label=C%2FC%2B%2B%20%C2%B7%20GitHub%20Releases)](https://github.com/topcheer/etunnel/releases)
[![Packagist](https://img.shields.io/packagist/v/ggcode/etunnel)](https://packagist.org/packages/ggcode/etunnel)
[![Clojars](https://img.shields.io/badge/Clojars-dev.ggcode%2Fetunnel--clj-5881d8?logo=clojure)](https://clojars.org/dev.ggcode/etunnel-clj)
[![JSR](https://img.shields.io/badge/JSR-@ggcode%2Fetunnel-f7df1e?logo=deno)](https://jsr.io/@ggcode/etunnel)
[![Go](https://img.shields.io/github/go-mod/go-version/topcheer/etunnel?label=Go%20module)](https://pkg.go.dev/github.com/topcheer/etunnel)
[![Maven Central](https://img.shields.io/maven-central/v/dev.ggcode/etunnel?label=Maven%20Central)](https://central.sonatype.com/artifact/dev.ggcode/etunnel)
[![tests](https://img.shields.io/badge/tests-go%20test%20--race-brightgreen)](integration_test.go)

**Your localhost, on the internet.** etunnel gives a service running on your
machine a public HTTPS URL by opening one outbound WebSocket - no inbound port,
no router configuration, no firewall rule, no signup.

- **Instant TLS** - the server holds a wildcard certificate, so every tunnel is
  `https://` from the first request. Webhooks, OAuth callbacks and payment IPNs
  work on the first try.
- **Anonymous by default** - a random subdomain, 150-minute lifetime, 1 Mbps, no
  account. A paid API key adds custom subdomains, longer lifetimes and 10 Mbps.
- **22 SDKs, one protocol** - embed the tunnel in your own process (Go, Node,
  TypeScript, Deno, Python, Java, Kotlin, Scala, C#, Rust, Swift, Dart, Ruby,
  PHP, Perl, Lua, Clojure, Elixir, C, C++, plus an Android AAR and a
  HarmonyOS ArkTS package). The Swift SDK ships as a SwiftPM package for
  **iOS 16+ / macOS 13+** apps (visionOS and Mac Catalyst are not tested).
- **Reconnect keeps your URL** - every SDK reconnects with backoff and replays
  a signed `resumeToken`, so a hostname already shared with other people
  survives a dropped connection or a server restart.
- **Edge protection** - an optional per-tunnel `policy` in the handshake adds
  HTTP Basic auth, a visitor IP allowlist and webhook signature verification
  (Stripe / GitHub / GitLab) at the server, before a request reaches you.
- **Self-hostable** - the server is a single Go binary with ACME built in.
- **WebSocket pass-through** - the Go SDK relays 101 upgrades as a raw byte
  pipe, so realtime apps work through the tunnel too.

Live deployment: `wss://t.etun.uk/tunnel`, tunnels at
`https://<name>.t.etun.uk`. Point any client at your own server with
`-server` / `ETUNNEL_SERVER` / the first `connect()` argument.

## How it works

```mermaid
flowchart LR
  V["visitor<br/>https://quiet-frog-k3f9qz.t.etun.uk"] -->|HTTPS 443| E["etunneld<br/>wildcard TLS<br/>plan limits"]
  E -->|"wss /tunnel<br/>one multiplexed socket"| C["SDK client<br/>inside your process"]
  C -->|HTTP/1.1| A["localhost:3000<br/>your service"]
  E -.->|"101 upgrade<br/>raw byte pipe"| A
```

```mermaid
sequenceDiagram
    autonumber
    participant App as Your app
    participant SDK as SDK client
    participant Edge as etunneld
    participant Local as localhost:3000
    participant V as Visitor

    App->>SDK: connect(server, 3000)
    SDK->>Edge: wss /tunnel (subprotocol etunnel-v1) + hello
    Edge-->>SDK: welcome {url, hostname, plan, expiresAt, resumeToken}
    SDK-->>App: public URL

    V->>Edge: GET /webhook (Host: quiet-frog-k3f9qz.t.etun.uk)
    Edge->>SDK: {type: req, streamId: 1} + body frames
    SDK->>Local: GET /webhook
    Local-->>SDK: 200 OK + body
    SDK->>Edge: data frames + fin
    Edge-->>V: 200 OK
```

Nothing is stored: the server just matches the `Host` header to a live session,
allocates a stream id and relays frames. When the client disconnects (or the
plan TTL expires) the subdomain is released immediately.

## Quickstart

### CLI - one command, any SDK

```sh
npx @easytunnel/et-sdk 3000            # needs npm @easytunnel/et-sdk >= 1.7.36
#   TUNNEL_URL: https://quiet-frog-k3f9qz.t.etun.uk
```

npm `@easytunnel/et-sdk` 1.7.35 (and every 1.7.x before it) crashes at load with
`Cannot find module './route'` (the tarball whitelist missed a file); until the
fixed release is out, run the same CLI from a checkout:
`node sdks/node/etunnel.js 3000`.

Every SDK's file is also a runnable CLI: `etunnel 3000` (Go), `python -m etunnel 3000`,
`dotnet run Etunnel.cs 3000`, `swift run etunnel-cli 3000`, `php etunnel.php 3000`,
`deno run --allow-net --allow-env etunnel.ts 3000`. Each package README lists its
own. They all print `TUNNEL_URL: <url>` - except the Go CLI, which prints the
URL on its own line (`  https://<sub>.<domain>  ->  http://127.0.0.1:3000`).

Several local services under ONE hostname (SPA prod-bundle shape, no
CORS, no second tunnel):

```sh
etunnel -route /api=127.0.0.1:8080,strip -route /=3000   # Go & Rust CLIs
```

Longest prefix wins, segment boundaries, `strip` keeps the query string,
no-match answers 404 — identical semantics in every SDK (see PROTOCOL.md
"Client-side multi-target routing"; runnable demo: `examples/basic/multi`).

### Embedded - the tunnel lives inside your process

Go:

```go
tunnel, err := etunnel.Connect(ctx, etunnel.Options{
    Server:    "wss://t.etun.uk/tunnel",
    LocalAddr: "127.0.0.1:3000",
    // Token: "et_...", Subdomain: "myapp",   // paid plan
})
if err != nil {
    return err
}
defer tunnel.Close("app exiting")
log.Printf("public URL: %s", tunnel.URL())
```

Node (ESM - save as `app.mjs`, or set `"type": "module"`; Node >= 22):

```js
import { connect } from '@easytunnel/et-sdk';

const tunnel = await connect('wss://t.etun.uk/tunnel', 3000);
console.log(tunnel.url);
```

CommonJS works too - `const { connect } = require('@easytunnel/et-sdk');` - but
then the `await` has to sit inside an `async` function (Node refuses a file
that mixes `require` with top-level `await`).

Python:

```python
from etunnel import connect

tunnel = connect("wss://t.etun.uk/tunnel", 3000)
print(tunnel["url"])
```

PHP:

```php
$tunnel = Etunnel::connect('wss://t.etun.uk/tunnel', 3000);
echo $tunnel->url;
```

Known defect in the published Python package: PyPI `etunnel` 1.7.35 sends a
browser `Origin` header and is refused (HTTP 403) by servers that enforce the
SDK-only handshake; a fix is pending.

Every snippet is published on the landing page of the deployment
(<https://t.etun.uk>), one tab per language, always in sync with the SDKs.

### All 22 SDKs

| Language | Install | Embed | Docs |
|---|---|---|---|
| Go | `go get github.com/topcheer/etunnel/sdk` | `etunnel.Connect(ctx, Options{...})` | [sdk/](sdk/README.md) |
| Node.js | `npm install @easytunnel/et-sdk` | `connect(server, 3000)` | [sdks/node](sdks/node/README.md) |
| TypeScript | single file `etunnel.ts` (`etunnel-ts` is not on npm) | `connect(server, 3000)` | [sdks/typescript](sdks/typescript/README.md) |
| Deno | `deno add jsr:@ggcode/etunnel` | `connect(server, 3000)` | [sdks/deno](sdks/deno/README.md) |
| Python | `pip install etunnel` | `connect(server, 3000)` | [sdks/python](sdks/python/README.md) |
| Java | `dev.ggcode:etunnel` (Maven Central) | `Etunnel.connect(server, 3000, null)` | [sdks/java](sdks/java/README.md) |
| Kotlin | single file `Etunnel.kt` | `Etunnel.connect(server, 3000)` | [sdks/kotlin](sdks/kotlin/README.md) |
| Scala | single file `Etunnel.scala` | `Etunnel.connect(server, 3000)` | [sdks/scala](sdks/scala/README.md) |
| C# | `dotnet add package etunnel` | `await Etunnel.Connect(server, "3000")` | [sdks/csharp](sdks/csharp/README.md) |
| Rust | `cargo install etunnel` | binary - spawn as child | [sdks/rust](sdks/rust/README.md) |
| Swift | SwiftPM: `.package(url: "https://github.com/topcheer/etunnel.git", from: "1.7.35")` | `try await Etunnel(...).connect()` | [sdks/swift](sdks/swift/README.md) |
| Dart | `dart pub add etunnel` | `Etunnel.connect(server, '3000')` | [sdks/dart](sdks/dart/README.md) |
| Ruby | `gem install etunnel` | `Etunnel.connect(server, 3000)` | [sdks/ruby](sdks/ruby/README.md) |
| PHP | `composer require ggcode/etunnel` | `Etunnel::connect(server, 3000)` | [sdks/php](sdks/php/README.md) |
| Perl | single file (core modules; CPAN upload paused) | `etunnel_connect(server, local, {})` | [sdks/perl](sdks/perl/README.md) |
| Lua | `luarocks install ggcode.etunnel` | script | [sdks/lua](sdks/lua/README.md) |
| Clojure | `dev.ggcode/etunnel-clj` (Clojars) | `(connect! server 3000)` | [sdks/clojure](sdks/clojure/README.md) |
| Elixir | `{:etunnel, "~> 1.7.35"}` | `Etunnel.start_link(server: s, local: 3000)` | [sdks/elixir](sdks/elixir/README.md) |
| C | single file (`make`) | binary - spawn as child | [sdks/c](sdks/c/README.md) |
| C++ | single file (`cmake`) | binary - spawn as child | [sdks/cpp](sdks/cpp/README.md) |
| Android | `implementation("dev.ggcode:etunnel-android:1.7.58")` | `Etunnel.connect(server, 3000)` | [sdks/android](sdks/android/README.md) |
| HarmonyOS | single file `Etunnel.ets` (ohpm not published yet) | `await connect(server, '3000')` | [sdks/harmonyos](sdks/harmonyos/README.md) |

Registry status per package (what is really published at the current
`VERSION`, and the known defects) is in [sdks/README.md](sdks/README.md) and
[PACKAGING.md](PACKAGING.md). Capability differences (streaming bodies,
WebSocket pass-through) are in the
[SDK matrix](sdks/README.md#capability-matrix).

## Give this to your AI agent

Paste this into any coding agent (Claude Code, Codex, Cursor, ...) to get a
working integration without it inventing package names or options. Each
SDK README also carries a language-specific prompt right after its Install
section (`## AI agent quick-start`).

```text
Integrate etunnel into this project to expose the local service on port <PORT> at a public HTTPS URL.

- Step 1 - pick the SDK for this project's language from the "Pick a language" table in sdks/README.md (https://github.com/topcheer/etunnel/blob/main/sdks/README.md), open that SDK's README.md and use its Install and Embed sections verbatim. Do not guess package names or API signatures.
- Server: wss://t.etun.uk/tunnel (override with ETUNNEL_SERVER or the first connect() argument). Anonymous tier = random subdomain, 150m TTL, 1 Mbps; a custom subdomain or longer TTL needs an API key (the token option / ETUNNEL_TOKEN).
- Step 2 - install with the exact command from the table row. If the row says "single file" or "copy", copy that file from the repo instead of inventing a package name.
- Step 3 - use the minimal embed snippet from that SDK's README. Print the public URL as `TUNNEL_URL: <url>`, keep the process alive, and call the SDK's close method on shutdown to release the subdomain.
- Rules: every SDK except Go is buffer-based (request and response bodies are collected before forwarding: no WebSocket upgrades, no SSE/streaming, no large uploads) - fine for webhooks/APIs/dashboards. Use the Go SDK (github.com/topcheer/etunnel/sdk) when the app needs streaming bodies or WebSocket pass-through.
- Do not invent other options. Full API/options: the SDK's own README.md. Wire protocol: https://github.com/topcheer/etunnel/blob/main/PROTOCOL.md
```

## Plans

| | Free (anonymous) | Starter | Pro |
|---|---|---|---|
| Registration | none | API key | API key |
| Subdomain | random `word-word-k3f9qz` | 1 custom | 5 custom |
| Tunnel lifetime | 150 minutes | 72 hours | 30 days |
| Bandwidth | 1 Mbps | 10 Mbps | 10 Mbps |
| Concurrent tunnels | 2 per account (5 per IP when anonymous) | 5 | 20 |

Tiers are configuration, not code: `etunneld -tiers tiers.json` maps a tier id to
`{name, ttl, customDomains, bandwidth, maxTunnels, rank}` (`maxTunnels: 0`
means unlimited). `ttl` is a Go duration in nanoseconds (150m =
`9000000000000`) and `bandwidth` is bits per second; a typo'd key aborts
startup instead of silently lifting limits. `rank` orders plans (higher is
better; the built-in tiers are Free 0, Starter 1, Pro 2) and decides whether
an App Store purchase may replace the plan an account runs right now: a
lower-ranked one starts when the current period ends, a higher one at once.

## Paid plans

Sign in and subscribe from the portal - activation is immediate and mints your
API key:

```sh
open https://t.etun.uk/pricing     # Google / GitLab / GitHub / Apple login
# then /me manages the key, custom subdomains and the subscription

etunnel -server wss://t.etun.uk/tunnel -token et_... -subdomain mydev 3000
```

Signing in claims the account bound to the verified email address. If that
account was created by checkout, claiming it rotates the previous API key: any
tunnel still running on the old key disconnects and must be restarted with the
key shown on `/me`.

## Server (etunneld)

One static binary, four TLS modes:

| `-tls-mode` | Certificates | When |
|---|---|---|
| `http` | none | behind a load balancer that terminates TLS |
| `static` | `-tls-cert` / `-tls-key`, hot-reloaded | you already have a wildcard cert |
| `ondemand` | ACME HTTP-01 per hostname | needs `:80` reachable, small deployments |
| `dns` | ACME DNS-01 wildcard (`-dns-provider cloudflare\|alidns\|dnspod`) | no TLS handshake latency for new subdomains |

```sh
# wildcard certificate via DNS-01 (recommended)
etunneld -domain t.example.com -addr :443 -http-addr :80 \
         -tls-mode dns -dns-provider cloudflare \
         -acme-dir /var/lib/etunnel/acme -acme-email you@example.com

# per-hostname certificates via HTTP-01
etunneld -domain t.example.com -addr :443 -http-addr :80 \
         -tls-mode ondemand -acme-dir /var/lib/etunnel/acme -acme-email you@example.com

# your own certificate (hot-reloaded) or plain HTTP behind an LB
etunneld -domain t.example.com -tls-mode static -tls-cert fullchain.pem -tls-key privkey.pem
```

### Tunnel policy (edge protection)

An optional `policy` object in the handshake is enforced by the server on
every visitor request, before a stream is opened to your process. Every SDK
accepts it: Go takes `Options.Policy` and Node a plain object; the other SDKs
take the JSON object as a string (`policy` option, or the `ETUNNEL_POLICY`
env var for the C/C++/Rust/Lua/Ruby CLIs):

```go
tunnel, err := etunnel.Connect(ctx, etunnel.Options{
    Server:    "wss://t.etun.uk/tunnel",
    LocalAddr: "127.0.0.1:3000",
    Policy: &etunnel.TunnelPolicy{
        BasicAuth: "user:pass",                      // 401 + WWW-Authenticate on mismatch
        AllowIPs:  []string{"203.0.113.0/24"},       // 403 for everyone else
        Webhooks: []etunnel.WebhookRule{{Provider: "stripe", Secret: "whsec_..."}},
    },
})
```

Webhook rules verify the raw body against the provider signature (Stripe
`Stripe-Signature` with a 5-minute tolerance, GitHub `X-Hub-Signature-256`,
GitLab `X-Gitlab-Token`); a mismatch is a 401 and a verified request reaches
your service with `X-Etunnel-Webhook: verified: <provider>` - any inbound
`X-Etunnel-*` header is stripped at the edge first. For the IP allowlist the
visitor IP is the socket address unless the server runs with
`-trust-forwarded-for` (then `CF-Connecting-IP` -> `X-Real-IP` -> first
`X-Forwarded-For` hop, which is only safe behind a reverse proxy that
overwrites those headers). Secrets travel in the WSS hello and stay in server
memory; a malformed policy fails the handshake with `bad_message`. Full
rules: [PROTOCOL.md](PROTOCOL.md#1-handshake).

### Endpoints

| Path | Purpose |
|---|---|
| `wss://<domain>/tunnel` | SDK WebSocket endpoint (subprotocol `etunnel-v1`). Handshakes carrying a browser `Origin` header are rejected (#321): tunnels are SDK-only, and browser-initiated tunnels would burn the visitor's per-IP quota. Passkey login-begin is rate limited per source IP (30/min) |
| `POST /api/register` | `{"email"}` -> free-tier API key |
| `POST /auth/cli/start` | CLI loopback login: `{"redirect_uri"}` (must be `http://127.0.0.1:<port>/callback`) -> `{auth_url, device_code}` |
| `GET/POST /auth/cli/grant` | browser approval page (session required); allow -> 303 back to the loopback port with a one-time code (5-min TTL) |
| `POST /auth/cli/exchange` | `{device_code, code}` -> `{api_token, subdomains, plan, expires_at}`; free tier gets the token with an empty domain list |
| `GET /api/tiers` | plan catalog |
| `/` | landing page (quickstart, FAQ, pricing); language chosen by the `et_lang` cookie, then `Accept-Language` |
| `/zh/`, `/ja/`, `/ko/`, `/de/`, `/fr/`, `/es/`, `/pt-br/`, `/it/`, `/ru/`, `/ar/` | the same landing in one explicit language - crawlable URLs with `hreflang` alternates (`/` is `x-default`) |
| `/robots.txt`, `/sitemap.xml`, `/llms.txt`, `/favicon.ico` | crawler files (text/plain, application/xml, the LLM doc index, a redirect to `/assets/icon.svg`) |
| `/pricing`, `/login`, `/me` | subscription flow and account dashboard |
| `/setlang` | legacy cookie switch (`?l=`, redirects back); the language switcher links to the language landings above |
| any other base-domain path | 404 (noindex) - the landing is no longer served for unknown paths |
| `GET /me/domain-check?d=<sub>` | subdomain availability probe for the `/me` page (session); custom subdomains are 1-63 chars, cross-account duplicates rejected, and a name the service keeps (`www`, `api`, `mail`, `login`, the product names) answers `reserved` |
| `POST /me/<action>`, `POST /auth/passkey/remove` | account state changes (`reset`/`close`/`cancel`/`domain`, passkey removal; session). Same-origin enforced (#293): the browser `Origin` or `Referer` must be the portal base domain (tunnel-subdomain origins are rejected), the body must be `application/json`, and a request with neither header is refused |
| `POST /api/billing/checkout` | tier checkout, or premium short subdomains (`tier: "short-domain-1/2/3"`, one-time $3/$2/$1 per 30-day period; crypto floors at $2; Free accounts may buy). The supply is finite - 36 one-, 1,296 two- and 47,952 three-character names exist, minus the ones the service keeps (`www`, `api`, `t`, ...) - and one purchase is exactly one name until it expires; a sold-out length answers 409 `sold out` here and at activation. A bought name is extra to the plan: it takes none of the plan's own custom domains. Removing the name keeps it reserved for its owner until the expiry (restore it, or renew it in the last 5 days - the renewal purchase extends the same name instead of adding one); at the expiry (or on a refund) the server releases record and name and closes a tunnel still serving it (bye reason `purchased subdomain expired` / `purchased subdomain refunded`) |
| `/webhooks/stripe`, `/webhooks/paypal`, `/webhooks/nowpayments` | payment provider callbacks (crypto IPN) |
| `127.0.0.1:9090/stats` | live tunnels, uptime, byte counters, billing status |
| `127.0.0.1:9090/admin/accounts` | account management (`X-Admin-Token`) |
| `/admin` (base domain, only with `-admin-web`) | browser admin console - see below |

The web UI (landing, pricing, billing, login, `/me`, and the legal pages'
chrome on `/terms` / `/privacy`) is localized in 11 languages — English,
简体中文, 日本語, 한국어, Deutsch, Français, Español, Português, Italiano,
Русский and العربية (RTL). Language is negotiated from the `et_lang` cookie,
then `Accept-Language`, then English; the footer switcher calls `/setlang`.
Legal document bodies stay in English (the English version governs) with a
localized governing-language note.

### Web admin console (optional)

`-admin-web` (env `ETUNNEL_ADMIN_WEB=1`) mounts an operator console at
`https://<domain>/admin` on the same listener as the landing page. Off by
default; it refuses to start unless `-admin-token` (`ADMIN_TOKEN`) is set.

| Page | What it does |
|---|---|
| `/admin` | overview: live tunnels, uptime, traffic, accounts, cluster, store, session ledger, billing, client version gate, GeoIP, interstitial, partner API, and the last admin actions |
| `/admin/tunnels` | live tunnels with a `Kick` action (same as the bot's `close <sub>`) |
| `/admin/accounts`, `/admin/account?email=` | create an account, change tier, reveal the API key, delete the account (the bot's `/newaccount`, `/tier`, `/delaccount`) |
| `/admin/bursts` | handshake-burst prefixes (`too_many_tunnels`); `Unthrottle` clears one prefix's per-/24 window and alert cooldown |
| `/admin/history` | recent session-ledger records over a selectable window of minutes |
| `/admin/billing`, `/admin/tiers` | configured payment providers and the served plan catalog |
| `/admin/audit`, `/admin/system` | the action log (sign-ins, kicks, account changes, key reveals) and a read-only configuration summary |

Access is locked twice. The **source address** must be loopback or inside
`-admin-allow-ips` (env `ETUNNEL_ADMIN_ALLOW_IPS`, comma-separated IPs or
CIDRs, empty = loopback only) - every other source gets a plain 404 before any
auth logic runs, and the check uses the socket peer address only (forwarded
headers and `-trust-forwarded-for` do not apply). The **session** is a sign-in
with `ADMIN_TOKEN` (the same token the JSON admin API takes as
`X-Admin-Token`), rate-limited by the same 5-failure / 1-minute cooldown and
stored in an HttpOnly `SameSite=Strict` cookie good for 12 hours and
HMAC-bound to the token, so rotating `ADMIN_TOKEN` ends every browser session.
State-changing pages are POST-only with a same-origin check; the API key is
shown only after an explicit, audited *Reveal* click. The console is
server-rendered HTML with no JavaScript framework, and its audit ring keeps
the last 500 actions in memory.

### Operational limits

- Per-IP concurrent anonymous tunnels (`-max-tunnels-per-ip`) and a per-account
  cap that scales with the tier (`Tier.MaxTunnels`, rejection code
  `limit_reached`), per-tunnel stream cap (`-max-streams`), plan TTL and
  bandwidth (token bucket, both directions).
- New anonymous tunnels per network prefix (`-max-tunnels-per-ip24-min`,
  default 6 per minute; /24 for IPv4, /64 for IPv6). Bursts that rotate
  inside one NAT pool are rejected with `too_many_tunnels` and page the
  Telegram admin channel once per prefix per 10 minutes.
- SDK version gate (`-client-version-lag`, default 10, `-1` disables): a
  `hello` whose `version` is missing or more than N patches behind the
  server (same major.minor) is rejected with `client_outdated` and a message
  naming the download URL (`-client-download-url`). Active only on builds
  that stamp `server.Version` (`make build`; a plain `go build` is "dev" and
  leaves the gate off). `/stats` reports `server_version` and
  `client_version_lag`; `etunneld -version` prints the build version.
- Optional offline geolocation (`-geoip-db <ip2region v4 xdb>`, `-geoip-db6`
  for IPv6): Telegram tunnel-open and burst alerts gain the visitor's
  country / region / ISP (e.g. `ip 94.192.76.3 (Saudi Arabia · Eastern
  Province · Mobily)`). The lookup runs only inside the async push, never on
  the handshake or proxy path, and stays on the box - no third-party API.
  Download the xdb once (see `deploy/RUNBOOK.md` §1b); empty flag = off.
- Optional "connecting" page (`-interstitial`, off by default): before a
  **free** tunnel's page, a person's first navigation in a browser gets a
  short loading page that links etunnel and ggcode, at most once per visitor
  per tunnel every `-interstitial-every` (default 2h); it continues to the
  tunnel on its own (`-interstitial-seconds`, default 5) and offers a
  Continue link. Paid plans, APIs, form posts, WebSocket upgrades, prerender
  and crawlers never see it (it requires a user-activated browser navigation),
  and the tunnel's own response is never rewritten. Restarting without the
  flag restores the previous behaviour at once.
- Heartbeats both ways (`ping`/`pong` plus WS ping), stalled streams are reset
  instead of freezing the tunnel.
- Accounts persist to a JSON file with atomic writes.

## Multi-instance (cluster)

> #295 deployment note: the CLI login authorization-code table and the
> WebAuthn ceremony table are per-node (in-memory). Single-node deployments
> are unaffected; multi-node deployments should pin `/auth/cli/*` and
> `/auth/passkey/*` traffic to one node (LB affinity) until a cluster-safe
> store lands.

### Mesh mode requires `ETUNNEL_MESH_SECRET`

`ETUNNEL_CLUSTER=mesh` refuses to start unless `ETUNNEL_MESH_SECRET` is set to
the same value on every node. Gossip carries tunnel ownership claims that other
nodes trust when forwarding visitor traffic, so an unauthenticated cluster would
let any host that can reach the gossip port impersonate a node and receive
another tenant's requests (issue #186).

Upgrading an existing mesh deployment therefore needs the variable set on all
nodes *before* rolling them; a node without it exits non-zero at startup rather
than joining unauthenticated.

One binary, three modes - `ETUNNEL_CLUSTER=single` (default, today's node),
`mesh` (gossip + cross-peer forwarding, behind any L4 LB) and `sticky`
(Redis routing table for L7 LBs). Shared services are env-driven:
`ETUNNEL_PG_DSN` (accounts), `ETUNNEL_REDIS_URL` (exact global limits),
`SESSION_SECRET` (signs cookies + resume tokens - required multi-instance).
`/healthz` on the main port reports 200/drain; SIGTERM drains before
sessions close, and SDKs re-land on any peer with the same URL.

Full guide: [deploy/CLUSTER.md](deploy/CLUSTER.md) - modes, verified
deployments (Docker Compose / k3s Helm / bare-metal systemd), scaling. The
single-server production reference (systemd unit, Postgres and Redis containers,
step-by-step deploys) is in [deploy/RUNBOOK.md](deploy/RUNBOOK.md).

## Operations: sessions and reconnect

The server signs two things with `SESSION_SECRET`: OAuth session cookies and
the `resumeToken` that lets a reconnecting client reclaim its subdomain.

```sh
SESSION_SECRET=$(openssl rand -hex 32)   # set once, keep it stable
```

- **Set it in production.** Without it both keys are generated per process:
  a restart logs every user out *and* makes resume tokens unverifiable, so
  reconnecting clients come back on a fresh random subdomain.
- **Rotating it** invalidates existing sessions (users log in again) and any
  outstanding resume tokens (in-flight reconnects get new subdomains).

Clients reconnect automatically and replay their resume token, so the server
hands back the same subdomain (skipping plan gating — the signed token is the
grant). Wire format: [PROTOCOL.md](PROTOCOL.md) · [CHANGELOG](CHANGELOG.md) §1.

## Billing (optional, self-hosted)

Payments are enabled purely by environment variables - empty means off:

```sh
STRIPE_SECRET_KEY=sk_live_<key>          # https://dashboard.stripe.com/apikeys
STRIPE_WEBHOOK_SECRET=whsec_<secret>     # endpoint: https://<domain>/webhooks/stripe
PAYPAL_CLIENT_ID=<client id>             # https://developer.paypal.com
PAYPAL_SECRET=<client secret>
PAYPAL_ENV=sandbox                       # or live
PAYPAL_WEBHOOK_ID=<webhook id>           # endpoint: https://<domain>/webhooks/paypal
TIER_STARTER_PRICE_CENTS=300             # optional overrides (default $3 / $9)
TIER_PRO_PRICE_CENTS=900
NOWPAYMENTS_API_KEY=<api key>            # crypto via NOWPayments (optional)
NOWPAYMENTS_IPN_SECRET=<ipn secret>      # endpoint: https://<domain>/webhooks/nowpayments
TIER_STARTER_CRYPTO_PRICE_CENTS=500      # optional crypto overrides (default $5)
```

A misconfigured `TIER_*` price override (non-numeric or <= 0) is logged at
startup/checkout and falls back to the builtin price. Crypto (NOWPayments)
signatures are HMAC-SHA512 over the sorted IPN key/value pairs; refund and
expiry states roll the entitlement back to free.

First payment mints the account and API key for the payer's email;
renewals and upgrades keep the same key and change the tier. Stripe signatures
are verified with HMAC-SHA256 (5 minute tolerance), PayPal through the
`verify-webhook-signature` API.

### App Store (in-app purchases) and push notifications

The iOS companion app (`apps/ios`) sells the same plans through Apple
IAP. Purchases are bound to the account through the StoreKit 2
`appAccountToken` (`GET /api/me/appstore-token`), verified against Apple's
signed JWS (ES256, chain to the embedded Apple Root CA - G3) and applied
through the same activation path as the web channels:

```sh
APPLE_IAP_BUNDLE_ID=dev.ggcode.etunnel        # enables the channel
APPLE_IAP_PRODUCTS=<product>:pro;<product>:starter;<product>:short-domain-2
APPLE_IAP_SANDBOX_EMAILS=you@example.com      # accounts allowed to redeem sandbox purchases; "*" = all (keep during App Review)
APPLE_IAP_KEY_ID=<key id>                     # optional App Store Server API cross-check
APPLE_IAP_ISSUER_ID=<issuer id>
APPLE_IAP_PRIVATE_KEY=/path/AuthKey_<id>.p8   # In-App Purchase key (PEM or file)
```

- `POST /webhooks/appstore` receives App Store Server Notifications V2
  (subscriptions grant the tier until Apple's `expiresDate`; refunds and
  expiries downgrade and kick tunnels; consumables map to the short
  subdomain entitlement and are applied once per transaction).
- `POST /api/billing/apple/verify` is the client-side check the app calls
  after a purchase or restore. With the server key configured the
  transaction is also fetched from the App Store Server API, so a client
  cannot claim something Apple did not issue.
- The IAP key names are deliberately distinct from `APPLE_KEY_ID` /
  `APPLE_PRIVATE_KEY`, which belong to Sign in with Apple.

Push notifications (optional) relay tunnel and billing events to the
devices registered through `POST /api/me/devices`:

```sh
APNS_TEAM_ID=<team id>
APNS_KEY_ID=<apns key id>
APNS_PRIVATE_KEY=/path/AuthKey_<id>.p8      # APNs auth key (.p8)
APNS_TOPIC=dev.ggcode.etunnel               # defaults to APPLE_IAP_BUNDLE_ID
APNS_ENVIRONMENT=production                 # or sandbox
```

### Companion app API

The iOS app's only login is **Sign in with Apple** (App Review guideline 4.8;
there is no key or email to type). `POST /api/auth/apple` takes the identity
token the app obtained from Apple plus the raw nonce it bound to the request
and answers `{apiKey, email, tier}`: the token is verified like any client
JWT (RS256 against Apple's JWKS, issuer, audience = `APPLE_CLIENT_ID` or
`APPLE_IAP_BUNDLE_ID`, expiry, `nonce == SHA-256(raw nonce)` so a captured
token cannot be replayed), then the Apple subject is mapped to an account by
the same find-or-create logic as the web flow. The app keeps the returned key
in the keychain and uses it as the bearer below; the user only sees it as the
CLI/SDK key on the Account tab. Rejected attempts are throttled per IP.

`/api/me*` is the JSON surface the mobile app uses instead of the HTML
portal. It authenticates with the account's API key
(`Authorization: Bearer <key>`) and never opens a tunnel:

| Endpoint | Purpose |
|---|---|
| `POST /api/auth/apple` | Sign in with Apple -> account API key |
| `GET /api/me` | account, plan, limits, domains, subscription |
| `GET /api/me/tunnels` | running tunnels with live request/byte/visitor counters |
| `GET /api/me/tunnels/{sub}/stats` | one tunnel: live view + recent history |
| `GET /api/me/stats?days=30` | totals over the window, per-subdomain summary |
| `GET /api/me/notifications` | in-app notification history |
| `POST /api/me/devices` / `DELETE /api/me/devices/{token}` | APNs device registration |
| `POST /api/me/domain` / `DELETE /api/me/domain/{name}` | custom subdomains (removing a short name keeps it reserved for the account until its purchase expires; a name the service keeps answers 403 `subdomain_reserved`) |
| `POST /api/me/domain/renew` / `DELETE /api/me/domain/renew` | start / take back the renewal of a held short subdomain (`{domain}`; 409 `renewalOpensAt` outside the last 5 days) - the next purchase of its length extends that name |
| `POST /api/me/key/reset` | rotate the API key (kicks tunnels on the old key) |
| `POST /api/me/close` | close the account's running tunnels |

Usage counters are per session (requests, bytes both ways, distinct
visitors by country); the recent history is an in-memory cache of the last
200 closed tunnels per account, emptied on restart.

## Telegram admin bot (optional)

```sh
TELEGRAM_BOT_TOKEN=123456:ABC...   # from @BotFather
TELEGRAM_ADMIN_CHAT_ID=123456789   # your chat id
```

`/status`, `/tunnels`, `/accounts`, `/kick <subdomain>`,
`/delete <email>`, `/key <email>`, `/tier <email> <tier>`,
`/whois <subdomain>`, `/tunnel <subdomain>`, `/history [5|10|30]`,
`/bursts`, `/unthrottle <network>`,
`/help`. Called without arguments, `/whois`, `/kick`,
`/delete`, `/key`, `/tier` and `/bursts` reply with a tappable list of ready-made
commands built from live tunnels, accounts and throttled networks.
`/bursts` lists the networks the burst guard is currently throttling
(count, last IP, age); tapping a row sends `/unthrottle`, which clears that
network's window so its next handshake is evaluated fresh. Only the whitelisted chat is
answered; payments and tunnel-open events push a notification to it.
Long polling - no public webhook.

## Repository layout

```
protocol/     wire protocol: frames + JSON control messages, shared by server and Go SDK
server/       etunneld: sessions, registry, proxy, tiers, TLS/ACME, admin API, billing, portal
sdk/          Go SDK - reference client (streaming + WebSocket pass-through)
cmd/etunneld  server CLI
cmd/etunnel   client CLI
sdks/         21 SDK directories (19 language ports, Android, HarmonyOS) + testtools/ (see sdks/README.md)
examples/     runnable examples (see examples/README.md)
scripts/      release, packaging and doc generation helpers
deploy/       production runbook, cluster guide, systemd unit + store containers, dev compose, Helm chart
```

## Development

```sh
make verify            # gofmt check, go vet, go test -race ./...
go test ./...          # unit + integration tests
```

The integration tests start a real `etunneld` in-process and drive it with the
Go SDK, the CLI and raw HTTP/WebSocket clients - including TLS, tiers, TTL
expiry, bandwidth limiting and upgrade pass-through.

Docs:

| Document | Contents |
|---|---|
| [PROTOCOL.md](PROTOCOL.md) | frames, control messages, stream lifecycle, limits |
| [sdks/README.md](sdks/README.md) | install matrix, capability comparison, protocol summary |
| [examples/README.md](examples/README.md) | runnable examples per language |
| [PACKAGING.md](PACKAGING.md) | how releases are cut and which registry publishes what (12 CI publish jobs) |
| [llms.txt](llms.txt) | index of this documentation for AI agents |
| [CREDENTIALS.md](CREDENTIALS.md) | every environment variable and OAuth app |

## License

MIT - see [LICENSE](LICENSE).
