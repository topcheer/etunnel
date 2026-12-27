# etunnel for iOS (companion app)

Account/subscription manager for etunnel: plan, quotas, in-app purchases
(Apple IAP), live tunnels, their stats, push notifications. The app never
opens a tunnel itself (iOS suspends background apps); it talks to the
server's `/api/me*` endpoints. **Sign in with Apple is the only login**
(App Review guideline 4.8): the server maps the Apple identity to the etunnel
account and returns its API key, which the app keeps in the keychain as the
`Authorization: Bearer` credential - nobody types a key or an email.

## Layout

- `project.yml` - xcodegen spec; the generated `etunnel.xcodeproj` is ignored.
- `etunnel/` - SwiftUI sources (`Model/APIClient.swift`, `Store/`, `Account/`,
  `Home/`, `Tunnels/`, `Push/`), `Info.plist` (generated from project.yml),
  `etunnel.entitlements` (aps-environment, Sign in with Apple), `Resources/`
  (asset catalog with the 1024 icon rendered from `assets/icon.svg`,
  `PrivacyInfo.xcprivacy`).
- `Configuration/etunnel.storekit` - StoreKit test products mirroring the
  App Store Connect items; selected in the scheme so Xcode runs never hit
  the real store.
- `etunnelTests/` + `scripts/mock-api.py` - store flow tests against the
  StoreKit test environment and a local stand-in for `/api/me*`.
- `etunnelUITests/StoreScreenshotTests.swift` - opt-in App Store screenshot
  run; skipped unless `SCREENSHOT_DIR` is set.
- `scripts/release-testflight.sh` - archive + upload to App Store Connect.
- `scripts/exportOptions.plist` - manual signing, `destination: upload`.

## Build locally

```sh
xcodegen generate
open etunnel.xcodeproj
```

## TestFlight

```sh
./scripts/release-testflight.sh <build-number>
```

The marketing version is `MARKETING_VERSION` in `project.yml` (override for
one run with `VERSION=`). Bump it there before the first build of a release:
App Store Connect closes a version train once it is approved (`Invalid
Pre-Release Train`), and a build only attaches to an App Store version that
carries the same string. Current release: 1.0.2 (build 10, 2026-12-26) - the
free plan's lifetime reads 150 minutes. App Store live 2026-12-27 (owner
released it at 21:5x CST; ASC `READY_FOR_SALE`). Before it: 1.0.1 (build 9,
2026-12-09) - short subdomains kept as records with restore and renew.

Signing is manual: team `EGZFS7M525`, distribution certificate "Apple
Distribution: Junjun Zhang", profile "etunnel AppStore 2026-12" (App Store,
bundle `dev.ggcode.etunnel`, push + Sign in with Apple enabled). Recreate the
profile through the App Store Connect API when it expires (2027-10-19) and
update `scripts/exportOptions.plist` + `project.yml`.

## Sign in with Apple

`Account/SignInView.swift` is the app's only login. It generates a raw
nonce, sends Apple its SHA-256 (`request.nonce`) and posts the identity token
plus the raw nonce to `POST /api/auth/apple`; the server verifies the token
against Apple's JWKS and answers with the account's API key
(`APIClient.signInWithApple`). Overlapping authorization requests - a second
 tap while the system sheet is still opening - share one nonce: the
completion is not told which request it answers, and a per-request nonce
made the server reject the first request's token with "nonce mismatch".
The full name Apple delivers on the first
authorization is forwarded once. `Push/PushRegistration.swift` registers the
APNs device token with the signed-in account (`POST /api/me/devices`) and
removes it on sign-out; alert delivery is provisional (quiet Notification
Center, no permission prompt).

## In-app purchases

The Store tab sells the etunnel plans as Apple IAP. Product ids and their
server meaning (`APPLE_IAP_PRODUCTS`):

| StoreKit product id | Type | Server target |
|---|---|---|
| `etunnel.starter.monthly` | auto-renewable, 1 month | tier `starter` |
| `etunnel.pro.monthly` | auto-renewable, 1 month | tier `pro` |
| `etunnel.shortdomain.1` / `.2` / `.3` | consumable | `short-domain-1/2/3` |

Purchase flow (StoreKit 2): the app fetches the account's stable UUID from
`GET /api/me/appstore-token` and passes it as `appAccountToken`; every verified
transaction's JWS goes to `POST /api/billing/apple/verify` and is `finish()`ed
only after the server accepted it, so a purchase survives a server outage
(retried from `Transaction.unfinished` on next launch). Renewals arrive via
the App Store Server Notifications webhook (`POST /webhooks/appstore`) and
through `Transaction.updates` while the app runs. Sandboxed by StoreKit
Testing in Xcode (`Configuration/etunnel.storekit`); TestFlight uses the real
sandbox, which the server only accepts for etunnel accounts listed in
`APPLE_IAP_SANDBOX_EMAILS` (or every account while that list is `*`).

Sign in with Apple and the sandbox use two different Apple Accounts on
purpose. A native app can only offer Sign in with Apple for the iCloud user
signed in at the top of Settings, which has to be a regular Apple Account - a
sandbox tester cannot sign in there ("Upgrade Account Security" / wrong
password). Sandbox purchases use a separate slot, Settings > Developer >
Sandbox Apple Account (iOS 18+; Settings > App Store > Sandbox Account
before), and TestFlight purchases run in the sandbox with the Media &
Purchases account even without one. The two never have to match: the purchase
is tied to the signed-in etunnel account through `appAccountToken`.

What each environment proves against the production server:

- Simulator + `Configuration/etunnel.storekit`: purchases are signed by
  Xcode, not by the App Store, so the production server rejects them - use
  the mock API. Sign in with Apple itself is real once a regular Apple
  Account is signed in under Settings in the simulator.
- Simulator + Settings > Developer > Sandbox Apple Account: the slot exists
  (seen on iOS 27.2), but Apple documents the sandbox for devices only;
  untested here.
- Device + TestFlight: the real end to end - Sign in with Apple, a free
  sandbox purchase credited by the production server. That needs
  `APPLE_IAP_SANDBOX_EMAILS=*`, which has to stay that way through App
  Review: the reviewers buy in the sandbox with their own Apple Accounts.
- The full matrix: `deploy/RUNBOOK.md` section 7.

### Short subdomains (consumables)

The number in `etunnel.shortdomain.N` / `short-domain-N` is the **name
length** the purchase unlocks, not a quantity: one purchase lets the account
register **one** N-character name (`a.t.etun.uk`, `ai.t.etun.uk`, `dev.t.etun.uk`)
for 30 days, **in addition to** the plan's custom-subdomain quota. Shorter
names are rarer and cost more (1 char $2.99 > 2 chars $1.99 > 3 chars
$0.99 in the USA store; other storefronts show Apple's equalized price).
The Store rows spell this out with an example name, because "1 costs more
than 3" reads as reversed otherwise.

**Inventory.** The supply is finite by construction - 36 one-, 1,296 two-
and 47,952 three-character names (`[a-z0-9-]`, no edge hyphen) - and each
purchase takes one unit: a registered name, a removed name that is still
reserved, or a purchase whose name is not picked yet. `/api/me` reports it as
`shortDomainStock`
(`{"1": {total, remaining}, ...}`); the Store caption shows what is left
and a sold-out length has no buy button. A few names the service keeps
(`www`, `api`, `mail`, ... - `server/reserved_names.go`) are never for sale:
they are in `total` and never in `remaining`. The server enforces it on every
channel: checkout answers 409, the payment webhook 5xx (the provider
retries), and Apple's notification / the app's `/verify` leave the purchase
**unconsumed** - the app keeps the transaction unfinished and its next sync
applies it once a name is released (expiry and refund put units back).

Server side each purchase is a **record** on the account
(`Account.ShortDomains`, `shortDomains` in `/api/me`:
`{len, expiresAt, name?, released?, renewable?, renewalOpensAt?, renewing?}` -
live records only, soonest expiry first). They are persisted in Postgres as
the `short_domains` column; `paid_short` (`paidShort` in `/api/me`) stays
as the single-record mirror of the first record for rollbacks and is not
read for decisions. A grant that is not written is dropped by the store's
5s poll, which is exactly what happened to the first sandbox purchase
(consumed marker written, entitlement gone). `applyAppleConsumable` applies
check + grant + marker in one critical section: the webhook and the app's
`/verify` carry the same transaction within milliseconds.

**One purchase, one name.** The claim records the chosen name on its record
in the same critical section as the append, so a second name of that length
is another purchase (the 402 again).

**Removal, renewal, expiry.** Removing a short name keeps its record: the
name stays reserved for its owner until the expiry. The owner restores it
under Tunnels, or renews it - `POST /api/me/domain/renew {domain}` - in the
last five days: the purchase of its length that follows extends the same
record instead of adding one (a cancelled sheet: `DELETE
/api/me/domain/renew`), and `/verify` answers the record's new `expiresAt`
so the app shows the date. Only a held name is renewable; an unpicked
purchase just runs out. At the expiry the reaper drops record and name (a
renewal that was started but never paid keeps the record alive for 30
minutes only).

In the app: Home and Account list the live records (`Me.shortDomainRecords`,
one line each); Tunnels → Custom subdomains has one row per record - its
name or "Pick a N-character name", until when, Restore / Renew when they
apply - plus the add field, and every registered name has its own remove
(swipe, long-press menu, or the Edit button). A 1-3 character name without
a matching record answers 402 and the row offers the matching product;
buying it re-runs the add, so the user does not type the name twice. A full
plan quota answers 403 and the row offers the Store instead.

## Store screenshots

The store copy and the submission checklist are in `store-listing.md`.
Screenshots come from the app itself, on a 6.9-inch simulator (1320 x 2868,
the iPhone 6.9" size App Store Connect expects), signed in to the mock so the
email on Home and Account is `tester@example.com` and not a personal address:

```sh
python3 scripts/mock-api.py 8787 &          # a hosted test run leaves test-key in the keychain
TEST_RUNNER_SCREENSHOT_DIR=/tmp/etunnel-shots \
TEST_RUNNER_SCREENSHOT_API_URL=http://127.0.0.1:8787 \
xcodebuild test -project etunnel.xcodeproj -scheme etunnel \
  -destination 'platform=iOS Simulator,name=iPhone 18 Pro Max' \
  -only-testing:etunnelUITests/StoreScreenshotTests
```

The taps go through XCTest's automation: a simulator booted without a window
does not take `idb` taps. Without `SCREENSHOT_DIR` the test is skipped, so an
ordinary `xcodebuild test` still passes.

## Store flow tests

```sh
python3 scripts/mock-api.py 8787 &          # stand-in for t.etun.uk, key = test-key
xcodebuild test -project etunnel.xcodeproj -scheme etunnel \
  -destination 'platform=iOS Simulator,name=<sim>' -only-testing:etunnelTests
```

Hosted unit tests (`etunnelTests/StoreFlowTests.swift`) drive `APIClient` and
`StoreManager` with an `SKTestSession` on `Configuration/etunnel.storekit`, so
no purchase sheet or Apple ID is involved. Covered: rejected key / sign-in,
product load, the 402 for a premium name, Starter purchase (appAccountToken,
server verify, finish), consumable unlock, domain registration, a verify
outage leaving the transaction unfinished until the next sync, the notice
after an in-group upgrade, and a downgrade (Starter bought while Pro runs):
the StoreKit environment - levels as in App Store Connect, Pro = 1,
Starter = 2 - confirms the purchase at once but hands back the running Pro
transaction and records Starter as the renewal preference, so the account
stays Pro until the period ends and changes by itself when the Starter
transaction arrives with its renewal. That test runs ~30 s (accelerated
renewals). Each test resets the keychain and the mock account
(`POST /__mock/config {"reset": true}`).

`etunnelTests/AppleSignInTests.swift` covers the login itself: the token ->
API key exchange (keychain persistence across a relaunch, the returning-user
case without email/name), a mismatched nonce being rejected, and APNs device
registration/removal. The mock serves `POST /api/auth/apple` with the same
nonce rule but without the JWKS check - the real verification is covered by
`server/auth_apple_native_test.go` with self-signed ES256 tokens.
(`APIClient.signIn(key)` is compiled into Debug builds only, for these tests.)

The host app stays idle under XCTest (no bootstrap, no StoreKit listener) so
the test session is in place before the first StoreKit call.
