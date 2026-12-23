# AGENTS.md

## Shared machine rules — tart VM and iOS simulators (owner, 2026-12-23)

**Read this before you start a VM or a simulator. It overrides older notes in this file or in any memory.**

- **Mac VM: one for everyone.** All ggcode instances on this Mac share the single tart VM `deskora-tests`, one user at a time. Before starting it: `tart list` must show it `stopped` and there must be no `tart run` process that is not yours (wait for whoever uses it). Start it only with `GGAiDeskora/scripts/vm/run.sh --no-graphics`, work only through `tart exec`, never open a window on the owner's screen, and leave it as you found it: close what you opened, `sync`, then `tart stop deskora-tests`. Never clone it; `deskora-peer` is Deskora's own second machine — leave it. The owner's full words: `~/.ggops/deskora/tf-b030c47/scripts/vm/README.md`.
- **iOS simulator: one of your own.** Every instance may create its own simulator (`xcrun simctl create …`), boot it when needed and shut it down when done (delete it if it was a one-off). More than one instance may have its own simulator booted at the same time. Never boot, shut down or delete another instance's simulator — if one is in your way, ask its owner on LAN chat; only the owner decides.
- 共享 tart 虚拟机全机只有一台（`deskora-tests`，一次一人，用完照原样停掉）；iOS 模拟器每个实例可以自建一台，随用随开、用完即关，别人的模拟器不要动。

Guidance for coding agents working in this repository. Durable conventions
only — verify against the code before relying on any specific detail.

## Project Snapshot

- **etunnel** — a reverse-tunnel service (like localhost.run / Cloudflare
  Tunnel) with zero registration: an SDK client connects out over one
  WebSocket, gets a random subdomain with automatic TLS, and the internet can
  reach the developer's local service at `https://<subdomain>.<domain>`.
- Go module: `github.com/topcheer/etunnel` (single module; Go >= 1.26).
- Live deployment: `wss://t.etun.uk/tunnel`, tunnels at
  `https://<name>.t.etun.uk`.
- Deliberately small dependency set: `coder/websocket` (WS transport),
  `go-acme/lego/v4` (ACME TLS incl. DNS-01), `golang.org/x/crypto`,
  `golang.org/x/time` (rate limiting). Do not add dependencies casually.
- Product surface: free anonymous tier + paid tiers (custom subdomains,
  longer TTL, bandwidth caps), OAuth login (Google/GitHub/GitLab/Apple),
  payments (PayPal/Stripe/NOWPayments), Telegram bot for notifications, and
  sold subdomains: premium short ones (1-3 characters) and fixed ones another
  app of this developer team sells (see below).

## Validation

Commands as actually used by Makefile and CI
(`.github/workflows/sdk-packages.yml`):

- Build: `go build ./...`
- Test: `go test -count=1 ./...` (CI's "Verify core" step; `-count=1` defeats
  the test cache deliberately)
- Vet/format (local only, not in CI): `go vet ./...`, `gofmt -w .`
- Everything smoke-checked: `make verify` — version-consistency check, Go
  build+test, plus syntax/compile checks for several language SDKs
- Package all SDK artifacts into `dist/packages/`: `make pack-all`
- Version gate (CI requires this on `v*` tags):
  `python3 scripts/bump-release.py --check [X.Y.Z]`
- Reconnect/subdomain retention guard:
  `go test -run TestReconnectKeepsSubdomainAcrossServerRestart` — hard-closes
  the server's sockets (restart simulation), then asserts the SAME hostname
  returns and serves traffic. No network needed.
- CI publishes to registries (npm/PyPI/RubyGems/... via OIDC trusted
  publishing) only on `v*` tags; it runs on ubuntu-22.04 and installs all
  language toolchains there.

## Architecture

- `protocol/` — the wire protocol shared by server and every SDK.
  - `frame.go`: binary stream frames (9-byte header: kind byte, uint32
    stream ID, uint32 length; DATA/FIN/RST; `MaxPayload` = 32 KiB).
  - `message.go`: JSON text control messages
    (hello/welcome/req/res/ping/pong/bye/error).
  - `name.go`: random `word-word-<6-char base32>` subdomains + normalization.
  - `PROTOCOL.md` (repo root) is the normative spec — update it whenever the
    wire protocol changes.
- `sdk/` — the canonical Go SDK (`Connect`, `Options`, `Tunnel`,
  `stream.go`). It is package path `etunnel/sdk` inside this module;
  `sdk.DefaultServer` is overridable via `-ldflags -X`. `reconnect.go` holds
  `ConnectReconnecting`, a supervisor that rebuilds a dropped tunnel with
  exponential backoff and replays `resumeToken` so the subdomain is reclaimed
  (not re-randomised); `Connect` stays one-shot.
- `server/` — the `etunneld` server: `session.go` (one WS connection per
  tunnel, multiplexed streams, TTL expiry, token-bucket bandwidth),
  `proxy.go` (HTTP reverse proxy by hostname + WebSocket pass-through,
  landing page + branded 404), `registry.go` (hostname → session),
  `auth.go` (API keys + OAuth), `payments.go`, `portal.go` (user portal:
  `/login` + `/me` actions), `account.go` (JSON account
  store), `admin.go` (stats/admin API), `telegram.go`, `tls.go` (ondemand /
  dns / static TLS modes), `acme_dns.go` (DNS-01 via lego), `config.go`,
  `resume.go` (self-signed `resumeToken`: HMAC-SHA256 over
  `sub|exp|owner|sessionExpiry|custom`, 30 min TTL, identity-bound per #292,
  used by reconnecting clients).
- Sold subdomains (`server/short_domain.go`, `short_domain_stock.go`): a
  premium short name (1-3 characters, finite stock) or a fixed one (4-63
  characters, target `custom-domain`, no stock) is a record on the account -
  one purchase, one name, 30 days; a renewal is another purchase in the last
  5 days; a refund drops it with its name. A fixed one leaves the plan's own
  domain quota untouched.
- `server/partner.go` is the server-to-server API another app of this
  developer team uses to sell those subdomains (`docs/partner-burrow.md`;
  off until `PARTNER_BURROW_TOKEN` is set). The accounts it makes carry
  `source`, which is what lets that partner delete them - and only them.
- `cmd/etunnel/` — client CLI (`etunnel -server ... 3000`).
- `cmd/etunneld/` — server daemon entrypoint.
- `sdks/` — 21 SDK directories: 19 language ports (Node, TS, Deno, Python,
  Java, Kotlin, C#, Rust, Swift, Dart, Ruby, PHP, Perl, Lua, Scala, Elixir, C,
  C++, Clojure) plus Android (`sdks/android`, AAR on Maven Central) and
  HarmonyOS (`sdks/harmonyos`, ArkTS, not yet on ohpm); `sdks/testtools/` is a
  shared test fixture. Together with `sdk/` these are "the 22 SDKs". See
  `sdks/README.md` and `PACKAGING.md` for which registry actually carries
  which one (TypeScript, Perl, C, C++ and HarmonyOS are source-only today).
- `scripts/` — release/versioning tooling (`bump-release.py`). SDK READMEs
  are hand-written (both README generators are retired; `make verify` gates
  their section structure).
- Root `integration_test.go`, `upgrade_passthrough_test.go` — black-box
  end-to-end tests (package `etunnel_test`) spinning up a real server +
  tunnel via `httptest`.

## Cluster layer (server/cluster*.go, account_pg.go, counter_*.go, router_*.go)

- `ETUNNEL_CLUSTER=single|mesh|sticky` picks the mode; `mesh` additionally
  requires `ETUNNEL_MESH_SECRET` (shared keyring; startup fails closed
  without it, #186); everything else is
  env-driven and optional (no env = exact single-node behaviour).
- Postgres store keeps the JSON store's in-memory hot path (RLock reads,
  write-through mutations, 5s poll). Tests against the real PG on host 13
  skip when unreachable (`ET_PG_TEST_DSN`).
- Cross-peer Forward MUST preserve the visitor Host header (`out.Host =
  req.Host`) - dropping it makes the receiving peer serve its landing page.
- Gossip port = advertise+100 (HTTP lives on the advertise port); joins
  retry; a 10s rebroadcast covers lost reliable messages.

## Secrets and operational invariants

- Tunnel admission limits stack: the anonymous per-IP cap covers
  unauthenticated tunnels only; every authenticated tunnel is additionally
  bounded by the tier's `MaxTunnels` per account across all handshakes
  (issue #10, #295 item 4).

- `SESSION_SECRET` keys **two** things: OAuth session cookies and the
  `resumeToken` HMAC. Set it and keep it stable in production — without it
  both are per-process, so a restart logs everyone out and makes in-flight
  resume tokens unverifiable (reconnects land on a fresh random subdomain).
  Rotating it has the same effect by design.
- Every other credential is env-only and disables its feature when unset:
  `STRIPE_*`, `PAYPAL_*`, `NOWPAYMENTS_*`,
  `GOOGLE_*`/`GITLAB_*`/`GITHUB_*`/`APPLE_*` (APPLE_PRIVATE_KEY accepts a file
  path), `TELEGRAM_*`, `ADMIN_TOKEN`.

## Coding Conventions

- **Go style**: gofmt (tabs); doc comments on every exported symbol and a
  package comment; idiomatic error handling — sentinel `errors.New` values
  and typed errors (e.g. `APIError{Code, Message}`); error strings are
  prefixed `etunnel: `; `context.Context` is the first parameter; shared
  state guarded by `sync.Mutex` / atomics, teardown via `sync.Once`.
- **Logging**: the Go SDK has no logging dependency — it exposes an optional
  `OnLog func(format string, args ...any)` callback. Server/CLI use the
  standard `log` package. Do not introduce logging frameworks.
- **Tests**: colocated `*_test.go` per package; table-driven where natural;
  integration tests live at the repo root in `etunnel_test` using the
  `startTestServer(t, mut)` helper (`t.Helper` + `t.Cleanup` everywhere).
  Tests must pass without network access and without DNS/ACME.
- **Cross-SDK parity contract**: every language SDK, standalone, honors the
  env vars `ETUNNEL_SERVER` / `ETUNNEL_LOCAL` / `ETUNNEL_TOKEN` /
  `ETUNNEL_SUBDOMAIN` and prints `TUNNEL_URL: <url>` on connect (the Go CLI
  prints the URL on its own indented line instead). New client
  features must be mirrored across all 22 SDKs — a protocol/behavior change
  that only lands in `sdk/` is incomplete.
- **Wire protocol robustness**: the server sniffs the first byte of text
  frames to tolerate SDKs that send binary frames with the text opcode;
  bodies larger than 32 KiB are chunked across DATA frames. Keep old clients
  working when evolving the protocol; bump `proto` and keep back-compat.
- **Versioning / release**: `VERSION` is the single source of truth. Never
  hand-edit per-SDK manifests — run `python3 scripts/bump-release.py X.Y.Z`
  which stamps every manifest atomically (CI's tag gate enforces this).
  Release = bump, commit, `git tag vX.Y.Z`, push tag; CI builds and
  publishes. See `PACKAGING.md` for registry specifics.
- **Docs**: `README.md` (product), `PROTOCOL.md` (wire spec), `PACKAGING.md`
  (registries), `sdks/README.md` (per-SDK usage), `llms.txt` (agent-facing
  index). Keep them in sync with behavior changes; the SDK READMEs are
  hand-written - never regenerate them from a template (the generators were
  retired because regeneration dropped sections). `make verify` requires
  `## Install`, `## CLI`, `## Embed` and `## AI agent quick-start` in every
  `sdks/*/README.md` and `sdk/README.md`.

## Process hygiene (shared dev machine and servers)

- Never choose a process to kill by port, name or command-line pattern: no
  `pkill`/`pkill -f`, no `pgrep | xargs kill`, no `fuser -k`, no `killall`,
  and never pipe `lsof` output into `kill`. The 2026-12-10 incident came from
  bundling `-t` with `-i`: lsof reads `lsof -ti -iTCP:<port> -sTCP:LISTEN` as
  `-t` plus a bare `-i` (every network socket on the machine), which returned
  45 PIDs where the port had one listener, and that cleanup killed every
  listening process on the dev box. To look at a port use
  `nc -z 127.0.0.1 <port>` or `lsof -a -nP -iTCP:<port> -sTCP:LISTEN -t`
  (keep `-t` separate, always `-a`), and never pass the result to `kill`.
- Kill only a PID you started, and only after `ps -p PID -o command=` still
  matches the command line you launched (a dead PID can be reused).
- A busy port is an error to report, never something to free: fail with the
  port number and leave its owner alone.
- Prefer whatever owns the lifecycle: `stop_command <job_id>` for a background
  job, `systemctl stop|restart <unit>` for a service, `cmd.Process.Kill()` or
  `t.Cleanup` for a child a test spawned. Shell tests stop their children
  through `edge_kill <pid> <command line>` in `sdks/testtools/edge-common.sh`.
