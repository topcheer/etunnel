# etunnel for iOS (companion app)

Account/subscription manager for etunnel: plan, quotas, in-app purchases
(Apple IAP), live tunnels, their stats, push notifications. The app never
opens a tunnel itself (iOS suspends background apps); it talks to the
server's API-key authenticated `/api/me*` endpoints.

## Layout

- `project.yml` - xcodegen spec; the generated `etunnel.xcodeproj` is ignored.
- `etunnel/` - SwiftUI sources (`Model/APIClient.swift`, `Store/`, `Account/`,
  `Home/`, `Tunnels/`), `Info.plist` (generated from project.yml),
  `etunnel.entitlements` (aps-environment), `Resources/` (asset catalog with the
  1024 icon rendered from `assets/icon.svg`, `PrivacyInfo.xcprivacy`).
- `Configuration/etunnel.storekit` - StoreKit test products mirroring the
  App Store Connect items; selected in the scheme so Xcode runs never hit
  the real store.
- `etunnelTests/` + `scripts/mock-api.py` - store flow tests against the
  StoreKit test environment and a local stand-in for `/api/me*`.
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

Signing is manual: team `EGZFS7M525`, distribution certificate "Apple
Distribution: Junjun Zhang", profile "etunnel AppStore 2026-12" (App Store,
bundle `dev.ggcode.etunnel`, push enabled). Recreate the profile through the
App Store Connect API when it expires (2027-10-19) and update
`scripts/exportOptions.plist` + `project.yml`.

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
outage leaving the transaction unfinished until the next sync, and the notice
after an in-group upgrade. Each test resets the keychain and the mock
account (`POST /__mock/config {"reset": true}`).

The host app stays idle under XCTest (no bootstrap, no StoreKit listener) so
the test session is in place before the first StoreKit call.
