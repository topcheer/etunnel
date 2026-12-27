package server

// Templates and styles for the web admin console (admin_web.go). Every page
// is one html/template parsed on top of the shared layout; data maps and
// view structs come from admin_web.go. The look reuses the portal design
// system (portalCSS) so the console reads as part of the site.

import (
	"html/template"
)

// adminCSS extends portalCSS with the console's own classes (all prefixed
// adm- so nothing collides with the portal).
const adminCSS = `
.adm-top{display:flex;align-items:center;gap:1rem;flex-wrap:wrap;padding:.65rem 1.2rem;background:var(--panel);border-bottom:1px solid var(--line);position:sticky;top:0;z-index:5}
.adm-brand{font-family:'Fraunces',Georgia,serif;font-weight:800;font-size:1.05rem;display:flex;gap:.45rem;align-items:center}
.adm-brand span{font-size:.66rem;letter-spacing:.12em;text-transform:uppercase;color:var(--green);border:1px solid var(--green);border-radius:99px;padding:.05rem .5rem;font-family:'Nunito Sans',sans-serif;font-weight:700}
.adm-nav{display:flex;gap:.1rem;flex-wrap:wrap;flex:1}
.adm-nav a{padding:.32rem .62rem;border-radius:8px;color:var(--dim);font-weight:700;font-size:.84rem;text-decoration:none}
.adm-nav a:hover{background:var(--panel2);color:var(--fg);text-decoration:none}
.adm-nav a.on{background:var(--green);color:#fff}
.adm-main{max-width:1180px;margin:0 auto;padding:1.3rem 1.2rem 3rem}
.adm-h1{font-family:'Fraunces',Georgia,serif;font-size:1.5rem;font-weight:800;margin-bottom:.1rem;letter-spacing:-.01em}
.adm-sub{color:var(--dim);font-size:.88rem;margin-bottom:1.1rem}
.adm-crumb{margin-bottom:.5rem;font-size:.84rem}
.adm-cards{display:grid;grid-template-columns:repeat(auto-fill,minmax(195px,1fr));gap:.75rem;margin-bottom:1.1rem}
.adm-card{background:var(--panel);border:1px solid var(--line);border-radius:14px;padding:.75rem .9rem}
.adm-card .k{font-size:.68rem;letter-spacing:.09em;text-transform:uppercase;color:var(--dim);font-weight:700}
.adm-card .v{font-size:1.3rem;font-weight:800;font-family:'Fraunces',Georgia,serif;line-height:1.3;word-break:break-word}
.adm-card .s{font-size:.76rem;color:var(--dim)}
.adm-panel{background:var(--panel);border:1px solid var(--line);border-radius:14px;padding:.95rem 1.05rem;margin-bottom:1rem;overflow-x:auto}
.adm-panel h2{font-family:'Fraunces',Georgia,serif;font-size:1.02rem;margin-bottom:.55rem}
.adm-table{width:100%;border-collapse:collapse;font-size:.85rem}
.adm-table th{text-align:left;font-size:.67rem;letter-spacing:.08em;text-transform:uppercase;color:var(--dim);padding:.32rem .5rem;border-bottom:1px solid var(--line);font-weight:700;white-space:nowrap}
.adm-table td{padding:.4rem .5rem;border-bottom:1px solid var(--line);vertical-align:middle}
.adm-table tr:last-child td{border-bottom:none}
.adm-table.kv th{width:15rem;text-transform:none;letter-spacing:0;font-size:.82rem;color:var(--dim);font-weight:700}
.adm-tag{display:inline-block;font-size:.7rem;font-weight:800;padding:.04rem .5rem;border-radius:99px;background:var(--panel2);color:var(--fg)}
.adm-tag.ok{background:#e3f1e8;color:var(--green)}
.adm-tag.bad{background:#f8e3dd;color:#a23c25}
.adm-mono{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:.8rem}
.adm-dim{color:var(--dim)}
.adm-btn{font:inherit;font-weight:700;font-size:.79rem;padding:.28rem .7rem;border-radius:9px;border:1px solid var(--line);background:var(--panel2);color:var(--fg);cursor:pointer}
.adm-btn:hover{border-color:var(--green)}
.adm-btn.pri{background:var(--green);border-color:var(--green);color:#fff}
.adm-btn.pri:hover{background:var(--green2)}
.adm-btn.dan{background:#fffdf6;border-color:#d8a093;color:#a23c25}
.adm-btn.dan:hover{background:#f8e3dd}
.adm-inp{font:inherit;font-size:.86rem;padding:.34rem .58rem;border:1px solid var(--line);border-radius:9px;background:#fffdf6;color:var(--fg)}
.adm-inp.sm{font-size:.78rem;padding:.2rem .4rem}
.adm-lab{display:block;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;color:var(--dim);font-weight:700;margin-bottom:.25rem}
.adm-flash{padding:.55rem .85rem;border-radius:10px;margin-bottom:1rem;border:1px solid #b9d8c4;background:#e9f5ee;color:#1f5238;font-weight:600;font-size:.87rem}
.adm-flash.err{border-color:#e0b3a6;background:#f9e9e4;color:#8f3520}
.adm-fine{color:var(--dim);font-size:.78rem;margin-top:.5rem}
.adm-empty{color:var(--dim);font-size:.9rem;padding:.4rem 0}
.adm-row-actions{display:flex;gap:.45rem;align-items:center;flex-wrap:wrap}
.adm-foot{text-align:center;color:var(--dim);font-size:.74rem;padding:1rem 0 1.6rem}
.adm-login{max-width:420px;margin:2.6rem auto}
.adm-loginbox{background:var(--panel);border:1px solid var(--line);border-radius:16px;padding:1.6rem 1.5rem;box-shadow:0 2px 4px rgba(36,43,33,.05),0 30px 70px -30px rgba(36,43,33,.35)}
.adm-loginbox .adm-brand{margin-bottom:1.1rem}
`

var adminLayout = `{{define "layout"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<title>{{.Title}} &middot; etunnel admin</title>
<link rel="icon" href="` + portalFavicon + `">
<style>` + portalCSS + adminCSS + `</style></head>
<body>
<header class="adm-top">
  <div class="adm-brand">{{.Logo}} etunnel <span>admin</span></div>
  {{if .Authed}}
  <nav class="adm-nav">
    <a href="/admin" class="{{if eq .Active "overview"}}on{{end}}">Overview</a>
    <a href="/admin/tunnels" class="{{if eq .Active "tunnels"}}on{{end}}">Tunnels</a>
    <a href="/admin/accounts" class="{{if eq .Active "accounts"}}on{{end}}">Accounts</a>
    <a href="/admin/bursts" class="{{if eq .Active "bursts"}}on{{end}}">Bursts</a>
    <a href="/admin/history" class="{{if eq .Active "history"}}on{{end}}">History</a>
    <a href="/admin/billing" class="{{if eq .Active "billing"}}on{{end}}">Billing</a>
    <a href="/admin/tiers" class="{{if eq .Active "tiers"}}on{{end}}">Tiers</a>
    <a href="/admin/audit" class="{{if eq .Active "audit"}}on{{end}}">Audit</a>
    <a href="/admin/system" class="{{if eq .Active "system"}}on{{end}}">System</a>
  </nav>
  <form method="post" action="/admin/logout" class="inline"><button class="adm-btn" type="submit">Sign out</button></form>
  {{end}}
</header>
<main class="adm-main">
{{if .Flash}}<div class="adm-flash{{if .FlashErr}} err{{end}}">{{.Flash}}</div>{{end}}
{{template "content" .}}
</main>
<footer class="adm-foot">etunnel {{.Version}} &middot; {{.Domain}} &middot; {{.Now}} &middot; admin console</footer>
</body></html>{{end}}`

const adminLoginContent = `{{define "content"}}
<div class="adm-login">
  <div class="adm-loginbox">
    <div class="adm-brand">{{.Logo}} etunnel <span>admin</span></div>
    <h1 class="adm-h1">Sign in</h1>
    <p class="adm-sub">Use the admin token - the same secret the JSON admin API takes as X-Admin-Token.</p>
    {{if .Error}}<div class="adm-flash err">{{.Error}}</div>{{end}}
    <form method="post" action="/admin/login">
      <label class="adm-lab" for="token">Admin token</label>
      <input class="adm-inp" id="token" name="token" type="password" autocomplete="off" required autofocus style="width:100%">
      <button class="adm-btn pri" type="submit" style="width:100%;margin-top:.85rem">Sign in</button>
    </form>
    <p class="adm-fine">This console answers only from the configured egress addresses. Sessions last 12 hours; rotating the admin token signs every browser out.</p>
  </div>
</div>
{{end}}`

const adminOverviewContent = `{{define "content"}}
<h1 class="adm-h1">Overview</h1>
<p class="adm-sub">etunnel {{.Ov.ServerVersion}} &middot; {{.Domain}} &middot; {{.Now}}</p>
<div class="adm-cards">
  <div class="adm-card"><div class="k">Active tunnels</div><div class="v">{{.Ov.ActiveTunnels}}</div><div class="s">{{.Ov.TunnelsTotal}} opened since start</div></div>
  <div class="adm-card"><div class="k">Uptime</div><div class="v">{{.Ov.Uptime}}</div><div class="s">since last start</div></div>
  <div class="adm-card"><div class="k">Requests</div><div class="v">{{.Ov.RequestsTotal}}</div><div class="s">{{hb .Ov.BytesIn}} in &middot; {{hb .Ov.BytesOut}} out</div></div>
  <div class="adm-card"><div class="k">Accounts</div><div class="v">{{.Ov.Accounts}}</div><div class="s">registered</div></div>
  <div class="adm-card"><div class="k">Cluster</div><div class="v">{{.Ov.ClusterMode}}</div><div class="s">owned {{.Ov.ClusterOwned}} &middot; remote {{.Ov.ClusterRemote}} &middot; peers {{.Ov.ClusterPeers}}</div></div>
  <div class="adm-card"><div class="k">Stores</div><div class="v" style="font-size:1.05rem">{{.Ov.Store}} &middot; {{.Ov.Counter}}</div><div class="s">accounts &middot; counters</div></div>
  <div class="adm-card"><div class="k">Session ledger</div><div class="v">{{.Ov.LedgerMode}}</div><div class="s">reconnects {{.Ov.LedgerReconnects}} &middot; failures {{.Ov.LedgerFailed}}</div></div>
  <div class="adm-card"><div class="k">Billing</div><div class="v" style="font-size:1.05rem">{{if .Ov.StripeOn}}Stripe {{end}}{{if .Ov.PayPalOn}}PayPal{{if .Ov.PayPalEnv}} ({{.Ov.PayPalEnv}}){{end}} {{end}}{{if .Ov.AppStoreOn}}App Store {{end}}{{if not (or .Ov.StripeOn .Ov.PayPalOn .Ov.AppStoreOn)}}off{{end}}</div><div class="s">providers configured</div></div>
  <div class="adm-card"><div class="k">Client version gate</div><div class="v">{{if lt .Ov.ClientLag 0}}off{{else}}{{.Ov.ClientLag}}{{end}}</div><div class="s">max patches behind</div></div>
  <div class="adm-card"><div class="k">GeoIP</div><div class="v">{{if .Ov.GeoOn}}on{{else}}off{{end}}</div><div class="s">region labels on pushes</div></div>
  <div class="adm-card"><div class="k">Interstitial</div><div class="v">{{if .Ov.InterstitialOn}}on{{else}}off{{end}}</div><div class="s">free-tunnel connecting page</div></div>
  <div class="adm-card"><div class="k">Partner API</div><div class="v">{{if .Ov.PartnerOn}}on{{else}}off{{end}}</div><div class="s">Burrow subdomains</div></div>
</div>
<div class="adm-panel">
  <h2>Recent admin actions</h2>
  {{if .Audit}}
  <table class="adm-table">
    <thead><tr><th>Time (UTC)</th><th>IP</th><th>Action</th><th>Target</th><th>Detail</th><th>Result</th></tr></thead>
    <tbody>{{range .Audit}}<tr>
      <td class="adm-mono">{{tfmt .Time}}</td><td class="adm-mono">{{.IP}}</td><td>{{.Action}}</td><td>{{.Target}}</td><td>{{.Detail}}</td>
      <td>{{if .OK}}<span class="adm-tag ok">ok</span>{{else}}<span class="adm-tag bad">failed</span>{{end}}</td>
    </tr>{{end}}</tbody>
  </table>
  {{else}}<p class="adm-empty">No admin actions recorded yet in this process.</p>{{end}}
  <p class="adm-fine"><a href="/admin/audit">Full audit log</a></p>
</div>
{{end}}`

const adminTunnelsContent = `{{define "content"}}
<h1 class="adm-h1">Tunnels</h1>
<p class="adm-sub">{{len .Tunnels}} live &middot; reload to refresh</p>
{{if .Tunnels}}
<div class="adm-panel">
<table class="adm-table">
  <thead><tr><th>Subdomain</th><th>URL</th><th>Plan</th><th>Account</th><th>IP</th><th>Streams</th><th>Expires</th><th></th></tr></thead>
  <tbody>{{range .Tunnels}}<tr>
    <td><b>{{.Subdomain}}</b>{{if .Custom}} <span class="adm-tag">custom</span>{{end}}</td>
    <td class="adm-mono"><a href="{{.URL}}" target="_blank" rel="noreferrer noopener">{{.Hostname}}</a></td>
    <td>{{.Plan}}</td>
    <td>{{if .Account}}{{.Account}}{{else}}<span class="adm-dim">anonymous</span>{{end}}</td>
    <td class="adm-mono">{{.RemoteIP}}{{if .Geo}} <span class="adm-dim">{{.Geo}}</span>{{end}}</td>
    <td>{{.Streams}}</td>
    <td>{{rem .ExpiresAt}}</td>
    <td><form method="post" action="/admin/kick" class="inline" onsubmit="return confirm('Close tunnel {{.Subdomain}}?')"><input type="hidden" name="sub" value="{{.Subdomain}}"><button class="adm-btn dan" type="submit">Kick</button></form></td>
  </tr>{{end}}</tbody>
</table>
</div>
{{else}}<div class="adm-panel"><p class="adm-empty">No live tunnels right now.</p></div>{{end}}
{{end}}`

const adminAccountsContent = `{{define "content"}}
<h1 class="adm-h1">Accounts</h1>
<p class="adm-sub">{{len .Accounts}} registered</p>
<div class="adm-panel">
  <h2>Create account</h2>
  <form method="post" action="/admin/account/create" class="adm-row-actions">
    <input class="adm-inp" type="email" name="email" placeholder="user@example.com" required>
    <select class="adm-inp" name="tier">{{range .Tiers}}<option value="{{.}}">{{.}}</option>{{end}}</select>
    <button class="adm-btn pri" type="submit">Create</button>
  </form>
  <p class="adm-fine">Same as the bot's create path and POST /admin/accounts: the email is validated and must be unique.</p>
</div>
<div class="adm-panel">
  {{if .Accounts}}
  <table class="adm-table">
    <thead><tr><th>Email</th><th>Tier</th><th>Created</th><th>Paid until</th><th>Live tunnels</th><th>Short domains</th><th></th></tr></thead>
    <tbody>{{range .Accounts}}<tr>
      <td><a href="/admin/account?email={{.Email}}">{{.Email}}</a></td>
      <td><span class="adm-tag">{{.Tier}}</span></td>
      <td>{{.Created}}</td>
      <td>{{if .Expires}}{{.Expires}}{{else}}<span class="adm-dim">-</span>{{end}}</td>
      <td>{{.Live}}</td>
      <td>{{if .Short}}{{.Short}}{{else}}<span class="adm-dim">-</span>{{end}}</td>
      <td><a href="/admin/account?email={{.Email}}">Open</a></td>
    </tr>{{end}}</tbody>
  </table>
  <p class="adm-fine">Open an account to change its tier, reveal its API key or delete it.</p>
  {{else}}<p class="adm-empty">No accounts yet.</p>{{end}}
</div>
{{end}}`

const adminAccountContent = `{{define "content"}}
<p class="adm-crumb"><a href="/admin/accounts">&#8592; Accounts</a></p>
<h1 class="adm-h1">{{.Acct.Email}}</h1>
<p class="adm-sub">tier {{.Acct.Tier}} &middot; created {{.Acct.Created}}{{if .Acct.Expires}} &middot; paid until {{.Acct.Expires}}{{end}}{{if .Acct.Provider}} &middot; {{.Acct.Provider}}{{end}}{{if .Acct.Source}} &middot; source {{.Acct.Source}}{{end}}</p>
<div class="adm-cards">
  <div class="adm-card"><div class="k">Live tunnels</div><div class="v">{{len .Acct.LiveTunnels}}</div></div>
  <div class="adm-card"><div class="k">Custom domains</div><div class="v">{{len .Acct.Domains}}</div>{{if .Acct.Domains}}<div class="s">{{join .Acct.Domains ", "}}</div>{{end}}</div>
  <div class="adm-card"><div class="k">Short domains</div><div class="v">{{.Acct.ShortCount}}</div></div>
  <div class="adm-card"><div class="k">Passkeys</div><div class="v">{{.Acct.Passkeys}}</div></div>
  {{if .Acct.AppStore}}<div class="adm-card"><div class="k">App Store</div><div class="v" style="font-size:.85rem">{{.Acct.AppStore}}</div></div>{{end}}
</div>
<div class="adm-panel">
  <h2>API key</h2>
  {{if .Acct.Revealed}}
  <p class="adm-mono" id="apikey">{{.Acct.APIKey}}</p>
  <p class="adm-fine">Shown until you leave this page; re-opening the account hides it again. The reveal is in the audit log.</p>
  {{else}}
  <form method="post" action="/admin/account/reveal" class="inline"><input type="hidden" name="email" value="{{.Acct.Email}}"><button class="adm-btn" type="submit">Reveal API key</button></form>
  <span class="adm-fine" style="margin-left:.45rem">recorded in the audit log</span>
  {{end}}
</div>
<div class="adm-panel">
  <h2>Change tier</h2>
  <form method="post" action="/admin/account/tier" class="adm-row-actions">
    <input type="hidden" name="email" value="{{.Acct.Email}}">
    <select class="adm-inp" name="tier">{{range .Tiers}}<option value="{{.}}"{{if eq . $.Acct.Tier}} selected{{end}}>{{.}}</option>{{end}}</select>
    <button class="adm-btn pri" type="submit">Set tier</button>
  </form>
  <p class="adm-fine">Same effect as the bot's /tier: starts a fresh 30-day paid period.</p>
</div>
<div class="adm-panel">
  <h2>Delete account</h2>
  <form method="post" action="/admin/account/delete" onsubmit="return confirm('Delete {{.Acct.Email}}? Its live tunnels are closed and the account is removed.')">
    <input type="hidden" name="email" value="{{.Acct.Email}}">
    <button class="adm-btn dan" type="submit">Delete account</button>
  </form>
  <p class="adm-fine">Closes the account's live tunnels first, then removes it (same as the bot's /delete and DELETE /admin/accounts/&lt;key&gt;).</p>
</div>
<div class="adm-panel">
  <h2>Live tunnels</h2>
  {{if .Acct.LiveTunnels}}
  <table class="adm-table">
    <thead><tr><th>Subdomain</th><th>Plan</th><th>IP</th><th>Streams</th><th>Expires</th><th></th></tr></thead>
    <tbody>{{range .Acct.LiveTunnels}}<tr>
      <td><b>{{.Subdomain}}</b></td><td>{{.Plan}}</td><td class="adm-mono">{{.RemoteIP}}</td><td>{{.Streams}}</td><td>{{rem .ExpiresAt}}</td>
      <td><form method="post" action="/admin/kick" class="inline" onsubmit="return confirm('Close tunnel {{.Subdomain}}?')"><input type="hidden" name="sub" value="{{.Subdomain}}"><button class="adm-btn dan" type="submit">Kick</button></form></td>
    </tr>{{end}}</tbody>
  </table>
  {{else}}<p class="adm-empty">None right now.</p>{{end}}
</div>
{{end}}`

const adminBurstsContent = `{{define "content"}}
<h1 class="adm-h1">Burst guard</h1>
<p class="adm-sub">{{if .Limit}}Limit {{.Limit}} new anonymous tunnels per network per minute &middot; {{end}}{{len .Bursts}} throttled right now</p>
{{if .Bursts}}
<div class="adm-panel">
  <table class="adm-table">
    <thead><tr><th>Network</th><th>Handshakes in window</th><th>Last IP</th><th>Last rejection</th><th></th></tr></thead>
    <tbody>{{range .Bursts}}<tr>
      <td class="adm-mono">{{.Prefix}}</td><td>{{.Count}}</td><td class="adm-mono">{{.LastIP}}</td><td>{{ago .Last}}</td>
      <td><form method="post" action="/admin/unthrottle" class="inline"><input type="hidden" name="prefix" value="{{.Prefix}}"><button class="adm-btn" type="submit">Unthrottle</button></form></td>
    </tr>{{end}}</tbody>
  </table>
  <p class="adm-fine">Unthrottle clears that network's window so its next handshake is evaluated fresh.</p>
</div>
{{else}}<div class="adm-panel"><p class="adm-empty">No network is throttled right now.</p></div>{{end}}
{{end}}`

const adminHistoryContent = `{{define "content"}}
<h1 class="adm-h1">History</h1>
<p class="adm-sub">Tunnels opened recently, from the session ledger</p>
<div class="adm-panel">
  <form method="get" action="/admin/history" class="adm-row-actions">
    <label class="adm-lab" for="mins" style="margin:0">Window</label>
    <select class="adm-inp" id="mins" name="mins" onchange="this.form.submit()">{{range .Choices}}<option value="{{.}}"{{if eq . $.Mins}} selected{{end}}>last {{.}} minutes</option>{{end}}</select>
    <noscript><button class="adm-btn" type="submit">Show</button></noscript>
  </form>
</div>
{{if .Off}}
<div class="adm-panel"><p class="adm-empty">The session ledger is off (ETUNNEL_PG_DSN unset) - history is not recorded.</p></div>
{{else if .Error}}
<div class="adm-panel"><div class="adm-flash err">History query failed: {{.Error}}</div></div>
{{else}}
<div class="adm-panel">
  <h2>Last {{.Mins}} minutes &middot; {{.Total}} tunnels opened</h2>
  {{if .ByIP}}
  <table class="adm-table">
    <thead><tr><th>Source IP</th><th>Opens</th></tr></thead>
    <tbody>{{range .ByIP}}<tr><td class="adm-mono">{{.IP}}</td><td>{{.Count}}</td></tr>{{end}}</tbody>
  </table>
  {{else}}<p class="adm-empty">No opens in this window.</p>{{end}}
</div>
{{if .Newest}}
<div class="adm-panel">
  <h2>Newest</h2>
  <table class="adm-table"><tbody>{{range .Newest}}<tr><td class="adm-mono">{{.}}</td></tr>{{end}}</tbody></table>
</div>
{{end}}
{{end}}
{{end}}`

const adminBillingContent = `{{define "content"}}
<h1 class="adm-h1">Billing</h1>
<p class="adm-sub">Payment providers, session ledger and sold short-domain stock</p>
<div class="adm-cards">
  <div class="adm-card"><div class="k">Stripe</div><div class="v">{{if .StripeOn}}on{{else}}off{{end}}</div></div>
  <div class="adm-card"><div class="k">PayPal</div><div class="v">{{if .PayPalOn}}on{{else}}off{{end}}</div>{{if .PayPalEnv}}<div class="s">{{.PayPalEnv}}</div>{{end}}</div>
  <div class="adm-card"><div class="k">App Store</div><div class="v">{{if .AppStoreOn}}on{{else}}off{{end}}</div></div>
  <div class="adm-card"><div class="k">Session ledger</div><div class="v">{{.LedgerMode}}</div><div class="s">reconnects {{.LedgerReconnects}} &middot; failures {{.LedgerFailed}}</div></div>
</div>
<div class="adm-panel">
  <h2>Accounts by tier</h2>
  {{if .ByTier}}
  <table class="adm-table"><thead><tr><th>Tier</th><th>Accounts</th></tr></thead>
    <tbody>{{range .ByTier}}<tr><td class="adm-mono">{{.Tier}}</td><td>{{.Count}}</td></tr>{{end}}</tbody></table>
  {{else}}<p class="adm-empty">No accounts.</p>{{end}}
</div>
<div class="adm-panel">
  <h2>Premium short subdomains in use</h2>
  <table class="adm-table"><thead><tr><th>Name length</th><th>Units taken</th></tr></thead>
    <tbody>{{range .Stock}}<tr><td>{{.Tier}}</td><td>{{.Count}}</td></tr>{{end}}</tbody></table>
  <p class="adm-fine">Taken counts registered names plus paid reservations whose name is not picked yet.</p>
</div>
{{end}}`

const adminTiersContent = `{{define "content"}}
<h1 class="adm-h1">Tiers</h1>
<p class="adm-sub">Plan catalog served by /api/tiers</p>
<div class="adm-panel">
  <table class="adm-table">
    <thead><tr><th>ID</th><th>Name</th><th>TTL</th><th>Bandwidth</th><th>Custom domains</th><th>Max tunnels</th><th>Rank</th></tr></thead>
    <tbody>{{range .Tiers}}<tr>
      <td class="adm-mono">{{.ID}}</td><td>{{.Name}}</td><td>{{.TTL}}</td><td>{{.Bandwidth}}</td><td>{{.CustomDomains}}</td>
      <td>{{if .MaxTunnels}}{{.MaxTunnels}}{{else}}unlimited{{end}}</td><td>{{.Rank}}</td>
    </tr>{{end}}</tbody>
  </table>
</div>
{{end}}`

const adminAuditContent = `{{define "content"}}
<h1 class="adm-h1">Audit</h1>
<p class="adm-sub">Operator actions recorded by this process &middot; newest first &middot; last 500 kept &middot; in memory only (cleared on restart)</p>
<div class="adm-panel">
  {{if .Entries}}
  <table class="adm-table">
    <thead><tr><th>Time (UTC)</th><th>IP</th><th>Action</th><th>Target</th><th>Detail</th><th>Result</th></tr></thead>
    <tbody>{{range .Entries}}<tr>
      <td class="adm-mono">{{tfmt .Time}}</td><td class="adm-mono">{{.IP}}</td><td>{{.Action}}</td><td>{{.Target}}</td><td>{{.Detail}}</td>
      <td>{{if .OK}}<span class="adm-tag ok">ok</span>{{else}}<span class="adm-tag bad">failed</span>{{end}}</td>
    </tr>{{end}}</tbody>
  </table>
  {{else}}<p class="adm-empty">No admin actions recorded yet.</p>{{end}}
</div>
{{end}}`

const adminSystemContent = `{{define "content"}}
<h1 class="adm-h1">System</h1>
<p class="adm-sub">Effective configuration of this server (read-only)</p>
<div class="adm-panel">
  <table class="adm-table kv"><tbody>{{range .Rows}}<tr><th>{{index . 0}}</th><td class="adm-mono">{{index . 1}}</td></tr>{{end}}</tbody></table>
</div>
{{end}}`

func buildAdminPageTemplates() map[string]*template.Template {
	pages := map[string]string{
		"login":    adminLoginContent,
		"overview": adminOverviewContent,
		"tunnels":  adminTunnelsContent,
		"accounts": adminAccountsContent,
		"account":  adminAccountContent,
		"bursts":   adminBurstsContent,
		"history":  adminHistoryContent,
		"billing":  adminBillingContent,
		"tiers":    adminTiersContent,
		"audit":    adminAuditContent,
		"system":   adminSystemContent,
	}
	out := make(map[string]*template.Template, len(pages))
	for name, content := range pages {
		t := template.New(name).Funcs(adminFuncs)
		template.Must(t.Parse(adminLayout))
		template.Must(t.Parse(content))
		out[name] = t
	}
	return out
}

var adminPageTemplates = buildAdminPageTemplates()
