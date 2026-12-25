# etunnel for Clojure

[![Clojars](https://img.shields.io/badge/Clojars-dev.ggcode%2Fetunnel--clj-5881d8?logo=clojure)](https://clojars.org/dev.ggcode/etunnel-clj)
[![JDK](https://img.shields.io/badge/JDK-11%2B-orange)](https://clojars.org/dev.ggcode/etunnel-clj)

JDK HttpClient/WebSocket + cheshire. Published on Clojars as
`dev.ggcode/etunnel-clj` (verified: 1.7.36).

Zero registration: every SDK client speaks the same tiny wire protocol
([PROTOCOL.md](../../PROTOCOL.md)) against any etunnel server
(default `wss://t.etun.uk/tunnel`).

## Install

```clojure
;; deps.edn
{:deps {dev.ggcode/etunnel-clj {:mvn/version "1.7.36"}}}
```

`cheshire` comes from the artifact's pom (since 1.7.36), so nothing else is
needed - verified: a deps.edn with only `etunnel-clj` loads and connects.
(Versions up to 1.7.35 declared no dependencies and needed
`cheshire/cheshire {:mvn/version "5.13.0"}` listed explicitly.)

Or copy the single file `etunnel.clj` into your project (namespace `etunnel`)
and add cheshire yourself.

Requires JDK 11+.

## AI agent quick-start (copy this prompt)

```text
Integrate etunnel (Clojure SDK) into this project to expose the local service on port 3000 at a public HTTPS URL.

- Package: dev.ggcode/etunnel-clj on Clojars (cheshire is pulled in by its pom) · Install: add {:deps {dev.ggcode/etunnel-clj {:mvn/version "1.7.36"}}} to deps.edn (JDK 11+). Standalone CLI from the repo: clojure -M -m etunnel 3000
- Server: wss://t.etun.uk/tunnel (override with ETUNNEL_SERVER). Anonymous tier = random subdomain, 150m TTL; custom subdomain / longer TTL need a paid token (:token or ETUNNEL_TOKEN).
- Minimal embed (verified against the SDK source and run against a live server):
(require '[etunnel :as et])

(def t (et/connect! "wss://t.etun.uk/tunnel" 3000))
(println "TUNNEL_URL:" (:url t))
@(promise) ; keep the tunnel alive; it closes with the JVM
- Rules: print the public URL as `TUNNEL_URL: <url>` and keep the process alive; call (et/close! t) on shutdown to release the subdomain (connect! returns a plain map with :url, :ws, :resume-token and :close!, not an atom; :edge-state is an atom read via (etunnel/edge-state t)). This SDK is buffer-based (no WebSocket upgrades, no streaming) - fine for webhooks/APIs/dashboards. Keyword arguments: (et/connect! server 3000 :token "..." :subdomain "myapp" :routes [{:prefix "/api" :addr "127.0.0.1:8080" :strip true}] :edge-probe-interval nil :edge-probe-url nil). The local app sees the public host in the X-Forwarded-Host header (Host stays the local address).
- Do not invent other options. Full API/options: https://github.com/topcheer/etunnel/blob/main/sdks/clojure/README.md#api and #multi-target-routing. Wire protocol: https://github.com/topcheer/etunnel/blob/main/PROTOCOL.md
```

## CLI

```sh
clojure -M -m etunnel 3000
```

Run from the `sdks/clojure` directory of a checkout (its `deps.edn` puts `.`
on the classpath and pulls cheshire). Verified with Clojure CLI 1.12.7 on
JDK 17 (1.7.36 source).

Prints `TUNNEL_URL: https://<subdomain>.t.etun.uk` — that URL now routes to
your local service. Ctrl-C closes the tunnel.

**Reconnects automatically.** If the connection drops (including a server
restart) the CLI re-dials with exponential backoff (500ms → 30s, ±20%
jitter, reset on success) and prints `TUNNEL_URL:` again. The subdomain is
**reclaimed**, not re-randomised: the client replays the server's signed
`resumeToken` in `hello.resume`, so links already shared keep working (the
server needs a stable `SESSION_SECRET`; see PROTOCOL.md §1). Set
`ETUNNEL_RECONNECT=0` to restore the old one-shot behaviour.

**Checks its own public URL.** Every 60 s the tunnel probes
`https://<hostname>/.well-known/etunnel-health` (answered by the edge
itself; PROTOCOL.md 3a). Two consecutive "edge does not know this tunnel"
answers close the tunnel with reason `edge lost tunnel` so the reconnect loop
re-lands it; an edge that cannot be reached from this host only flips the
state to `:unreachable` (tunnel kept). Options: `:edge-probe-interval` (ms;
nil/`0` = 60 s, negative disables), `:edge-probe-url` (override probe base
URL); state via `(etunnel/edge-state t)` / `@(:edge-state t)` → `:unknown` |
`:ok` | `:unreachable`. CLI knob: `ETUNNEL_EDGE_PROBE_INTERVAL_MS`.

## Embed

```clojure
(require '[etunnel :as et])

(def t (et/connect! "wss://t.etun.uk/tunnel" 3000))
(println "TUNNEL_URL:" (:url t))

;; later: (et/close! t) sends `bye` and releases the subdomain
@(promise) ; keep the tunnel alive
```

`connect!` blocks until `welcome`, so `(:url t)` is set when it returns.
Verified against the published 1.7.36 artifact with `clojure -M -m app` and a
deps.edn listing only `etunnel-clj`; `(et/close! t)` closed the session
(server log: `close ... reason=read closed`).

**Host header:** `java.net.http` forbids overriding `Host`, so the local app
sees `Host` as the local address (`127.0.0.1:<port>`); it must read the
public host from the `X-Forwarded-Host` request header (forwarded unchanged),
e.g. for absolute URLs or Origin checks.

## API

| Symbol | Returns / effect |
|---|---|
| `(connect! server local & {:keys [token subdomain resume routes edge-probe-interval edge-probe-url]})` | state map `{:url :hostname :ws :resume-token :close! :edge-state :close-reason ...}` (blocking until `welcome`; `local` is a port or `"host:port"`, may be `nil` when `:routes` is given) |
| `(:url t)` | public HTTPS URL from the `welcome` frame |
| `(:resume-token t)` | server-signed token; pass it back as `:resume` to reclaim the subdomain |
| `(edge-state t)` / `@(:edge-state t)` | `:unknown` / `:ok` / `:unreachable` from the last edge probe (PROTOCOL.md 3a) |
| `(close! t)` / `(close! t reason)` | sends `bye` (with the reason) + a WebSocket close, releasing the subdomain (same as `((:close! t))`); a second close is a no-op, stops the edge probe |
| `(close-reason t)` / `(closed? t)` | the bye reason of the close (`"edge lost tunnel"` when the edge probe closed it) / whether the tunnel is gone |

Options: keyword arguments - `(et/connect! server 3000 :subdomain "myapp" :token "et_...")`; `:routes` takes `{:prefix :addr :strip}` rows (see below).

## Environment variables

| Variable | Meaning | Default |
|---|---|---|
| `ETUNNEL_SERVER` | tunnel server WebSocket URL | `wss://t.etun.uk/tunnel` |
| `ETUNNEL_LOCAL` | local port or `host:port` (or 1st CLI arg) | `3000` |
| `ETUNNEL_TOKEN` | paid-plan API key (optional) | - |
| `ETUNNEL_RECONNECT` | `0` disables auto-reconnect (one-shot CLI) | enabled |
| `ETUNNEL_SUBDOMAIN` | custom subdomain (paid plans) | random |
| `ETUNNEL_EDGE_PROBE_INTERVAL_MS` | edge probe cadence in ms (0/absent = 60 s, negative disables) | `60000` |

## License

MIT — see [LICENSE](../../LICENSE). Buffer-based protocol client: request and
response bodies are buffered per stream (fine for webhooks/dashboards/demos;
use the [Go SDK](../../sdk) for streaming and WebSocket pass-through).

## Service terms

Use of the etunnel relay service (default `wss://t.etun.uk/tunnel`) is governed
by its [Terms of Service](https://t.etun.uk/terms) and
[Privacy Policy](https://t.etun.uk/privacy).

## Multi-target routing

One public hostname, several local services - e.g. `/` to a built frontend
and `/api` to a backend - without CORS or a second tunnel. Routing is
client-side; the protocol is unchanged (PROTOCOL.md 2).

```clojure
(def t (etunnel/connect! "wss://t.example.com/tunnel" nil
         :routes [{:prefix "/api" :addr "127.0.0.1:8080" :strip true}
                  {:prefix "/" :addr "127.0.0.1:3000"}]))
```

Semantics (identical in every SDK, pinned by tests): longest prefix
wins; matching is on segment boundaries (`/api` never matches `/apiv2`);
`strip` removes only the path part - the query string is carried over
byte-for-byte, an exact hit bottoms out at `/`; no matching route (only
possible without a `/` fallback) answers `404` at the SDK edge.
Verified against a live server: `/api/items?id=7` reached the local service
as `/items?id=7`, `/other` took the `/` route unchanged.

> Redirect note: with `strip`, a backend 302 to an absolute path (`/users/next`) lands on the fallback route on the next hop - backends should return relative redirects or keep the prefix (same as nginx `proxy_pass` with trailing slash; see #155).
