# Burrow <-> etunnel: partner integration for short domains

Status: v1 contract (2026-12-12). etunnel implements it in `server/partner*.go`;
Burrow implements its own side (IAP products, UI, backend forwarding).
Any change to a request/response shape below is a v2 and must be agreed by both.

## Decisions

- Short domains stay periodic, with the lifecycle etunnel already has: a purchase
  is one unit of a name length (1-3 characters) -> the owner picks a name ->
  the record expires -> renewal is a new purchase in the last 5 days -> a refund
  revokes the unit at once (`server/short_domain.go`).
- Burrow sells the purchase as its own in-app purchase, in Burrow's App Store
  Connect record, at a price Burrow chooses. etunnel maps each Burrow product to
  one of its `short-domain-1/2/3` targets.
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

Targets are `short-domain-1`, `short-domain-2`, `short-domain-3`. Apple root
certificates, the App Store Server API cross-check key and the sandbox allow list
(`APPLE_IAP_SANDBOX_EMAILS`) are shared with etunnel's own in-app purchases.

## Endpoints

Base URL is etunnel's public base URL (`https://t.etun.uk` in production).

### 1. `POST /api/partner/v1/accounts` - find or create the account

Call it when the user enters the short-domain feature, and always before a
purchase is verified (Burrow links accounts lazily, for data minimisation:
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
  existed (etunnel app, web) keeps its own origin and `created` is `false`.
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
- `400`: bad signature, unknown product, or a transaction for another app.
- `403`: a sandbox transaction for an account that is not on the sandbox list.
- `409` `{ "code": "short_domain_sold_out" }`: every name of that length is
  taken. The purchase is NOT consumed: keep the StoreKit transaction unfinished
  and retry (etunnel then applies it as soon as a name is released).
- `502`: the App Store cross-check is unavailable; keep the transaction
  unfinished and retry.
- Applying the same transaction id twice applies it once.
- Finish the StoreKit transaction only after a `200`.

### 5. `POST /api/partner/v1/apple/notifications` - forwarded App Store notifications

Burrow's App Store Server Notifications URL stays on Burrow's backend. Burrow
forwards the notifications whose transaction's product is one of its mapped
short-domain products (notifications for Burrow's other products are not
forwarded):

```json
{ "subject": "<Apple user id of the buyer, if known>",
  "signedPayload": "<the JWS from Apple>" }
```

Response `200` `{ "ok": true, "handled": false }`, or `{ "ok": true,
"handled": true, "status": "revoked" }` when a refund revoked a short-domain unit.

- etunnel verifies the JWS with Apple's roots and requires Burrow's bundle id.
- The account is resolved by `subject`, else by the transaction's
  `appAccountToken`.
- Types that do not concern Burrow's mapped products are `handled: false`.
- `400`: invalid payload or another app's bundle. Repeats are no-ops.

### 6. `GET /api/partner/v1/domains/availability?name=foo`

```json
{ "name": "foo", "len": 3, "valid": true, "available": true, "reason": "",
  "stock": { "total": 47952, "taken": 120, "remaining": 47832, "soldOut": false } }
```

- `valid`: `a-z`, `0-9`, `-`, no leading or trailing hyphen.
- `reason`: `""` | `invalid` | `not_short` | `reserved` | `taken`. `not_short`
  means longer than 3 characters: Burrow sells only 1-3 character names.
- `available` means free right now. It reserves nothing; bind the name with
  `POST /api/me/domain` after the purchase.
- `stock` is the inventory of the name's length (when the name is 1-3
  characters), otherwise omitted.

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
(`1`, `2` or `3`; default `3`), `count` defaults to 12 (max 50). Nothing is
reserved; Burrow can also generate its own candidates and check each with
endpoint 6.

## Using the purchase (existing etunnel endpoints, `Authorization: Bearer <apiKey>`)

| call | purpose |
|---|---|
| `POST /api/me/domain` `{"domain":"foo"}` | bind an unpicked unit to a name |
| `DELETE /api/me/domain` | remove the name (kept reserved for its owner until expiry) |
| `POST /api/me/domain/renew` | arm a renewal in the renewal window |
| `GET /api/me` | `shortDomainRecords` (length, name, expiry, state) and the stock |

- Tunnel: etunnel Swift SDK `connect(token: apiKey, subdomain: "foo")`.
- A name serves one live tunnel at a time; a second tunnel asking for the same
  name is closed with `subdomain taken`.
- A domain bought in the etunnel app or on the web is on the same account, so it
  works in Burrow as soon as it has a name (bind it with `POST /api/me/domain`).

## Recommended flow in Burrow

1. The user opens the short-domain feature -> `POST /api/partner/v1/accounts`;
   keep `apiKey` and `appAccountToken`. Repeat the call whenever the key is
   needed again.
2. Show availability (`availability`, `stock`, `suggest`) before the paywall.
3. Buy Burrow's product with `.appAccountToken(appAccountToken)`.
4. `POST /api/partner/v1/apple/verify`; finish the StoreKit transaction after a
   `200` only. On `409`/`502` keep it unfinished and retry.
5. `POST /api/me/domain` to bind the chosen name, then
   `connect(token: apiKey, subdomain: name)`.
6. Renewal is one more purchase of the same product inside the renewal window.
7. Forward the App Store Server Notifications for Burrow's short-domain products
   to endpoint 5. Answer Apple with a non-2xx when a forwarding fails, so Apple
   retries; both sides are idempotent.
8. Account deletion in Burrow -> `DELETE /api/partner/v1/accounts/apple/{subject}`;
   on `409` unlink locally only.

## etunnel deployment notes (owner)

- One schema addition, applied at startup like the other column migrations:
  `ALTER TABLE accounts ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT ''`.
  It must round-trip through the Postgres poll, otherwise a Burrow-origin account
  loses its origin within seconds.
- Set `PARTNER_BURROW_TOKEN` (32+ random bytes) and `PARTNER_BURROW_PRODUCTS`;
  add the Burrow sandbox testers to `APPLE_IAP_SANDBOX_EMAILS`.
- The etunnel app needs no change.
