# etunnel for iOS (companion app)

Account/subscription manager for etunnel: plan, quotas, in-app purchases
(Apple IAP), live tunnels, their stats, push notifications. The app never
opens a tunnel itself (iOS suspends background apps); it talks to the
server's API-key authenticated `/api/me*` endpoints.

## Layout

- `project.yml` - xcodegen spec; the generated `etunnel.xcodeproj` is ignored.
- `etunnel/` - SwiftUI sources, `Info.plist` (generated from project.yml),
  `etunnel.entitlements` (aps-environment), `Resources/` (asset catalog with the
  1024 icon rendered from `assets/icon.svg`, `PrivacyInfo.xcprivacy`).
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
