# App Store listing (version 1.0.2, en-US)

Source of truth for the store copy of the iOS app. App Store Connect is the
live copy: change the text here, then apply it in App Store Connect
(version 1.0.1 -> App Information / Version Information / App Review
Information).

| Field | Value |
| --- | --- |
| Name | eTunnel |
| Subtitle (30) | HTTPS tunnels & plan manager |
| Primary category | Developer Tools |
| Secondary category | Utilities |
| Copyright | 2026 Junjun Zhang |
| Price | Free, with in-app purchases |
| Availability | All 175 territories, including new ones |
| Privacy Policy URL | https://t.etun.uk/privacy |
| Marketing URL | https://t.etun.uk |
| Support URL | https://github.com/topcheer/etunnel/issues |

## Promotional text (170)

Sign in with Apple, watch your live tunnels, get an alert when one opens or
closes, follow your plan's quotas and manage your etunnel subscription.

## Description (4000)

etunnel puts a service running on your machine - localhost:3000, a laptop
behind NAT, a CI runner - on the internet at a public HTTPS URL through one
outbound connection. This app is the etunnel companion: sign in with Apple to
watch your tunnels, manage your plan and keep your API key at hand.

LIVE TUNNELS
See every tunnel of your account with its public URL, whether it is live or
ended, and how many requests, visitors and bytes it handled. Open a tunnel's
URL with one tap or close all tunnels from the phone.

NOTIFICATIONS
Be notified on this device when one of your tunnels opens or closes, and when
a subscription needs attention.

CUSTOM SUBDOMAINS
Register and remove the custom subdomains of your account. Short 1-3
character names are available as in-app purchases.

PLANS AND QUOTAS
Track usage against your plan: running tunnels, tunnel lifetime, bandwidth
and custom subdomains. Upgrade to Starter (72-hour tunnels, 10 Mbps, 5
tunnels, 1 subdomain) or Pro (30-day tunnels, 10 Mbps, 20 tunnels, 5
subdomains) as a monthly auto-renewable subscription, or restore an earlier
purchase.

API KEY
Copy the key for the etunnel CLI and SDKs (Go, Node.js, TypeScript, Python,
Rust, Swift, C# and more). Sign in on another device with the same Apple
Account and the account, plans and keys come with it.

HOW TUNNELS START
Run the open-source etunnel client next to your service, for example
"npx @easytunnel/et-sdk 3000". It prints a public HTTPS URL that relays to
your local port. The app does not open tunnels itself - iOS suspends
background apps - it shows the tunnels your account is running and manages
the account.

Free plan: random subdomains, 150-minute tunnels, 1 Mbps, 2 concurrent tunnels.

Payment is charged to your Apple Account at confirmation of purchase.
Subscriptions renew monthly until cancelled at least 24 hours before the end
of the current period in Settings > Apple Account > Subscriptions.

Terms of Service: https://t.etun.uk/terms
Privacy Policy: https://t.etun.uk/privacy

## What's New (1.0.2, 4000)

Free-plan tunnels now last 150 minutes (previously 3 hours). Starter (72-hour
tunnels) and Pro (30-day tunnels) are unchanged. Nothing else changed in this
version.

## What's New (1.0.1, 4000)

Applied through the App Store Connect API on 2026-12-09 (build 9). The rest of
the listing is 1.0's copy, carried over unchanged.

SHORT SUBDOMAINS STAY YOURS
A short subdomain you bought now stays reserved when you remove it: restore it
any time before it expires, or renew it in the last 5 days to extend the same
name for another 30 days. The Tunnels screen shows every short name you own
and when it expires.

## Keywords (100)

tunnel,localhost,webhook,https,port forwarding,reverse proxy,developer,subdomain,devtools,preview

## App Review notes

Sign-in: Sign in with Apple only. No demo account is available or needed -
please use your own Apple Account; the first sign-in creates the account.

What the app shows: Home - plan and limits. Tunnels - live tunnels (URL,
requests, visitors, bytes) and the custom subdomains of the account. Store -
Starter and Pro monthly auto-renewable subscriptions and 1-3 character
subdomains (consumables). Account - the account's API key.

Purchases run in the sandbox and are free of charge.

What's new in 1.0.1: a purchased short subdomain is kept as a record of the
account. Removing the name (Tunnels > Custom subdomains) keeps it reserved
until it expires - the row then offers Restore - and during the last 5 days
before expiry the row offers Renew, which starts the same in-app purchase
again and extends that name for another 30 days instead of adding a second
one.

About tunnels: the app is the companion of the etunnel tunnel service
(https://t.etun.uk). It does not open tunnels itself, because iOS suspends
background apps. Tunnels are started on a computer with the open-source
etunnel client (https://github.com/topcheer/etunnel) using the API key shown
under Account. A new account has no running tunnel, so the Tunnels list is
empty - that is expected.

Notifications: the app registers this device for quiet notifications about
tunnel and subscription activity; no permission prompt is shown.

Everything runs against the live service at t.etun.uk.

## Screenshots

Five at 1320 x 2868 (iPhone 6.9"), shot by
`etunnelUITests/StoreScreenshotTests.swift` against `scripts/mock-api.py` so
the signed-in email is the demo account and not a personal address:

1. Welcome - the logged-out home (`SCREENSHOT_SIGNED_OUT=1`; the mock answers
   401 so the app signs out).
2. Home - Starter plan, renews date, limits incl. the purchased 3-character
   short-subdomain entitlement.
3. Tunnels - a custom subdomain, the add field, the entitlement card.
4. Store - plans and the three short-subdomain rows with the length wording.
5. Account - plan, entitlement, limits, API key.

The mock sets the demo state through `POST /__mock/config` (tier starter,
`shortDomains` with one record `{len 3}` - `paidShort` is accepted as a
shorthand for one record - a subscription) plus `POST /api/me/domain api`.

## Submission checklist

Version 1.0 is on the App Store: build 8, approved, released automatically
after approval (`releaseType` `AFTER_APPROVAL`).

Version 1.0.1 (build 9, uploaded and processed `VALID` on 2026-12-09),
created through the App Store Connect API on 2026-12-09:

- [x] Build 9 (1.0.1 train) attached. The 1.0 train is closed for new builds
      (`Invalid Pre-Release Train`), so `MARKETING_VERSION` in `project.yml`
      was bumped first.
- [x] en-US description, keywords, promotional text, URLs and the five
      screenshots (the `-b7` shots) carried over from 1.0; What's New filled in.
- [x] App Review notes carry the 1.0.1 paragraph (restore / renew).
- [x] Review contact, demo account "not needed", age rating, price and
      availability are unchanged from 1.0.
- [ ] Real-device pass on TestFlight build 9: remove a short name, restore it,
      a sandbox renewal purchase (`deploy/RUNBOOK.md` section 7). Submitted
      before this pass, at the account holder's request.
- [x] Submitted for review on 2026-12-09 14:42 CST through the API
      (`reviewSubmissions` `50fd2a62-…`: `WAITING_FOR_REVIEW`). Release:
      automatically after approval, as with 1.0. Keep
      `APPLE_IAP_SANDBOX_EMAILS=*` while the build is in review.

Version 1.0.2 (build 10, uploaded 2026-12-26 03:14 CST and processed
`VALID`), created through the App Store Connect API on 2026-12-26:

- [x] Build 10 (1.0.2 train) attached; `MARKETING_VERSION` bumped first
      (main `a1da737`).
- [x] en-US description and What's New applied from this file (150-minute
      copy); keywords, promotional text, URLs, the five screenshots, review
      contact and age rating carried over from 1.0.1 unchanged - none of the
      screenshots shows the old "3-hour" text, so they were not re-shot.
- [x] App Review notes: the "What's new" paragraph now describes 1.0.2 and
      says the 150-minute lifetime reaches the server on 2027-01-02.
- [x] Submitted for review on 2026-12-26 03:16 CST through the API
      (`reviewSubmissions` `070a33c2-…`: `WAITING_FOR_REVIEW`). Release:
      **manual** (`releaseType` `MANUAL`) - the server's 150-minute lifetime
      ships on 2027-01-02 (v1.7.59); release the version after that. Keep
      `APPLE_IAP_SANDBOX_EMAILS=*` while the build is in review.

The screenshots still show the 1.0 entitlement card; re-shoot them for the
next version (`StoreScreenshotTests.swift`, the demo state is now a record
list).
