package server

// User portal: /login (provider picker), /me (account dashboard) and the
// authenticated actions - subscribe/change plan (via /pricing), cancel,
// reset API key, custom domains, close account.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func hmacStr(key []byte, msg string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return fmt.Sprintf("%x", m.Sum(nil))
}

func hmacEqual(a, b string) bool {
	return a != "" && hmac.Equal([]byte(a), []byte(b))
}

func parseInt64(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

// portalFavicon, portalCSS and logoMark are the design system shared by the
// account pages. They mirror the landing page (same warm paper palette,
// Fraunces/Nunito type, forest-green accent, dark code windows) so signing in
// does not feel like leaving the site.
const portalFavicon = `data:image/svg+xml;utf8,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 512 512' width='512' height='512' role='img' aria-label='etunnel'>  <rect width='512' height='512' rx='120' fill='%23242b21'/>  <rect x='120' y='128' width='272' height='256' rx='40' fill='none' stroke='%23f6efdd' stroke-width='40'/>  <line x1='48' y1='256' x2='464' y2='256' stroke='%234a8f6a' stroke-width='40' stroke-linecap='round'/></svg>`

const logoMark = `<svg width="26" height="26" viewBox="0 0 512 512" aria-hidden="true"><rect width="512" height="512" rx="120" fill="#242b21"/><rect x="120" y="128" width="272" height="256" rx="40" fill="none" stroke="#f6efdd" stroke-width="40"/><line x1="48" y1="256" x2="464" y2="256" stroke="#4a8f6a" stroke-width="40" stroke-linecap="round"/></svg>`

// analyticsSnippet is injected into every official-site page (landing,
// login, /me, pricing, legal, CLI auth) so analytics.ggcode.dev tracks the
// product site. Tenant tunnel 404/502 pages deliberately omit it: those
// render on visitor-controlled *.domain hostnames and must not report.
const analyticsSnippet = `<script defer src="https://analytics.ggcode.dev/script.js" data-website-id="34638151-6e32-421d-bfe0-a364824539b9" data-do-not-track="true"></script>`

const portalCSS = `
@import url('https://fonts.googleapis.com/css2?family=Fraunces:ital,opsz,wght@0,9..144,600;0,9..144,800;1,9..144,600&family=Nunito+Sans:ital,wght@0,400;0,600;0,700;0,800&display=swap');
:root{--bg:#f8f3e7;--panel:#fffdf6;--panel2:#f1ead7;--line:#e6ddc6;--fg:#242b21;--dim:#7a7f6e;--green:#2c6e49;--green2:#4a8f6a;--amber:#d9783f;--red:#bf4b37;--code:#22271e}
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:'Nunito Sans','Avenir Next','Segoe UI',sans-serif;background:var(--bg);color:var(--fg);line-height:1.65;-webkit-font-smoothing:antialiased}
a{color:var(--green);text-decoration:none}a:hover{text-decoration:underline}
input,button{font-family:inherit;font-size:.9rem}
input{background:#fffdf6;border:1px solid var(--line);border-radius:10px;color:var(--fg);padding:.55rem .8rem;outline:none;transition:border-color .15s}
input:focus{border-color:var(--green2);box-shadow:0 0 0 3px rgba(74,143,106,.15)}
code{background:var(--code);color:#e9e2cd;border-radius:6px;padding:.12rem .45rem;font-size:.78rem;font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace}
nav{display:flex;align-items:center;justify-content:space-between;gap:1rem;padding:1rem 2rem;border-bottom:1px solid var(--line);background:rgba(248,243,231,.88);backdrop-filter:blur(8px);position:sticky;top:0;z-index:10}
nav .logo{display:flex;align-items:center;gap:.6rem;font-weight:800;font-size:1.08rem;color:var(--fg);font-family:'Fraunces',Georgia,serif}
nav .links{display:flex;gap:1.5rem;font-size:.88rem}
nav .links a{color:var(--dim)}nav .links a:hover{color:var(--fg);text-decoration:none}
.card{background:var(--panel);border:1px solid var(--line);border-radius:16px;padding:1.5rem;box-shadow:0 1px 2px rgba(36,43,33,.04),0 10px 30px -18px rgba(36,43,33,.18)}
.card h2{font-family:'Fraunces',Georgia,serif;font-size:1.05rem;font-weight:800;letter-spacing:-.01em;margin-bottom:.25rem}
.hint{color:var(--dim);font-size:.78rem}
.btn{display:inline-flex;align-items:center;justify-content:center;gap:.45rem;border-radius:999px;padding:.6rem 1.25rem;font-size:.88rem;font-weight:800;border:1px solid transparent;cursor:pointer;background:var(--green);color:#f8f3e7;text-decoration:none;transition:transform .12s,background .15s,box-shadow .15s}
.btn:hover{background:var(--green2);text-decoration:none;transform:translateY(-1px);box-shadow:0 6px 16px -6px rgba(44,110,73,.45)}
.btn:active{transform:none}
.btn.ghost{background:transparent;border-color:var(--line);color:var(--fg)}
.btn.ghost:hover{border-color:var(--green2);color:var(--green);background:#fffdf6}
.btn.danger{background:transparent;border-color:rgba(191,75,55,.45);color:var(--red)}
.btn.danger:hover{background:rgba(191,75,55,.08);border-color:var(--red)}
.btn[disabled]{opacity:.45;cursor:not-allowed;pointer-events:none}
.badge{display:inline-block;max-width:100%;overflow:hidden;text-overflow:ellipsis;border:1px solid var(--line);border-radius:99px;padding:.18rem .75rem;font-size:.74rem;color:var(--dim);background:var(--panel);white-space:nowrap}
.g{color:var(--green2)}
.row{display:flex;gap:.5rem;flex-wrap:wrap;align-items:center}
.langrow{display:flex;justify-content:center;align-items:center;margin-top:1.1rem;font-size:.78rem;color:var(--dim)}
.langsw{line-height:2;text-align:center}
.langsw a{color:var(--dim);margin:0 .3rem;white-space:nowrap}
.langsw a:hover{color:var(--fg);text-decoration:none}
.langsw b{color:var(--fg);font-weight:700;margin:0 .3rem;white-space:nowrap}
h1{font-family:'Fraunces',Georgia,serif}
@media(max-width:700px){
  nav{flex-wrap:wrap;justify-content:center;gap:.45rem;padding:.75rem 1rem}
  nav .links{order:3;width:100%;justify-content:center;gap:1.1rem;font-size:.8rem}
  .card{padding:1.25rem}
}`

// emailJSValue renders an email as a safe JavaScript string literal (#195).
// json.Marshal escapes <, > and & (\u003c etc.), so unlike fmt %q the result
// cannot close the surrounding <script> block early.
func emailJSValue(email string) template.JS {
	b, err := json.Marshal(email)
	if err != nil {
		return template.JS(`""`)
	}
	return template.JS(b)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	type prov struct {
		ID, Label string
		Icon      template.HTML
	}
	// Remember where to resume after the OAuth round-trip (the CLI grant
	// page sets this). Validated on use in the callback; same-site paths only.
	if rt := r.URL.Query().Get("return_to"); validReturnTo(rt) { // #189: validate on write too
		http.SetCookie(w, &http.Cookie{Name: "et_returnto", Value: rt, Path: "/", MaxAge: 600, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: true})
	}
	var providers []prov
	for _, p := range []string{"google", "gitlab", "github", "apple"} {
		if s.oauthEnabled(p) {
			providers = append(providers, prov{ID: p, Label: providerLabel(p), Icon: providerIcon(p)})
		}
	}
	loginHTML := `<!doctype html>
<html lang="{{.Lang}}" dir="{{.Dir}}"><head><meta charset="utf-8">
` + analyticsSnippet + `
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{T "login.title"}}</title>
<link rel="icon" href="` + portalFavicon + `">
<style>` + portalCSS + `
body{display:flex;align-items:center;justify-content:center;min-height:100vh;padding:2rem 1rem;position:relative}
body::before{content:"";position:fixed;inset:0;pointer-events:none;background:radial-gradient(ellipse 60% 45% at 50% -5%,rgba(74,143,106,.14),transparent 60%),radial-gradient(ellipse 45% 40% at 85% 100%,rgba(217,120,63,.09),transparent 65%)}
.auth{position:relative;width:100%;max-width:26rem}
.auth .card{padding:2.2rem 1.8rem;box-shadow:0 2px 4px rgba(36,43,33,.05),0 30px 70px -30px rgba(36,43,33,.35)}
.brand{display:flex;align-items:center;gap:.65rem;font-weight:800;font-size:1.05rem;margin-bottom:1.5rem;font-family:'Fraunces',Georgia,serif}
h1{font-size:1.5rem;font-weight:800;letter-spacing:-.015em;line-height:1.25;margin-bottom:.45rem}
.sub{color:var(--dim);font-size:.88rem;margin-bottom:1.5rem}
.prov{display:flex;align-items:center;gap:.75rem;width:100%;padding:.75rem 1.05rem;margin-bottom:.55rem;border:1px solid var(--line);border-radius:12px;background:#fffdf6;color:var(--fg);font-weight:700;font-size:.88rem;text-decoration:none;transition:border-color .15s,transform .12s}
.prov:hover{border-color:var(--green2);transform:translateY(-1px);text-decoration:none}
.prov svg{flex:none;width:19px;height:19px}
.prov .arrow{margin-left:auto;color:var(--dim);font-weight:400}
.none{border:1px dashed var(--line);border-radius:12px;padding:1rem;text-align:center;color:var(--dim);font-size:.84rem}
.fine{color:var(--dim);font-size:.72rem;line-height:1.55;margin-top:1.4rem;padding-top:1.1rem;border-top:1px solid var(--line)}
.foot{display:flex;justify-content:center;gap:.7rem;font-size:.78rem;color:var(--dim);margin-top:1.4rem}
.foot a{color:var(--dim)}.foot a:hover{color:var(--fg)}
@media(max-width:700px){body{padding:1.25rem .9rem}.auth .card{padding:1.7rem 1.25rem}}
</style></head><body>
<div class="auth">
<div class="card">
<div class="brand">` + logoMark + ` etunnel</div>
<h1>{{T "login.h1.pre"}}<span class="g">{{T "login.h1.em"}}</span></h1>
<p class="sub">{{T "login.sub"}}</p>
{{if .Providers}}{{range .Providers}}<a class="prov" href="/auth/{{.ID}}/login">{{.Icon}}<span>{{T "login.continue"}} {{.Label}}</span><span class="arrow">&#8594;</span></a>{{end}}{{else}}<p class="none">{{T "login.none"}}</p>{{end}}
<button class="prov" id="pkBtn" onclick="pkLogin()" style="margin-top:.9rem"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" style="width:19px;height:19px"><path d="M7 11V7a5 5 0 0 1 10 0v4"/><rect x="5" y="11" width="14" height="9" rx="2"/></svg><span>{{T "login.passkey"}}</span><span class="arrow">&#8594;</span></button>
<p id="pkErr" class="none" style="display:none"></p>
<script>
function ab2b64(b){const u=new Uint8Array(b);let s='';for(let i=0;i<u.length;i+=0x8000)s+=String.fromCharCode.apply(null,u.subarray(i,i+0x8000));return btoa(s).replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'');}
function pkUB64(s){s=s.replace(/-/g,'+').replace(/_/g,'/');while(s.length%4)s+='=';const bin=atob(s);const u=new Uint8Array(bin.length);for(let i=0;i<bin.length;i++)u[i]=bin.charCodeAt(i);return u;}
async function pkLogin(){
  const btn=document.getElementById('pkBtn'),err=document.getElementById('pkErr');btn.disabled=true;err.style.display='none';
  try{
    const o=await(await fetch('/auth/passkey/login/begin')).json();
    const a=await navigator.credentials.get({publicKey:{challenge:pkUB64(o.challenge),timeout:o.timeout,rpId:o.rpId,userVerification:o.userVerification||'preferred',allowCredentials:[]}});
    const r=await fetch('/auth/passkey/login/finish',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({id:a.id,rawId:ab2b64(a.rawId),type:a.type,clientExtensionResults:{},response:{authenticatorData:ab2b64(a.response.authenticatorData),clientDataJSON:ab2b64(a.response.clientDataJSON),signature:ab2b64(a.response.signature),userHandle:a.response.userHandle?ab2b64(a.response.userHandle):null}})});
    if(!r.ok)throw new Error((await r.text()).slice(0,120)||('HTTP '+r.status));
    location.href='/me';
  }catch(e){err.textContent='Passkey: '+e.message;err.style.display='block';btn.disabled=false;}
}
</script>
<p class="fine">{{T "login.fine"}}</p>
</div>
<div class="foot"><a href="/">&#8592; {{T "foot.home"}} etunnel</a><span>&middot;</span><a href="/pricing">{{T "nav.pricing"}}</a><span>&middot;</span><a href="https://github.com/topcheer/etunnel">{{T "nav.docs"}}</a><span>&middot;</span><a href="/terms">{{T "foot.terms"}}</a><span>&middot;</span><a href="/privacy">{{T "foot.privacy"}}</a></div>
<div class="langrow">{{.LangSwitch}}</div>
</div>
</body></html>`

	lang := pickLang(r)
	tpl := template.Must(template.New("l").Funcs(template.FuncMap{
		"T": func(key string) template.HTML { return template.HTML(T(lang, key)) },
	}).Parse(loginHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = tpl.Execute(w, map[string]any{"Providers": providers, "Lang": lang, "Dir": langDir(lang), "LangSwitch": template.HTML(langSwitchHTML(lang))})
}

func providerLabel(p string) string {
	switch p {
	case "google":
		return "Google"
	case "gitlab":
		return "GitLab"
	case "github":
		return "GitHub"
	case "apple":
		return "Apple"
	}
	return p
}

// providerIcon returns the inline brand mark (official simplified paths).
func providerIcon(p string) template.HTML {
	switch p {
	case "google":
		return template.HTML(`<svg viewBox="0 0 48 48"><path fill="#EA4335" d="M24 9.5c3.54 0 6.71 1.22 9.21 3.6l6.85-6.85C35.9 2.38 30.47 0 24 0 14.62 0 6.51 5.38 2.56 13.22l7.98 6.19C12.43 13.72 17.74 9.5 24 9.5z"/><path fill="#4285F4" d="M46.98 24.55c0-1.57-.15-3.09-.38-4.55H24v9.02h12.94c-.58 2.96-2.26 5.48-4.78 7.18l7.73 6c4.51-4.18 7.09-10.36 7.09-17.65z"/><path fill="#FBBC05" d="M10.53 28.59c-.48-1.45-.76-2.99-.76-4.59s.27-3.14.76-4.59l-7.98-6.19C.92 16.46 0 20.12 0 24c0 3.88.92 7.54 2.56 10.78l7.97-6.19z"/><path fill="#34A853" d="M24 48c6.48 0 11.93-2.13 15.89-5.81l-7.73-6c-2.15 1.45-4.92 2.3-8.16 2.3-6.26 0-11.57-4.22-13.47-9.91l-7.98 6.19C6.51 42.62 14.62 48 24 48z"/></svg>`)
	case "gitlab":
		return template.HTML(`<svg viewBox="0 0 48 48"><path fill="#E24329" d="M24 44 33.1 16h-18.2L24 44z"/><path fill="#FC6D26" d="M24 44 14.9 16H4.5L24 44z"/><path fill="#FCA326" d="M4.5 16 .9 27c-.3 1.1.03 2.3.9 3L24 44 4.5 16z"/><path fill="#FC6D26" d="M24 44 33.1 16h10.4L24 44z"/><path fill="#FCA326" d="M43.5 16 47.1 27c.3 1.1-.03 2.3-.9 3L24 44 43.5 16z"/><path fill="#E24329" d="M4.5 16H14.9l-4.1-12c-.2-.6-1-.6-1.2 0L4.5 16z"/><path fill="#E24329" d="M43.5 16H33.1l4.1-12c.2-.6 1-.6 1.2 0L43.5 16z"/></svg>`)
	case "github":
		return template.HTML(`<svg viewBox="0 0 16 16" fill="#e6edf3"><path d="M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82a7.5 7.5 0 0 1 2-.27c.68 0 1.36.09 2 .27 1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38A8.01 8.01 0 0 0 16 8c0-4.42-3.58-8-8-8z"/></svg>`)
	case "apple":
		return template.HTML(`<svg viewBox="0 0 24 24" fill="#e6edf3"><path d="M17.05 12.54c-.02-2.36 1.93-3.5 2.02-3.55-1.1-1.61-2.82-1.83-3.43-1.85-1.46-.15-2.85.86-3.59.86-.74 0-1.88-.84-3.09-.82-1.59.02-3.06.92-3.88 2.35-1.65 2.87-.42 7.11 1.18 9.44.79 1.14 1.73 2.42 2.96 2.37 1.19-.05 1.64-.77 3.08-.77 1.44 0 1.84.77 3.09.75 1.28-.02 2.09-1.16 2.87-2.31.9-1.32 1.27-2.6 1.29-2.66-.03-.01-2.48-.95-2.5-3.81zM14.62 5.6c.65-.79 1.09-1.89.97-2.98-.94.04-2.08.63-2.75 1.41-.6.7-1.13 1.82-.99 2.89 1.05.08 2.12-.53 2.77-1.32z"/></svg>`)
	}
	return ""
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	// #295: logout is a real revocation - bump the account's session epoch
	// so every cookie minted before this point stops verifying, not just
	// the presenting one.
	if email := s.sessionEmail(r); email != "" {
		s.accounts.Mutate(email, func(a *Account) { a.SessionEpoch++ })
	}
	http.SetCookie(w, &http.Cookie{Name: "et_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/pricing", http.StatusSeeOther)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	email := s.sessionEmail(r)
	if email == "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	// sessionEmail already verified existence, but the account can be removed
	// between the two lookups (GC, admin delete, PG poll): dereferencing a nil
	// acct here turned every later visit into a 500 on a page that no longer
	// offers /logout (#224).
	acct, ok := s.accounts.LookupEmail(email)
	if !ok {
		http.SetCookie(w, &http.Cookie{Name: "et_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	tier := s.cfg.Tiers[acct.Tier]
	maxDomains := 0
	if tier != nil {
		maxDomains = tier.CustomDomains
	}

	meHTML := `<!doctype html>
<html lang="{{.Lang}}" dir="{{.Dir}}"><head><meta charset="utf-8">
` + analyticsSnippet + `
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{T "me.title"}}</title>
<link rel="icon" href="` + portalFavicon + `">
<style>` + portalCSS + `
body{padding-bottom:4rem}
.wrap{max-width:1000px;margin:0 auto;padding:2.5rem 1.5rem}
.pagehead{margin-bottom:1.8rem}
.pagehead h1{font-size:1.55rem;font-weight:800;letter-spacing:-.02em}
.pagehead .sub{color:var(--dim);font-size:.84rem;margin-top:.3rem}
.grid{display:grid;grid-template-columns:1fr 1fr;gap:1rem;align-items:start}
.wide{grid-column:1/-1}
.tier{font-size:1.3rem;font-weight:800;line-height:1.2;color:var(--green);text-transform:capitalize;font-family:'Fraunces',Georgia,serif}
.key{display:flex;gap:.5rem;flex-wrap:wrap}
.key input{flex:1 1 12rem;min-width:0;font-size:.78rem;color:var(--green);letter-spacing:.02em;font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace}
.chips{display:flex;flex-wrap:wrap;gap:.4rem;margin-bottom:1rem;min-height:1.6rem;align-items:center}
.chip{border:1px solid var(--line);border-radius:99px;padding:.18rem .65rem;font-size:.76rem;background:var(--panel2)}
.empty{color:var(--dim);font-size:.78rem}
.zone{border-color:rgba(191,75,55,.4)}
.msg{margin-top:1.2rem;font-size:.82rem;min-height:1.3rem;color:var(--dim)}
.msg.ok{color:var(--green)}.msg.err{color:var(--red)}
.toast{position:fixed;top:1.1rem;right:1.1rem;z-index:99;display:flex;flex-direction:column;gap:.5rem;max-width:22rem}
.toast .t{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:.7rem 1rem;font-size:.82rem;box-shadow:0 14px 40px -12px rgba(36,43,33,.3);animation:tin .18s ease-out}
.toast .t.err{border-color:rgba(191,75,55,.5);color:var(--red)}
.toast .t.ok{border-color:rgba(74,143,106,.55);color:var(--green)}
@keyframes tin{from{opacity:0;transform:translateY(-6px)}to{opacity:1;transform:none}}
@media(max-width:700px){.wrap{padding:1.7rem 1rem}.pagehead h1{font-size:1.35rem}.grid{grid-template-columns:1fr}}
</style></head><body>
<nav>
  <a class="logo" href="/">` + logoMark + ` etunnel</a>
  <div class="links"><a href="/#quickstart">{{T "nav.quickstart"}}</a><a href="/pricing">{{T "nav.pricing"}}</a><a href="https://github.com/topcheer/etunnel">{{T "nav.docs"}}</a><a href="/logout">{{T "nav.signout"}}</a></div>
</nav>
<main class="wrap">
<header class="pagehead">
  <h1>{{T "me.h1"}}</h1>
  <p class="sub">{{.SubLine}}</p>
</header>
<div class="grid">
  <section class="card">
    <h2>{{T "me.plan.h"}}</h2>
    <p class="hint">{{T "me.plan.hint"}}</p>
    <div class="row" style="margin:.8rem 0 .35rem"><span class="tier">{{.Tier}}</span></div>
    {{if .Expires}}<div class="row" style="margin-bottom:.9rem"><span class="badge">{{.ExpiresLine}}</span></div>{{end}}
    <p class="hint" style="margin-bottom:1.1rem">{{.MaxDomainsLine}}</p>
    <div class="row"><a class="btn" href="/pricing">{{T "me.plan.sub"}}</a><button class="btn ghost" onclick="act('cancel')">{{T "me.plan.cancel"}}</button></div>
  </section>
  <section class="card">
    <h2>{{T "me.key.h"}}</h2>
    <p class="hint" style="margin-bottom:.9rem">{{T "me.key.hint"}}</p>
    <div class="key"><input id="apikey" value="{{.Key}}" readonly><button class="btn ghost" onclick="copyKey(this)">{{T "me.key.copy"}}</button><button class="btn ghost" onclick="act('reset')">{{T "me.key.reset"}}</button></div>
  </section>
  <section class="card wide">
    <h2>{{T "me.pk.h"}}</h2>
    <p class="hint" style="margin-bottom:.9rem">{{T "me.pk.hint"}}</p>
    <div id="pkList" class="chips" style="margin-bottom:.8rem"><span class="empty">...</span></div>
    <div class="row"><button class="btn" onclick="pkAdd()">{{T "me.pk.add"}}</button></div>
  </section>
  <section class="card wide">
    <h2>{{T "me.dom.h"}}</h2>
    <p class="hint" style="margin-bottom:.9rem">{{T "me.dom.hint"}}</p>
    <div class="chips">{{range .DomainList}}<span class="chip">{{.}} <a href="#" onclick="domRemove('{{.}}');return false" style="color:var(--red)" title="{{T "me.dom.remove"}}">&times;</a></span>{{else}}<span class="empty">{{T "me.dom.none"}}</span>{{end}}</div>
    <div class="row"><input id="dom" placeholder="my-sub" style="flex:1 1 12rem" oninput="domTyped()"><button class="btn" id="domAdd" onclick="addDom()">{{T "me.dom.add"}}</button><button class="btn ghost" onclick="delDom()">{{T "me.dom.remove"}}</button></div>
    <p class="hint" id="domStatus" style="margin-top:.5rem;min-height:1.1rem"></p>
    <div class="row" id="domBuyWrap" style="display:none;margin-top:.3rem">
      <button class="btn" style="font-size:.78rem;padding:.4rem .8rem" onclick="domBuy('crypto')">{{T "me.dom.buy"}} &middot; crypto</button>
      <button class="btn ghost" style="font-size:.78rem;padding:.4rem .8rem" onclick="domBuy('paypal')">{{T "me.dom.buy"}} &middot; PayPal</button>
    </div>
    {{if .ShortDomains}}
    <div style="margin-top:1.1rem">
      <p class="hint" style="margin-bottom:.5rem">{{T "me.dom.short.h"}}</p>
      {{range .ShortDomains}}
      <div class="row" style="justify-content:space-between;align-items:center;gap:.6rem;flex-wrap:wrap;margin-bottom:.4rem">
        <span>{{if .Name}}<span class="chip">{{.Name}}</span>{{else}}<span class="chip empty">{{.Len}}</span>{{end}} <small class="hint">{{.State}}</small></span>
        <span class="row" style="gap:.4rem;flex-wrap:nowrap">
          {{if .Released}}<button class="btn ghost" style="font-size:.78rem;padding:.3rem .7rem" onclick="domRestore('{{.Name}}')">{{T "me.dom.short.restore"}}</button>{{end}}
          {{if .Renewable}}<button class="btn" style="font-size:.78rem;padding:.3rem .7rem" onclick="domRenew('crypto','{{.Name}}')">{{T "me.dom.short.renew"}} &middot; crypto</button><button class="btn ghost" style="font-size:.78rem;padding:.3rem .7rem" onclick="domRenew('paypal','{{.Name}}')">{{T "me.dom.short.renew"}} &middot; PayPal</button>{{end}}
        </span>
      </div>
      {{end}}
    </div>
    {{end}}
  </section>
  <section class="card wide zone">
    <h2>{{T "me.zone.h"}}</h2>
    <p class="hint" style="margin-bottom:1rem">{{T "me.zone.hint"}}</p>
    <button class="btn danger" onclick="if(confirm('{{.ZoneConfirm}}'))act('close')">{{T "me.zone.close"}}</button>
  </section>
</div>
<div class="toast" id="toast"></div>
<p id="msg" class="msg"></p>
</main>
<script>
const email = {{.EmailJS}};
// Toast: visible, auto-dismissing feedback for every action outcome - the
// old #msg line sat below the fold, so API errors were effectively silent.
function toast(text, kind){
  const host = document.getElementById('toast');
  const t = document.createElement('div');
  t.className = 't ' + (kind || 'err');
  t.textContent = text;
  host.appendChild(t);
  setTimeout(() => t.remove(), kind === 'ok' ? 2600 : 6000);
}
async function act(a, body){
  const res = await fetch('/me/'+a, {method:'POST',headers:{'content-type':'application/json'},
    body: JSON.stringify(body||{email})});
  const data = await res.json().catch(()=>({}));
  const el = document.getElementById('msg');
  el.className = 'msg ' + (res.ok ? 'ok' : 'err');
  el.textContent = res.ok ? (data.message||data.apiKey||'{{.MsgDone}}') : (data.error||'{{.MsgFailed}}');
  toast(res.ok ? (data.message||'{{.MsgDone}}') : (data.error||'{{.MsgFailed}}'), res.ok ? 'ok' : 'err');
  if (res.ok) setTimeout(()=>location.reload(), 900);
}
function addDom(){ act('domain', {email, domain: document.getElementById('dom').value, remove:false}); }
function delDom(){ act('domain', {email, domain: document.getElementById('dom').value, remove:true}); }
// A chip's own remove. A 1-3 character name is only released: it stays
// reserved for this account until its purchase expires (restore or renew it
// below meanwhile).
function domRemove(name){
  if (!confirm(({{.DomRemoveConfirmJS}}).replace('%name%', name))) return;
  act('domain', {email, domain: name, remove: true});
}
// Put a released short name back in use: the record still covers it.
function domRestore(name){ act('domain', {email, domain: name, remove: false}); }
// Renew a short subdomain: the checkout names the record, so the payment
// extends it by a period instead of adding a new purchase.
async function domRenew(provider, name){
  try {
    const res = await fetch('/api/billing/checkout', {method:'POST',
      headers:{'content-type':'application/json'},
      body: JSON.stringify({tier: 'short-domain-' + name.length, provider, renew: name})});
    const data = await res.json();
    if (res.ok && data.url) { location.href = data.url; return; }
    toast(data.error || ({{.MsgFailedJS}}), 'err');
  } catch (e) { toast(String(e.message || e), 'err'); }
}
// Debounced availability check: 2s after typing stops, ask the server
// whether the subdomain is taken and block Add when it is (#79 follow-up:
// report conflicts inline instead of failing the submit).
let domTimer = null;
const domSt = () => document.getElementById('domStatus');
function domTyped(){
  clearTimeout(domTimer);
  domSt().textContent = '';
  document.getElementById('domAdd').disabled = false;
  const v = document.getElementById('dom').value.trim();
  if (!v) return;
  domSt().textContent = '{{.DomChecking}}';
  domTimer = setTimeout(async () => {
    try {
      const res = await fetch('/me/domain-check?d=' + encodeURIComponent(v));
      const j = await res.json();
      if (res.status === 400) { domSt().textContent = j.reason === 'invalid' ? '{{.DomInvalid}}' : ''; document.getElementById('domAdd').disabled = j.reason === 'invalid'; return; }
      // A name the service keeps: not for anyone, whatever this account holds.
      if (j.reason === 'reserved') { domSt().textContent = j.domain + ': {{.DomKept}}'; document.getElementById('domBuyWrap').style.display = 'none'; window.domProduct = null; document.getElementById('domAdd').disabled = true; return; }
      // This account's own released short name: it is restorable, not for sale.
      if (j.reservedUntil) { domSt().textContent = j.domain + ': ' + ({{.DomReservedJS}}).replace('%date%', new Date(j.reservedUntil).toLocaleDateString('{{.Lang}}')); document.getElementById('domBuyWrap').style.display = 'none'; document.getElementById('domAdd').disabled = false; return; }
      if (j.premium) { domSt().textContent = j.domain + ': ' + j.price_cents/100 + ' USD ' + '{{.DomPremium}}'; document.getElementById('domBuyWrap').style.display = 'flex'; window.domProduct = j.product; document.getElementById('domAdd').disabled = false; return; }
      document.getElementById('domBuyWrap').style.display = 'none'; window.domProduct = null;
      if (j.ok) { domSt().textContent = j.domain + ': {{.DomFree}}'; document.getElementById('domAdd').disabled = false; }
      else { domSt().textContent = j.domain + ': {{.DomTaken}}'; document.getElementById('domAdd').disabled = true; }
    } catch (e) { toast(String(e.message || e), 'err'); }
  }, 2000);
}
// Buy the premium short-domain entitlement via checkout, then return to /me.
async function domBuy(provider){
  if (!window.domProduct) return;
  try {
    const res = await fetch('/api/billing/checkout', {method:'POST',
      headers:{'content-type':'application/json'},
      body: JSON.stringify({tier: window.domProduct, provider})});
    const data = await res.json();
    if (res.ok && data.url) { location.href = data.url; return; }
  } catch (e) { toast(String(e.message || e), 'err'); return; }
  const el = document.getElementById('msg'); el.className = 'msg err'; el.textContent = '{{.MsgFailed}}';
  toast('{{.MsgFailed}}', 'err');
}
function copyKey(btn){
  const v = document.getElementById('apikey').value;
  const done = ()=>{ btn.textContent='{{.MsgCopied}}'; setTimeout(()=>{btn.textContent='{{T "me.key.copy"}}';},1500); };
  const fail = ()=>{ btn.textContent='{{T "btn.copyfail"}}'; setTimeout(()=>{btn.textContent='{{T "me.key.copy"}}';},1500); };
  if (navigator.clipboard && navigator.clipboard.writeText) { navigator.clipboard.writeText(v).then(done, fail); } else { fail(); }
}
function pkB64(b){const u=new Uint8Array(b);let s='';for(let i=0;i<u.length;i+=0x8000)s+=String.fromCharCode.apply(null,u.subarray(i,i+0x8000));return btoa(s).replace(/\+/g,'-').replace(/\//g,'_').replace(/=+$/,'');}
function pkUB64(s){s=s.replace(/-/g,'+').replace(/_/g,'/');while(s.length%4)s+='=';const bin=atob(s);const u=new Uint8Array(bin.length);for(let i=0;i<bin.length;i++)u[i]=bin.charCodeAt(i);return u;}
async function pkRender(){
  const box=document.getElementById('pkList');if(!box)return;
  try{
    const list=await(await fetch('/auth/passkey/list')).json();
    box.innerHTML=list.length?list.map(function(p){return '<span class="chip">'+p.name+' <small style="opacity:.55">'+p.created+'</small> <a href="#" onclick="pkRemove(\''+p.id+'\',this);return false" style="color:var(--red)">\u2715</a></span>';}).join(''):'<span class="empty">{{T "me.pk.none"}}</span>';
  }catch(e){box.innerHTML='<span class="empty">-</span>';}
}
async function pkAdd(){
  const name=(prompt('{{T "me.pk.name"}}')||'').trim();
  try{
    const o=await(await fetch('/auth/passkey/register/begin')).json();
    const c=await navigator.credentials.create({publicKey:{challenge:pkUB64(o.challenge),rp:o.rp,user:{id:pkUB64(o.user.id),name:o.user.name,displayName:o.user.displayName},pubKeyCredParams:o.pubKeyCredParams,timeout:o.timeout,excludeCredentials:(o.excludeCredentials||[]).map(function(x){return {type:x.type,id:pkUB64(x.id)};}),authenticatorSelection:o.authenticatorSelection||{residentKey:'required',userVerification:'preferred'},attestation:'none'}});
    const r=await fetch('/auth/passkey/register/finish?name='+encodeURIComponent(name||'passkey'),{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({id:c.id,rawId:pkB64(c.rawId),type:c.type,clientExtensionResults:{},response:{attestationObject:pkB64(c.response.attestationObject),clientDataJSON:pkB64(c.response.clientDataJSON)}})});
    if(!r.ok)throw new Error((await r.text()).slice(0,120)||('HTTP '+r.status));
    pkRender();
  }catch(e){alert('Passkey: '+e.message);}
}
async function pkRemove(id,el){
  if(!confirm('{{T "me.pk.confirm"}}'))return;
  const r=await fetch('/auth/passkey/remove?id='+encodeURIComponent(id),{method:'POST'});
  if(r.ok)pkRender();else alert(await r.text());
}
pkRender();
</script>
<div class="langrow">{{.LangSwitch}}</div>
</body></html>`

	lang := pickLang(r)
	tr := func(k string) string { return T(lang, k) }
	// Substitute every placeholder the translations declare ({email}/{via}/
	// {name}) - word order differs per language (ja puts {name} mid-sentence),
	// so appending after lookup would leak literal braces. User-controlled
	// values stay html-escaped; the surrounding inline HTML is trusted i18n
	// content passed through as template.HTML below.
	via, namePart := "", ""
	if acct.Provider != "" {
		via = " via " + html.EscapeString(acct.Provider)
	}
	if acct.Name != "" {
		namePart = " &middot; " + html.EscapeString(acct.Name)
	}
	subLine := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(tr("me.sub"),
		"{email}", html.EscapeString(acct.Email)), "{via}", via), "{name}", namePart)
	maxDomainsLine := tr("me.plan.random")
	if maxDomains > 0 {
		maxDomainsLine = strings.ReplaceAll(tr("me.plan.maxdom"), "{n}", fmt.Sprintf("%d", maxDomains))
	}
	expiresLine := ""
	if lbl := expiresLabel(acct.ExpiresAt); lbl != "" {
		expiresLine = strings.ReplaceAll(tr("me.plan.expires"), "{date}", lbl)
	}
	// Short subdomains: each purchase is one name until it expires. The row
	// states what the record is (in use / released / name to pick) and the
	// buttons offer what may be done with it now.
	now := time.Now()
	snap, _ := s.accounts.Snapshot(acct.APIKey)
	shorts := make([]shortDomainRow, 0, len(snap.ShortDomains))
	for _, v := range shortDomainViews(snap, now) {
		row := shortDomainRow{Name: v.Name, Len: v.Len, Released: v.Released, Renewable: v.Renewable}
		key, args := "me.dom.short.until", strings.NewReplacer("{date}", v.ExpiresAt.Format("2006-01-02"))
		if v.Name == "" {
			key, args = "me.dom.short.unpicked", strings.NewReplacer("{n}", strconv.Itoa(v.Len), "{date}", v.ExpiresAt.Format("2006-01-02"))
		} else if v.Released {
			key = "me.dom.short.released"
		}
		state := args.Replace(tr(key))
		if v.Renewing {
			state += " \u00b7 " + tr("me.dom.short.renewing")
		}
		row.State = template.HTML(html.EscapeString(state))
		shorts = append(shorts, row)
	}
	tpl := template.Must(template.New("m").Funcs(template.FuncMap{
		"T": func(key string) template.HTML { return template.HTML(T(lang, key)) },
	}).Parse(meHTML))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = tpl.Execute(w, map[string]any{
		"Email":              acct.Email,
		"SubLine":            template.HTML(subLine),
		"Provider":           acct.Provider,
		"Name":               acct.Name,
		"EmailJS":            emailJSValue(acct.Email), // #195: json.Marshal escapes <,>,& - no </script> breakout
		"Tier":               acct.Tier,
		"Key":                acct.APIKey,
		"MaxDomains":         maxDomains,
		"MaxDomainsLine":     template.HTML(maxDomainsLine),
		"ExpiresLine":        template.HTML(expiresLine),
		"DomainList":         acct.Domains,
		"ShortDomains":       shorts,
		"DomRemoveConfirmJS": jsQuote(strings.ReplaceAll(tr("me.dom.remove.confirm"), "{name}", "%name%")),
		// The page substitutes these client-side, with tokens that are not
		// the translation placeholders (TestMeSubPlaceholders guards those).
		"DomReservedJS": jsQuote(strings.ReplaceAll(tr("me.dom.reserved"), "{date}", "%date%")),
		"MsgFailedJS":   jsQuote(tr("me.msg.failed")),
		"Expires":       expiresLabel(acct.ExpiresAt),
		"ZoneConfirm":   tr("me.zone.confirm"),
		"MsgDone":       tr("me.msg.done"),
		"MsgFailed":     tr("me.msg.failed"),
		"MsgCopied":     tr("btn.copied"),
		"DomChecking":   tr("me.dom.checking"),
		"DomTaken":      tr("me.dom.taken"),
		"DomKept":       tr("me.dom.kept"),
		"DomFree":       tr("me.dom.free"),
		"DomInvalid":    tr("me.dom.invalid"),
		"DomPremium":    tr("me.dom.premium"),
		"Lang":          lang, "Dir": langDir(lang),
		"LangSwitch": template.HTML(langSwitchHTML(lang)),
	})
}

func (s *Server) handleMeAction(w http.ResponseWriter, r *http.Request, action string) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	// #293: tunnel subdomains are same-site with the portal (the session
	// cookie's SameSite=Lax does not help), so the browser-supplied
	// Origin/Referer must name the portal base domain itself; a request
	// carrying neither header is not a browser submission and is rejected.
	if !s.requireSameOrigin(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"cross-origin request blocked"}`))
		return
	}
	session := s.sessionEmail(r)
	if session == "" {
		http.Error(w, `{"error":"login required"}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		Email, Domain string
		Remove        bool
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
		return
	}
	// Authorization: only the session owner may act on their account.
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email != session {
		http.Error(w, `{"error":"cannot act on another account"}`, http.StatusForbidden)
		return
	}
	// #363: capture the CURRENT key under the store lock BEFORE anything can
	// rotate it - LookupEmail hands out the live pointer, so reading
	// acct.APIKey after ResetKey would observe the NEW key and make the
	// kick-by-key a no-op (stolen-key tunnels survive). Session holders keep
	// handshake copies of the OLD key and must be matched against it.
	acct, ok := s.accounts.LookupEmail(email)
	if !ok {
		http.Error(w, `{"error":"no account"}`, http.StatusNotFound)
		return
	}
	var currentKey string
	s.accounts.Mutate(email, func(a *Account) { currentKey = a.APIKey })
	switch action {
	case "reset":
		oldKey := currentKey
		key, ok := s.accounts.ResetKey(email)
		if !ok {
			http.Error(w, `{"error":"reset failed"}`, http.StatusInternalServerError)
			return
		}
		// #295: revoking the key also revokes browser sessions - bump the
		// epoch so a stolen cookie cannot keep using the dashboard (the
		// response still carries the new key; the caller re-logs in).
		s.accounts.Mutate(email, func(a *Account) { a.SessionEpoch++ })
		// #351/#363: reset tears down tunnels authenticated by the OLD key.
		s.kickSessionsByAccount(oldKey, "API key reset")
		writeJSON(w, http.StatusOK, map[string]string{"apiKey": key, "message": "API key reset (old key revoked)"})
	case "cancel":
		if acct.Tier == "free" {
			writeJSON(w, http.StatusOK, map[string]string{"message": "already on free"})
			return
		}
		s.accounts.CancelSubscription(email)
		// #351: cancelled entitlement stops serving immediately; live tunnels
		// are closed so the free-tier limits re-apply on the next connect.
		if a, ok := s.accounts.LookupEmail(email); ok {
			s.kickSessionsByAccount(a.APIKey, "subscription cancelled")
		}
		writeJSON(w, http.StatusOK, map[string]string{"message": "subscription cancelled - back on free tier"})
	case "domain":
		s.domainAction(w, acct, req.Domain, req.Remove)
	case "close":
		// Only allow closing accounts with no active tunnels.
		// #350: cascade-close the holder's tunnels INSTEAD of racing a
		// pre-check - closing first makes the subsequent delete authoritative
		// (a tunnel opened between check and delete would have survived).
		if closed := s.kickSessionsByAccount(currentKey, "account closed by owner"); closed > 0 {
			s.logf("portal: account %s closed, %d live tunnel(s) cascaded", email, closed)
		}
		// #366: a failed persistence would resurrect the account on restart.
		if err := s.accounts.DeleteWithError(acct.APIKey); err != nil {
			s.logf("portal: account %s delete failed: %v", email, err)
			http.Error(w, `{"error":"delete failed; the account may reappear after restart"}`, http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "et_session", Value: "", Path: "/", MaxAge: -1})
		writeJSON(w, http.StatusOK, map[string]string{"message": "account closed"})
	default:
		http.Error(w, `{"error":"unknown action"}`, http.StatusNotFound)
	}
}

// domainAction serves the "domain" case of handleMeAction: add (with
// cross-account uniqueness) or remove a custom subdomain on acct.
func (s *Server) domainAction(w http.ResponseWriter, acct *Account, rawDomain string, remove bool) {
	dom := normalizeSubdomainInput(rawDomain, s.cfg.Domain)
	if dom == "" || !validSubdomain(dom) {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid subdomain: " + subdomainError(dom),
			"got":   strings.ToLower(strings.TrimSpace(rawDomain)),
		})
		return
	}
	tier := s.cfg.Tiers[acct.Tier]
	if tier == nil {
		http.Error(w, `{"error":"unknown tier"}`, http.StatusInternalServerError)
		return
	}
	_, isShort := shortDomainPriceCents(dom, false)
	if remove {
		var reservedUntil time.Time
		s.accounts.Mutate(acct.Email, func(a *Account) {
			a.Domains = removeStr(a.Domains, dom)
			// A sold name's record - short or fixed - outlives the removal
			// until its expiry: the name stays reserved for its owner, who can
			// restore or renew it (short_domain.go). It takes no new unit. A
			// name the plan quota covers has no record: nothing to keep.
			reservedUntil, _ = a.releaseShortDomain(dom, time.Now())
		})
		resp := map[string]string{"message": "removed " + dom}
		if !reservedUntil.IsZero() {
			resp["reservedUntil"] = reservedUntil.UTC().Format(time.RFC3339)
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if s.subdomainTakenBy(acct.Email, dom) {
		http.Error(w, `{"error":"subdomain already taken by another account"}`, http.StatusConflict)
		return
	}
	// A sold subdomain needs a purchased record: a premium short one (1-3
	// chars) always; a fixed one (4-63 chars, partner product) unless the plan
	// quota still covers it. The record is one still to pick a name, or the
	// released one that keeps this very name;
	// Free accounts can buy one without a paid tier. acct is the LIVE
	// account (Lookup hands out the pointer), so the question is answered
	// under the store lock, inside the claim - a read out here raced the
	// claim that binds the record (race detector: claimShortDomain write vs
	// shortDomainSlot read in TestShortDomainConcurrentClaimsSpendOnePurchase).
	// Atomic claim (#101): uniqueness + tier/entitlement gate + append in
	// one critical section - the lock-free takenBy precheck above raced
	// concurrent Mutates and let two accounts register the same name.
	now := time.Now()
	noRecord := false // set under the lock: no live record covers the name
	kept := false     // set under the lock: the service keeps the name
	claimed := s.accounts.TryClaimDomain(acct.Email, dom, func(a *Account) bool {
		// A name the service keeps (reserved_names.go) is nobody's to
		// register. A re-add by the account that already has it was answered
		// before this closure ran; what is left to honour is the account's own
		// live purchase on that name, bought before it was kept.
		if reservedSubdomain(dom) && !a.holdsShortDomain(dom, now) {
			kept = true
			return false
		}
		// One purchase, one name: the claim records the name on the
		// record in the SAME critical section as the append, so a
		// concurrent second claim cannot reuse it (a fresh slice -
		// snapshots may still hold the old one).
		if isShort || len(dom) >= customDomainMinLen {
			if idx := a.shortDomainSlot(dom, now); idx >= 0 {
				a.claimShortDomain(dom, idx)
				return true
			}
			if isShort {
				noRecord = true
				return false // no live record covers this name (lost the race)
			}
		}
		// No record covers it: a 4-63 character name may still be one of
		// the plan's own custom domains. A name a purchase holds - short or
		// fixed - is not one of the plan's: its unit pays for it.
		return a.planDomainCount(now) < tier.CustomDomains
	})
	if !claimed {
		if kept {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": dom + " is kept by the service and cannot be registered - choose another name",
				"code":  "subdomain_reserved",
			})
			return
		}
		if s.subdomainTakenBy(acct.Email, dom) {
			http.Error(w, `{"error":"subdomain already taken by another account"}`, http.StatusConflict)
			return
		}
		// A claim that lost the race for a record's one name (another add
		// registered it first) is a purchase question, not a quota one.
		if noRecord {
			writePremiumRequired(w, dom)
			return
		}
		http.Error(w, `{"error":"tier domain limit reached (upgrade for more)"}`, http.StatusForbidden)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "domain " + dom + " added"})
}

// writePremiumRequired answers 402 for a premium short name the account holds
// no unused entitlement for: the body names the product that unlocks it.
func writePremiumRequired(w http.ResponseWriter, dom string) {
	price, _ := shortDomainPriceCents(dom, false)
	writeJSON(w, http.StatusPaymentRequired, map[string]any{
		"error":       "premium subdomain: purchase required",
		"product":     shortDomainProductID(dom),
		"price_cents": price,
	})
}

// shortDomainPriceCents prices premium short subdomains (1-3 chars), one
// time per subscription period on the account that buys them: 1 char $3,
// 2 chars $2, 3 chars $1. Longer subdomains are free (0, false). Crypto
// checkout floors near $2, so the 3-char $1 price is PayPal/card only -
// crypto pays the 2-char $2 price at minimum, documented on the page.
func shortDomainPriceCents(dom string, crypto bool) (int64, bool) {
	switch len(dom) {
	case 1:
		return 300, true
	case 2:
		return 200, true
	case 3:
		if crypto {
			return 200, true
		}
		return 100, true
	}
	return 0, false
}

// shortDomainProductID is the checkout product id for a premium short
// domain purchase ("short-domain-<n>" where n is the name length).
func shortDomainProductID(dom string) string { return "short-domain-" + fmt.Sprintf("%d", len(dom)) }

// shortDomainSKUCents maps a checkout product id back to its price in cents
// (PayPal/card; crypto floors at $2).
func shortDomainSKUCents(product string, crypto bool) (int64, bool) {
	switch product {
	case "short-domain-1":
		return 300, true
	case "short-domain-2":
		return 200, true
	case "short-domain-3":
		if crypto {
			return 200, true
		}
		return 100, true
	}
	return 0, false
}

// accountMayUseShortDomain reports whether the account may register the
// premium short subdomain dom without a new purchase: it already holds the
// name, or a live record of that exact length covers it - one whose name is
// not picked yet, or the released one that keeps this very name. (A record
// outlives a paid tier to the end of its period; a Free account can buy a
// short domain without a subscription.)
func accountMayUseShortDomain(a *Account, dom string, now time.Time) bool {
	return a.mayUseShortDomain(dom, now)
}

// subdomainTakenBy reports whether dom is registered on an account other
// than owner (the cross-account uniqueness rule shared by the add path and
// the availability check).
func (s *Server) subdomainTakenBy(owner, dom string) bool {
	now := time.Now()
	for _, a := range s.accounts.List() {
		// A name a live short-domain record of another account binds is
		// taken too: in use, or released and reserved until its expiry.
		if a.Email != owner && (containsStr(a.Domains, dom) || a.holdsShortDomain(dom, now)) {
			return true
		}
	}
	return false
}

// handleDomainCheck reports whether a custom subdomain is available for
// the signed-in account (taken = registered on another account). Called by
// the /me page's debounced input check so users see conflicts before they
// submit; the POST still re-checks as the authority.
func (s *Server) handleDomainCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	session := s.sessionEmail(r)
	if session == "" {
		http.Error(w, `{"error":"login required"}`, http.StatusUnauthorized)
		return
	}
	dom := normalizeSubdomainInput(r.URL.Query().Get("d"), s.cfg.Domain)
	if dom == "" || !validSubdomain(dom) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "reason": "invalid"})
		return
	}
	acct := Account{}
	if a, ok := s.accounts.LookupEmail(session); ok {
		acct, _ = s.accounts.Snapshot(a.APIKey)
	}
	// A name the service keeps is nobody's to register. The one exception
	// is an account that already has it - registered before it was kept, or
	// held by its own live purchase - and that account is answered below
	// like anyone else.
	if reservedSubdomain(dom) && !containsStr(acct.Domains, dom) && !acct.holdsShortDomain(dom, time.Now()) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": "reserved", "domain": dom})
		return
	}
	if s.subdomainTakenBy(session, dom) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "reason": "taken", "domain": dom})
		return
	}
	resp := map[string]any{"ok": true, "domain": dom}
	if price, isShort := shortDomainPriceCents(dom, false); isShort {
		if !accountMayUseShortDomain(&acct, dom, time.Now()) {
			resp["premium"], resp["price_cents"], resp["product"] = true, price, shortDomainProductID(dom)
		} else if idx := acct.shortDomainSlot(dom, time.Now()); idx >= 0 && acct.ShortDomains[idx].Released {
			// The owner's own released record keeps the name for them: say
			// until when, so the page calls it a restore and not a purchase.
			resp["reservedUntil"] = acct.ShortDomains[idx].ExpiresAt.UTC().Format(time.RFC3339)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func jsonDecodeBody(r *http.Request, v any) error {
	// #293: state-changing endpoints accept application/json only. Enforcing
	// the media type kills the text/plain CORS simple-request surface (no
	// preflight, cookie-bearing) that a same-site tunnel page could drive.
	ct := r.Header.Get("Content-Type")
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || mt != "application/json" {
		return errNotJSONBody
	}
	return json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(v)
}

// errNotJSONBody reports a missing or non-JSON Content-Type (#293).
var errNotJSONBody = fmt.Errorf("etunnel: Content-Type must be application/json")

func validSubdomain(s string) bool {
	if len(s) == 0 || len(s) > maxSubdomainLen {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return s[0] != '-' && s[len(s)-1] != '-'
}

// subdomainError explains why a value cannot be a custom subdomain, for the
// 400 body (users repeatedly pasted full hostnames into the "my-sub" field
// and got an opaque rejection - see the Nov 11 400 burst).
func subdomainError(s string) string {
	switch {
	case s == "":
		return `"domain" is required (just the subdomain part, e.g. my-sub)`
	case len(s) == 0:
		return `"domain" is required (just the subdomain part, e.g. my-sub)`
	case len(s) > maxSubdomainLen:
		return `too long: subdomains are 1-63 characters (a-z, 0-9, -)`
	case s[0] == '-' || s[len(s)-1] == '-':
		return `cannot start or end with a hyphen`
	default:
		return `invalid character(s): use a-z, 0-9 and - only (no dots, underscores or spaces) - just the subdomain part, e.g. my-sub`
	}
}

// normalizeSubdomainInput accepts what users actually paste into the
// "my-sub" field and returns the subdomain part: strips a scheme and path,
// drops the service domain suffix, and takes the first label of any
// remaining dotted hostname ("my-sub.t.etun.uk" / "my-sub.com" -> "my-sub").
// It deliberately never invents a value: if nothing label-like remains the
// original string is returned and the caller's validity check reports it.
func normalizeSubdomainInput(v, domain string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if domain != "" {
		s = strings.TrimSuffix(s, "."+strings.ToLower(domain))
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	return strings.Trim(s, "-")
}

func containsStr(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func removeStr(xs []string, v string) []string {
	out := xs[:0]
	for _, x := range xs {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// shortDomainRow is one short-subdomain record on the /me page.
type shortDomainRow struct {
	Name      string
	Len       int
	State     template.HTML
	Released  bool
	Renewable bool
}

// jsQuote renders s as a JavaScript string literal for the page's scripts:
// translations carry quotes and apostrophes a raw '{{...}}' would break on.
func jsQuote(s string) template.JS {
	b, err := json.Marshal(s)
	if err != nil {
		return template.JS(`""`)
	}
	return template.JS(b)
}

// expiresLabel renders the subscription end date (empty for no-expiry).
func expiresLabel(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	left := time.Until(t)
	if left < 0 {
		return t.Format("2006-01-02") + " (lapsed)"
	}
	return fmt.Sprintf("%s (%d days left)", t.Format("2006-01-02"), int(left.Hours()/24))
}
