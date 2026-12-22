# etunneld multi-instance deployment

One binary, three cluster modes - pick per environment. The resume-token
design makes client failover free: any instance can validate a reconnecting
SDK (shared `SESSION_SECRET`) and hand back the same subdomain, so visitors
never see the switch.

## Architecture

```mermaid
graph TB
    subgraph "Shared services"
        PG[(Postgres<br/>accounts + claims)]
        RD[(Redis<br/>global counters<br/>+ routing table)]
    end

    subgraph "etunneld instances"
        I1["instance 1"]
        I2["instance 2"]
        I3["instance N"]
    end

    SDK["SDK client<br/>(resume token)"] -->|any instance| LB

    subgraph "Edge"
        LB["LB (L4 or L7)"]
        V["visitor<br/>https://sub.domain"]
    end

    V -->|HTTPS| LB
    LB --> I1
    LB --> I2
    LB --> I3

    I1 & I2 & I3 --> PG
    I1 & I2 & I3 --> RD

    I1 <-.->|gossip / leases| I2
    I2 <-.->|gossip / leases| I3
```

### Mode B: mesh (gossip + cross-peer forward)

```mermaid
flowchart LR
    V["visitor"] -->|wrong node| I2["instance 2"]
    I2 -->|"router.Lookup(sub)<br/>= instance 1"| FW["Forward()"]
    FW -->|"HTTP + Host header<br/>X-Etunnel-Forward"| I1["instance 1 (owner)"]
    I1 -->|serve tunnel| L["localhost"]
    V -.->|right node| I1

    I1 <-.->|"memberlist gossip<br/>claim / release / snapshot"| I2
```

### Mode A: sticky (Redis routing table + L7 LB)

```mermaid
flowchart LR
    V["visitor"] -->|Host: sub.domain| LB["L7 LB<br/>(nginx / traefik)"]
    LB -->|"read et:route:sub<br/>= instance 1"| I1["instance 1 (owner)"]
    LB -.->|"stale / unknown<br/>any instance"| I2["instance 2"]
    I1 -->|serve tunnel| L["localhost"]

    I1 -->|"SET et:route:sub<br/>= addr (15s TTL)"| RD[(Redis)]
    I1 -->|"heartbeat 5s<br/>renew lease"| RD
```

### Client failover (both modes)

```mermaid
sequenceDiagram
    autonumber
    participant SDK as SDK client
    participant I1 as Instance 1 (dies)
    participant I2 as Instance 2
    participant V as Visitor

    SDK->>I1: tunnel active (sub = quiet-frog-42)
    I1-->>SDK: welcome + resumeToken (HMAC)
    Note over I1: process dies / SIGTERM

    SDK->>SDK: connection lost, backoff 500ms
    SDK->>I2: hello {resume: resumeToken}
    Note over I2: HMAC verifies with shared SESSION_SECRET
    I2-->>SDK: welcome {subdomain: quiet-frog-42}
    Note over SDK,V: same URL, zero client-side change

    V->>I2: https://quiet-frog-42.domain
    I2->>SDK: forwarded request
    SDK-->>V: response
```

## Modes

| Mode | env | Routing | Best for |
|---|---|---|---|
| single | `ETUNNEL_CLUSTER=single` (default) | local registry | today's single node; zero behavior change |
| mesh | `ETUNNEL_CLUSTER=mesh` | gossip + cross-peer forward | Docker Compose, k3s/k8s StatefulSet, bare metal behind any L4 LB |
| sticky | `ETUNNEL_CLUSTER=sticky` | Redis routing table (`et:route:<sub>`, TTL lease) | L7 LB that can read Redis (nginx lua / traefik plugin) |

## Shared services

- `ETUNNEL_PG_DSN` - accounts in Postgres (auto-migrated schema, 5s poll). Without it: local JSON store (single writer only).
  - The same DSN also enables the session audit ledger (`sessions` table). If Postgres is unreachable at startup the ledger degrades to journal-only - the process keeps serving, logs a `WARN session ledger ... DEGRADED` line and retries every 30s; audit rows written meanwhile are lost (counted on `/stats` as `ledger_failed_total`, `ledger_reconnects` counts recoveries, `ledger_mode` is `pg` | `journal-only` | `off`). Pass `-ledger-strict` (or `ETUNNEL_LEDGER_STRICT=1`) to abort startup instead (#407).
- `ETUNNEL_REDIS_URL` - exact global per-IP / per-account limits. Without it: per-instance limits.
- `SESSION_SECRET` - required in any multi-instance mode: signs session cookies AND resume tokens.
- `ETUNNEL_ADVERTISE` / `ETUNNEL_JOIN` - mesh only; gossip port is advertise+100 (or `ETUNNEL_GOSSIP_PORT`).
- `ETUNNEL_MESH_SECRET` - **required for mesh**: shared key that authenticates gossip (startup fails closed without it). Generate with `openssl rand -hex 32`.
- Peer forwarding is plain HTTP on the advertise port. Two safe layouts:
  run the nodes with `-tls-mode=http` behind a TLS-terminating L7 proxy, or
  keep the public TLS listener and add `-internal-addr <host:port>` (env
  `ETUNNEL_INTERNAL_ADDR`), pointing `ETUNNEL_ADVERTISE` at that port. The
  internal listener accepts only requests carrying `X-Etunnel-Forward` and
  serves only tunnel hosts - never the portal/admin surface. The marker is
  HMAC-signed with `ETUNNEL_MESH_SECRET` (or `SESSION_SECRET` when no mesh
  secret is set), so a forged header is ignored even on a public plain port.

## Minimum infrastructure per mode

### single

| Requirement | Why |
|---|---|
| 1 host, 1 port (443) | the whole server |
| writable disk for JSON + ACME | accounts + certs |
| _nothing else_ | zero external dependencies |

### mesh

| Requirement | Why |
|---|---|
| each instance reachable from peers on `advertise` port (plain HTTP, `-internal-addr` recommended) + gossip `ETUNNEL_GOSSIP_PORT` (TCP+UDP) | forwarding + membership; TLS stays on the public listener |
| a seed address (`ETUNNEL_JOIN`) for instances 2..N | join the gossip cluster |
| **Postgres** (recommended) | accounts across instances; without it each instance keeps its own JSON file = accounts only exist on the node that created them |
| **Redis** (recommended) | exact global limits; without it limits are per-instance (N replicas = N x the cap) |
| `SESSION_SECRET` (required) | resume tokens must verify on any instance |
| `ETUNNEL_MESH_SECRET` (required) | authenticates the gossip keyring (fail-closed) |
| any L4 load balancer (round-robin is fine) | wrong landing is corrected by internal forwarding |

### sticky

| Requirement | Why |
|---|---|
| **Redis** (required) | the routing table lives there |
| **L7 load balancer that reads Redis** (nginx + lua, traefik plugin, or a custom sync loop) | routing decision is made by the LB, not the instances |
| **Postgres** (recommended) | same as mesh |
| `SESSION_SECRET` (required) | same as mesh |
| instances do NOT need to reach each other | the LB routes directly |

### Helm chart

`deploy/helm/etunnel` renders the mesh StatefulSet. The chart fails the
install (instead of starting a broken cluster) when `cluster.sessionSecret` or
`cluster.meshSecret` is missing, or when `storage.pgDSN` is empty with
`replicaCount > 1`:

```sh
helm install etunnel deploy/helm/etunnel \
  --set cluster.sessionSecret=$(openssl rand -hex 32) \
  --set cluster.meshSecret=$(openssl rand -hex 32) \
  --set storage.pgDSN='postgres://user:pass@db:5432/etunnel' \
  --set domain=t.example.com
```

Pods serve plain HTTP (`-tls-mode=http`) behind the ingress; terminate TLS
there. Leave `trustForwardedFor: true` (the chart default) only when that
ingress overwrites the forwarded headers. The chart mounts a PVC at
`/var/lib/etunnel` (accounts.json, certs).

## Limitations and failure behavior

### Both modes

- **PG down**: instances keep serving from their in-memory cache (loaded at
  boot + 5s poll). New account creation fails until PG returns; existing
  tunnels and lookups keep working. Writes made while PG is down are lost
  (no write-behind queue).
- **SESSION_SECRET rotation**: all OAuth sessions and outstanding resume
  tokens invalidate. Users log in again; reconnecting SDKs get a new random
  subdomain (in-flight links break until re-shared). Plan rotations.
- **JSON store + replicas**: never combine. JSON is single-writer; with
  mesh + JSON each node has its own account universe.
- **Limits without Redis**: per-instance. `max-tunnels-per-ip 5` across
  3 instances allows up to 15 from one IP; the /24 burst rate
  (`max-tunnels-per-ip24-min`) multiplies the same way.
- **Anonymous per-IP counter leak**: an instance killed with SIGKILL (not
  SIGTERM) leaves its Redis counter entry behind; it expires only via the
  TTL (set by the harness) or manual cleanup. SIGTERM drains cleanly.

### mesh

- **Gossip convergence window**: a brand-new tunnel is invisible to peers
  for up to ~1s (direct claim message) or ~10s (rebroadcast) if the direct
  message is lost. A visitor hitting another node in that window gets a 404
  until convergence. Mitigated by the rebroadcast; not eliminated.
- **Network partition**: two partitions each hand out the same random
  subdomain with probability ~0 (adjective-noun-nn space). Custom
  subdomain claims are registry-local in this version — a partition can
  give the same CUSTOM subdomain to two clients. Do not run mesh across a
  partition-prone WAN without sticky+PG.
- **Forwarding adds one hop**: a misrouted visitor request pays one
  extra internal hop (~1ms LAN). Steady state >99% of requests land
  directly on the owner.
- **Memberlist port**: gossip needs TCP **and** UDP on advertise+100. Docker
  `EXPOSE`/k8s Service must include the UDP port (the Helm chart does).

### sticky

- **LB is the single routing brain**: if the LB cannot read Redis, routing
  breaks entirely. This is the operational cost of the mode.
- **Lease granularity**: a route lives 15s without a heartbeat. A stopped
  (SIGKILL) instance's subdomains accept misrouted traffic for up to 15s
  before the lease expires; the SDK reconnect fixes it client-side.
- **No cross-instance forwarding loop protection needed** (the LB routes
  directly), but the shared Forward method is still available for mixed
  deployments - the `X-Etunnel-Forward` loop guard applies.

### Known non-goals (v1 of the cluster layer)

- No automatic leader election (none needed - every instance is equal).
- No multi-region replication of Postgres/Redis - single PG/Redis is the
  write ceiling. For geo-redundancy, run independent clusters per region.
- Custom subdomain uniqueness across instances is **not** enforced by a
  distributed lock in this version (see mesh partition note above).
- Session (tunnel) state is never migrated between instances; recovery is
  always client-side reconnect via resume token.

## Verified deployments

| Environment | Artifact | Evidence |
|---|---|---|
| Docker Compose | `deploy/docker-compose.yml` (3 nodes + PG + Redis) | SDK->node1, visitors on ANY node get `CLUSTER-FINAL` |
| k3s | `deploy/helm/etunnel` (StatefulSet, 3 pods) | same via ClusterIP, `K3S-CLUSTER-OK` x3 |
| Bare metal | `deploy/systemd/etunneld-cluster@.service` x3 on one host | same over loopback, `200` x3 |

## Scaling notes

- Horizontal: `kubectl scale sts` / add `systemctl enable etunneld-cluster@N` / compose `--scale`; mesh converges in seconds.
- Rolling updates: `/healthz` flips to 503 on SIGTERM (Drain) before sessions close; SDKs reconnect to a surviving peer with the same URL.
- Limits: with Redis the per-IP cap is global (a shared IP cannot open N x replicas tunnels).
- A dead instance's subdomains: mesh re-broadcasts ownership and leases (sticky) expire; clients re-land on any peer.
