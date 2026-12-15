# Burrow <-> etunnel: partner integration for sold subdomains

Status: v1 contract (2026-12-12), amended the same day for fixed subdomains
(the `custom-domain` target): no request or response shape changed - one
target and the rules under "Fixed subdomains" were added. etunnel implements
it in `server/partner*.go`; Burrow implements its own side (IAP products, UI,
backend forwarding).
Any change to a request/response shape below is a v2 and must be agreed by both.

## Decisions

- Short domains stay periodic, with the lifecycle etunnel already has: a purchase
  is one unit of a name length (1-3 characters) -> the owner picks a name ->
  the record expires -> renewal is a new purchase in the last 5 days -> a refund
  revokes the unit at once (`server/short_domain.go`).
- Burrow sells the purchase as its own in-app purchase, in Burrow's App Store
  Connect record, at a price Burrow chooses. etunnel maps each Burrow product to
  one of its targets: `short-domain-1/2/3`, or `custom-domain`.
- Burrow also sells **fixed subdomains** - a name of 4-63 characters, at a lower
  price - as the `custom-domain` target: the same lifecycle, without a stock
  (see "Fixed subdomains" below).
- Identity: etunnel matches an account by `(provider, subject)` first and only
  then by email (`oauthFindOrCreate` in `server/auth.go`, the path Sign in with
  Apple already uses). The same Apple ID is therefore the same etunnel account in
  Burrow and in the etunnel app. There is no account merge.
- Accounts created through Burrow carry `source = "burrow"`. Deleting a Burrow
  account deletes the etunnel account only when it is a Burrow-origin account
  with nothing etunnel-native on it.
- Burrow's LLM subscription is not synced to etunnel.
- The user never sees etunnel: no etunnel screen, no etunnel login, no jump to
  another app. The purchase unlocks a feature inside Burrow, so it is Burrow's
  own in-app purchase under App Review Guideline 3.1.1.

## Authentication

Every partner request carries `Authorization: Bearer <PARTNER_BURROW_TOKEN>` and,
for requests with a body, `Content-Type: application/json`. A missing or wrong
token is `401`. The token identifies the partner; only `burrow` exists.

The partner API is server-to-server only: the token never reaches a device.
`availability`, `stock` and `suggest` are proxied by Burrow's backend. The only
credential on the device is the account's etunnel `apiKey`.

etunnel configuration (owner side, `server/partner.go`):

| env | meaning | default |
|---|---|---|
| `PARTNER_BURROW_TOKEN` | bearer token; empty disables the partner API | - |
| `PARTNER_BURROW_BUNDLE_ID` | bundle id of Burrow's iOS app | `dev.burrow.Burrow` |
| `PARTNER_BURROW_PRODUCTS` | `product:target;product:target` | - |

Targets are `short-domain-1`, `short-domain-2`, `short-domain-3` and
`custom-domain`. A target that is not one of them is refused at startup and
logged. Apple root
certificates, the App Store Server API cross-check key and the sandbox allow list
(`APPLE_IAP_SANDBOX_EMAILS`) are shared with etunnel's own in-app purchases.

## Fixed subdomains (`custom-domain`)

A fixed subdomain is sold exactly like a premium short one, with two
differences: the name is 4-63 characters long, and it is never sold out.

| | short (`short-domain-N`) | fixed (`custom-domain`) |
|---|---|---|
| name | exactly N characters, 1-3 | 4-63 characters |
| one purchase | one name, 30 days | one name, 30 days |
| renewal | last 5 days, +30 days from the old expiry | same |
| refund / expiry | unit and name released at once / at the expiry; a tunnel serving the name is closed in the same step | same |
| stock | finite per length (`409 short_domain_sold_out`) | none: always available |
| per account | one name per purchase bought | one name per purchase bought |

- Both kinds can be held at the same time; there is no other limit than what
  was bought.
- A sold name - short or fixed - is **not** one of the plan's own custom
  domains: buying one leaves the plan quota as it was (a free account still
  has its own name to add), and the plan quota never pays for a bought one.
- What a purchase does not change is the plan's limit on custom-subdomain
  tunnels that are **online at the same time** (default plans: free and
  Starter 1, Pro 5).
  A user who owns a short and a fixed name connects with one of them at a time.
- Inside etunnel itself (its app and website) a 4-63 character name within the
  plan quota is free, as before. What Burrow sells is a unit that stands on its
  own for 30 days.

## Endpoints

Base URL is etunnel's public base URL (`https://t.etun.uk` in production). A
purchased name is served under that host, see "Using the purchase" below.

### 1. `POST /api/partner/v1/accounts` - find or create the account

Call it when the user enters the subdomain feature (short or fixed), and
always before a purchase is verified (Burrow links accounts lazily, for data
minimisation:
someone who only uses other Burrow features is never sent to etunnel). The
call is idempotent.

Request:

```json
{ "provider": "apple", "subject": "<Apple user id, credential.user>",
  "email": "<optional>", "name": "<optional>" }
```

`subject` is Apple's `credential.user`, the identity Burrow's backend already
keys its sessions on. It is stable for one Apple ID across the apps of one
developer team, so it is the same value the etunnel app signs in with.

Pass `email` only when Apple verified it (first authorization); otherwise omit it
and etunnel uses `<subject>@users.noreply.apple.com`. Never send an address the
user typed.

Response `200`:

```json
{ "apiKey": "et_...", "appAccountToken": "0D4F...",
  "email": "...", "tier": "free", "source": "burrow", "created": true }
```

- `created` is `true` on the first call for this subject.
- `source` is `burrow` for accounts created here. An account that already
  existed (etunnel app, web) keeps its own origin, `created` is `false` and the
  field is absent.
- `apiKey` is the account's etunnel API key: the tunnel's token and the
  `Authorization: Bearer` for the "using the purchase" endpoints below.
- `appAccountToken` is the stable UUID to pass as StoreKit `appAccountToken` on
  every domain purchase.

### 2. `GET /api/partner/v1/accounts/apple/{subject}` - look up

Same body as above with `created: false`; `404` when the subject has no account.

### 3. `DELETE /api/partner/v1/accounts/apple/{subject}` - account deleted in Burrow

- `204`: the etunnel account is deleted (its live tunnels are closed first).
- `404`: no account for this subject.
- `409` `{ "error": "...", "code": "has_etunnel_data" }`: the account is not of
  Burrow origin, or it holds etunnel-native assets (a paid tier from another
  channel, passkeys, an App Store link from etunnel's own bundle). Nothing is
  deleted; Burrow only unlinks locally.

### 4. `POST /api/partner/v1/apple/verify` - a Burrow purchase

Request:

```json
{ "subject": "<Apple user id of the buyer>",
  "signedTransaction": "<StoreKit 2 JWS>" }
```

The account must exist (call endpoint 1 first), else `404`.

Response `200`:

```json
{ "ok": true, "productId": "dev.burrow.domain.3", "productType": "Consumable",
  "environment": "Production", "status": "active",
  "entitlement": "short-domain-3", "expiresAt": "2027-01-12T00:00:00Z" }
```

- The transaction is verified against Apple's roots, cross-checked with the App
  Store Server API and must be for Burrow's bundle and a mapped product.
- `entitlement` is the target the purchase applied: `short-domain-N` or
  `custom-domain`. `expiresAt` is the record's expiry (absent when the
  transaction had been applied before).
- `400`: bad signature, unknown product, or a transaction for another app.
- `403`: a sandbox transaction for an account that is not on the sandbox list.
- `409` `{ "code": "short_domain_sold_out" }`: every name of that length is
  taken (short targets only - a fixed subdomain is never sold out). The
  purchase is NOT consumed: keep the StoreKit transaction unfinished
  and retry (etunnel then applies it as soon as a name is released).
- `502`: the App Store cross-check is unavailable; keep the transaction
  unfinished and retry.
- Applying the same transaction id twice applies it once.
- Finish the StoreKit transaction only after a `200`.

### 5. `POST /api/partner/v1/apple/notifications` - forwarded App Store notifications

Burrow's App Store Server Notifications URL stays on Burrow's backend. Burrow
forwards the notifications whose transaction's product is one of its mapped
subdomain products, short or fixed (notifications for Burrow's other products
are not forwarded):

```json
{ "subject": "<Apple user id of the buyer, if known>",
  "signedPayload": "<the JWS from Apple>" }
```

Response `200` `{ "ok": true, "handled": false }`, or `{ "ok": true,
"handled": true, "status": "revoked" }` when a refund revoked a purchased
subdomain (record and name). The tunnel serving that name is closed in
the same step: the client reads the bye reason `purchased subdomain
refunded`, and a reconnect asking for the name is refused - it is on sale
again.

- etunnel verifies the JWS with Apple's roots and requires Burrow's bundle id.
- The account is resolved by `subject`, else by the transaction's
  `appAccountToken`.
- Types that do not concern Burrow's mapped products are `handled: false`.
- `400`: invalid payload or another app's bundle. Repeats are no-ops.

### 6. `GET /api/partner/v1/domains/availability?name=foo`

```json
{ "name": "foo", "len": 3, "valid": true, "available": true, "reason": "",
  "target": "short-domain-3",
  "stock": { "total": 47952, "taken": 120, "remaining": 47832, "soldOut": false } }
```

```json
{ "name": "my-app", "len": 6, "valid": true, "available": true, "reason": "",
  "target": "custom-domain" }
```

- `valid`: 1-63 characters of `a-z`, `0-9`, `-`, no leading or trailing hyphen.
- `reason`: `""` | `invalid` | `reserved` | `taken`. A name longer than 3
  characters is a fixed subdomain: it used to answer `not_short` and is now
  answered like any other.
- `taken` is a name registered on an account. `reserved` is a name nobody
  can buy. Two kinds answer alike:
  - one the service keeps (`server/reserved_names.go`): `www`, `api`, `mail`,
    `login`, `billing`, the developer's product names, or any name with one of
    those product names as a hyphen-separated part (`etunnel-cli`). A trailing
    run of digits frees nothing (`www2`). `valid` stays the character rule
    alone;
  - one its buyer removed while the purchase still runs: it stays theirs
    until the expiry.
- A kept name is never for sale. `POST /api/me/domain` answers
  `403 subdomain_reserved` for it, suggestions never include it, and in
  `stock` it is part of `total` and never part of `remaining`. A purchase
  made before a name was kept still restores and renews it.
- `target`: the target that buys the name - `short-domain-N` for 1-3
  characters, `custom-domain` for 4-63.
- `available` means free right now. It reserves nothing; bind the name with
  `POST /api/me/domain` after the purchase.
- `stock` is the inventory of the name's length (when the name is 1-3
  characters), otherwise omitted: a fixed subdomain has none. `total` is
  every name of the length; `total - remaining` is what cannot be bought -
  sold, or kept by the service.

### 7. `GET /api/partner/v1/domains/stock`

```json
{ "lens": { "1": { "total": 36,    "taken": 9,  "remaining": 27,    "soldOut": false },
            "2": { "total": 1296,   "taken": 41, "remaining": 1255,  "soldOut": false },
            "3": { "total": 47952,  "taken": 120,"remaining": 47832, "soldOut": false } } }
```

### 8. `GET /api/partner/v1/domains/suggest?seed=burrow&count=12&len=3`

```json
{ "suggestions": [ { "name": "brr", "len": 3 }, { "name": "brw", "len": 3 } ] }
```

Deterministic candidates derived from the seed (and from common syllables when
the seed is too short), all valid and available at call time. `len` is optional
(`1` to `20`; default `3`), `count` defaults to 12 (max 50), `seed` is at most
100 characters. Beyond what it returns, names are typed by the user, not
generated: Burrow can generate its own candidates and check each with
endpoint 6. Nothing is reserved.

## Using the purchase (existing etunnel endpoints, `Authorization: Bearer <apiKey>`)

The name is served at `https://<name>.` followed by the base URL's host:
`https://mycheck.t.etun.uk` in production. `etun.uk` on its own hosts only the
website and the tunnel server (`t`); `<name>.etun.uk` does not exist. No DNS
record is created per name - everything under the base URL's host is covered
by one wildcard record and one wildcard certificate.

| call | purpose |
|---|---|
| `POST /api/me/domain` `{"domain":"foo"}` | bind an unpicked unit (short or fixed) to a name |
| `DELETE /api/me/domain/{domain}` | remove the name (kept reserved for its owner until expiry). The name is part of the path; without it the call answers `400 domain required` |
| `POST /api/me/domain/renew` `{"domain":"foo"}` | arm a renewal in the renewal window (`409` before it opens) |
| `GET /api/me` | `shortDomains` (1-3 characters) and `customDomains` (4-63): name, expiry, state |

- An unpicked unit has no `name` yet. A fixed one is listed under
  `customDomains` only: `shortDomains` never carries a name longer than 3
  characters.

- Tunnel: etunnel Swift SDK `connect(token: apiKey, subdomain: "foo")`.
- A name serves one live tunnel at a time; a second tunnel asking for the same
  name is closed with `subdomain taken`.
- A domain bought in the etunnel app or on the web is on the same account, so it
  works in Burrow as soon as it has a name (bind it with `POST /api/me/domain`).

## Recommended flow in Burrow

1. The user opens the short-domain feature -> `POST /api/partner/v1/accounts`;
   keep `apiKey` and `appAccountToken`. Repeat the call whenever the key is
   needed again.
2. Show availability (`availability`, `stock`, `suggest`) before the paywall;
  `availability.target` says which product buys the typed name.
3. Buy Burrow's product with `.appAccountToken(appAccountToken)`.
4. `POST /api/partner/v1/apple/verify`; finish the StoreKit transaction after a
   `200` only. On `409`/`502` keep it unfinished and retry.
5. `POST /api/me/domain` to bind the chosen name, then
   `connect(token: apiKey, subdomain: name)`.
6. Renewal, in this order: `POST /api/me/domain/renew` (inside the window - the
   last 5 days), then one more purchase of the product. The purchase extends the
   armed record by 30 days from its old expiry. A purchase with nothing armed is
   a new unpicked unit, never a renewal.
7. Forward the App Store Server Notifications for Burrow's subdomain products
   (short and fixed) to endpoint 5. Answer Apple with a non-2xx when a
   forwarding fails, so Apple retries; both sides are idempotent.
8. Account deletion in Burrow -> `DELETE /api/partner/v1/accounts/apple/{subject}`;
   on `409` unlink locally only.

## etunnel deployment notes (owner)

- One schema addition, applied at startup like the other column migrations:
  `ALTER TABLE accounts ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT ''`.
  It must round-trip through the Postgres poll, otherwise a Burrow-origin account
  loses its origin within seconds.
- Set `PARTNER_BURROW_TOKEN` (32+ random bytes) and `PARTNER_BURROW_PRODUCTS`,
  one entry per Burrow product, for example
  `dev.burrow.domain.1:short-domain-1;dev.burrow.domain.2:short-domain-2;dev.burrow.domain.3:short-domain-3;dev.burrow.domain.fixed:custom-domain`;
  add the Burrow sandbox testers to `APPLE_IAP_SANDBOX_EMAILS`.
- Production (t.etun.uk) runs this since 2026-12-13 (`da32943`), with the
  partner API enabled and the four products above mapped. It has
  `APPLE_IAP_SANDBOX_EMAILS=*`, so sandbox purchases from Burrow test builds
  are accepted there as well. etunnel has no separate test environment:
  integration runs against production with sandbox purchases, and the test
  accounts can be removed with `DELETE /api/partner/v1/accounts/apple/{subject}`.
- The token lives in the server's `/etc/etunnel/billing.env`, in
  `~/.etunnel/partner-burrow.token` on the owner's machine, and in Burrow's
  environments as the secret `burrow-etunnel`: its test cluster now, its
  production environment at launch. Burrow's standby host (Hostinger) gets
  the same token, so that it can sell during a failover - the owner agreed
  to that on 2026-12-13. Its value never goes into a repository or a chat
  message; hand over the file. Rotating it is one restart: write the new
  value to the server, restart, and Burrow updates every environment from
  the new file. The old token stops working at the restart, with no overlap,
  so agree on a moment first; rotate as well as soon as any host that holds
  the token may have been exposed. Requests with the old token answer 401.
- The etunnel app needs no change. Its lists and the web portal show 1-3
  character purchases only; a fixed subdomain is bought and managed in Burrow.
