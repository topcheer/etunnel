# Edge liveness probe - SDK mirror checklist (PROTOCOL.md 3a)

Normative wire contract: `PROTOCOL.md` section "3a. Edge liveness probe".
Reference implementation: `sdk/edge.go` (Go) and its tests `sdk/edge_test.go`.
This file is the checklist for mirroring the feature into every SDK.

## Behaviour to mirror

Constants: `EDGE_HEALTH_PATH = "/.well-known/etunnel-health"`,
`EDGE_HEADER = "X-Etunnel-Edge"`; probe every 60 s (first probe 3 s after
`welcome`, or the interval when it is shorter); request timeout 10 s; lost
threshold 2 consecutive answers.

Probe target: the public `url` from `welcome` + `EDGE_HEALTH_PATH`. Where the
SDK has an options object, add `edgeProbeUrl` (override base URL, default
empty) and `edgeProbeInterval` (0 = 60 s default, negative = disabled). When
an override is dialled, still send `Host: <welcome.hostname>` - the edge
routes and vouches by Host, not by IP.

Request: `GET`, headers `Accept: application/json`, `Cache-Control: no-store`,
`User-Agent: etunnel-edge-probe/<SDK version>`. Use the platform's default
network path (environment proxies honoured), not the transport that talks to
the local service.

Classification of one probe:

| Answer | State | Action |
|---|---|---|
| `200` with `EDGE_HEADER` | `ok` | - |
| `404` with `EDGE_HEADER` | - | lost counter++; at 2 close the tunnel with reason exactly `edge lost tunnel` (a reconnect supervisor treats it like any other drop: reconnect + resume). Log once before closing: `edge does not know this tunnel (2 consecutive probes): closing so a reconnect re-lands it` |
| anything else (error, timeout, other status, header missing) | `unreachable` | log on transition `edge unreachable: <err> (the public URL may not work from this host; tunnel kept)`, then at most every 5 min `edge still unreachable: <err>`; tunnel stays open |
| `unreachable` -> `ok` | `ok` | log `edge reachable: <hostname> routes to this tunnel` |

Expose the state where the SDK has a tunnel object: `edgeState` /
`edge_state()` / `EdgeState` => `unknown` | `ok` | `unreachable`. The loop
must stop with the tunnel (no leaked thread/timer/task).

## Test every SDK must gain

`tests/edge_probe.*` in the SDK's own test style (see the `hello_version.*`
siblings), driven by `sdks/testtools/edge-common.sh`:

```sh
. "$(dirname "$0")/../../testtools/edge-common.sh"
edge_start          # -> $EDGE_WS (ws url), $EDGE_URL (fake edge), $EDGE_CTRL, $EDGE_HITS
...                 # cases below
edge_stop
```

Shorten the interval for the test (option or `ETUNNEL_EDGE_PROBE_INTERVAL_MS`
when the SDK is env-configured). Cases, each printing PASS/FAIL and failing
the script on any FAIL:

1. default answer (200 + marker): state becomes `ok`, tunnel still open, `edge_hits` >= 1
2. `echo "status=404" > "$EDGE_CTRL"`: tunnel closes within 5 s with reason `edge lost tunnel`
3. fresh tunnel, `echo "mark=0" > "$EDGE_CTRL"`: state `unreachable` after >= 2 hits and the tunnel stays open for 1 s; then `echo "mark=1" > "$EDGE_CTRL"`: state returns to `ok`
4. if cheap: `echo "down=1" > "$EDGE_CTRL"` (listener closes) -> `unreachable`, tunnel open

The fixture's welcome `url` already points at the fake edge, so no override is
needed unless the case is about the override itself. Offline only.

## Host header parity (second item)

The Go SDK sets the local request's `Host` header to the `X-Forwarded-Host`
value so the local app sees its public host (absolute URLs, Origin checks).
Where this SDK's HTTP client allows overriding `Host`, do the same (keep the
`X-Forwarded-Host` header too) and add a test asserting the local backend saw
`Host == <public host>`. Where the client forbids it (`fetch`: Node/TS/Deno;
`java.net.http`: Java/Kotlin/Scala/Clojure; browser runtimes) do NOT swap HTTP
stacks - state in that SDK's README that apps must read `X-Forwarded-Host`,
and say so in the report.
