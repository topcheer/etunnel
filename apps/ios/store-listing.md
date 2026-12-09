# App Store listing (version 1.0, en-US)

Source of truth for the store copy of the iOS app. App Store Connect is the
live copy: change the text here, then apply it in App Store Connect
(version 1.0 -> App Information / Version Information / App Review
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

Free plan: random subdomains, 3-hour tunnels, 1 Mbps, 2 concurrent tunnels.

Payment is charged to your Apple Account at confirmation of purchase.
Subscriptions renew monthly until cancelled at least 24 hours before the end
of the current period in Settings > Apple Account > Subscriptions.

Terms of Service: https://t.etun.uk/terms
Privacy Policy: https://t.etun.uk/privacy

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

Set through the App Store Connect API on 2026-12-07: age rating 4+, name,
subtitle, description, keywords, promotional text, support and marketing URL,
privacy policy URL, categories, copyright, price (Free), availability (175
territories), review notes, five screenshots (re-shot 2026-12-07 after the
home redesign), build 6 selected (home redesign + short-subdomain entitlement
UI; supersedes build 5).

Left for the account holder in App Store Connect (no public API for them):

- [ ] App Review contact: first name, last name, phone, email
      (App Review Information).
- [ ] App Privacy: the data-collection labels
      (App Privacy). Follow https://t.etun.uk/privacy: account email and
      sign-in identifier, plan and subscription state, custom subdomains,
      visitor IPs for the tunnel policy and region lookups.
- [ ] Real-device pass: TestFlight build 5 - Sign in with Apple, a sandbox
      purchase, a push (`deploy/RUNBOOK.md` section 7).
- [ ] Add for Review. The five in-app purchases are READY_TO_SUBMIT and go
      with this first version. Keep `APPLE_IAP_SANDBOX_EMAILS=*` until the
      review is over.
