package server

// The "connecting" interstitial: a small page etunnel itself answers before
// a FREE tunnel's page, at most once per visitor per tunnel in a time window,
// continuing to the tunnel on its own after a couple of seconds. It is off by
// default (InterstitialConfig), and it is the only promotion that touches
// tunnel traffic - by answering the request itself. The visitor's content is
// never rewritten: a banner or drawer inside tenant pages would need a
// response rewriter across gzip/br, CSP and caches.
//
// Who never sees it: paid plans, anything that is not a navigation a person
// started in a browser (APIs, webhooks, XHR/fetch, WebSocket upgrades, form
// posts, redirects, prerender, monitors), crawlers (no Sec-Fetch-User on a
// non-user navigation), and visitors who saw it recently (cookie, with a
// per-tunnel per-IP fallback for visitors that refuse cookies).

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// InterstitialCookie remembers the last show. It is a first-party cookie on
// the tunnel hostname, so the cap is per visitor and per tunnel.
const InterstitialCookie = "__et_seen"

// interstitialSeenCap bounds the cookie-less fallback table; entries older
// than the window are swept when it is reached.
const interstitialSeenCap = 10000

type interstitialState struct {
	every   time.Duration
	seconds int

	mu   sync.Mutex
	seen map[string]time.Time // "subdomain|visitor ip" -> last show
}

func newInterstitialState(c InterstitialConfig) *interstitialState {
	every := c.Every
	if every <= 0 {
		every = 2 * time.Hour
	}
	if every < time.Minute {
		every = time.Minute
	}
	secs := c.Seconds
	if secs <= 0 {
		secs = 2
	}
	if secs > 10 {
		secs = 10
	}
	return &interstitialState{every: every, seconds: secs, seen: make(map[string]time.Time)}
}

// serve answers the request with the interstitial and reports true when it
// did; false means the request must go to the tunnel unchanged.
func (it *interstitialState) serve(w http.ResponseWriter, r *http.Request, sess *Session) bool {
	if sess.tier == nil || sess.tier.Rank != 0 { // paid plans never
		return false
	}
	if r.Method != http.MethodGet || strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	// Only a navigation a person started: a typed or bookmarked address, a
	// clicked link. Redirects, meta refresh, prerender, scripts, monitoring
	// agents and crawlers carry no Sec-Fetch-User and skip this page.
	if r.Header.Get("Sec-Fetch-Mode") != "navigate" ||
		r.Header.Get("Sec-Fetch-Dest") != "document" ||
		r.Header.Get("Sec-Fetch-User") != "?1" ||
		!strings.Contains(r.Header.Get("Accept"), "text/html") {
		return false
	}
	// The continuation is always a same-origin path - the request's own
	// target, never a caller-supplied absolute URL.
	target := r.URL.RequestURI()
	if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") {
		return false
	}
	now := time.Now()
	if c, err := r.Cookie(InterstitialCookie); err == nil {
		if ts, err := strconv.ParseInt(c.Value, 10, 64); err == nil && now.Sub(time.Unix(ts, 0)) < it.every {
			return false
		}
	}
	if !it.mark(sess.sub+"|"+clientIP(r).String(), now) {
		return false
	}
	it.render(w, r, target)
	return true
}

// mark records a show for a cookie-less visitor and reports whether this
// visitor may be shown one now.
func (it *interstitialState) mark(key string, now time.Time) bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	if t, ok := it.seen[key]; ok && now.Sub(t) < it.every {
		return false
	}
	if len(it.seen) >= interstitialSeenCap {
		for k, t := range it.seen {
			if now.Sub(t) >= it.every {
				delete(it.seen, k)
			}
		}
	}
	it.seen[key] = now
	return true
}

func (it *interstitialState) render(w http.ResponseWriter, r *http.Request, target string) {
	http.SetCookie(w, &http.Cookie{
		Name:     InterstitialCookie,
		Value:    strconv.FormatInt(time.Now().Unix(), 10),
		Path:     "/",
		MaxAge:   int(it.every.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, interstitialHTML(r.Host, target, pickLang(r), it.seconds))
}

// interstitialHTML renders the page. target is a same-origin path (the
// caller has checked it starts with a single slash); it is escaped once for
// the attribute and once as a JavaScript string literal.
func interstitialHTML(host, target, lang string, secs int) string {
	js, _ := json.Marshal(target)
	title := strings.ReplaceAll(html.EscapeString(interstitialText(lang, "connecting")),
		"{host}", `<code dir="ltr">`+html.EscapeString(host)+`</code>`)
	return `<!doctype html>
<html lang="` + lang + `" dir="` + langDir(lang) + `">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<meta http-equiv="refresh" content="` + strconv.Itoa(secs) + `;url=` + html.EscapeString(target) + `">
<title>` + html.EscapeString(host) + ` · etunnel</title>
<style>
html,body{min-height:100%;margin:0}
body{display:flex;flex-direction:column;align-items:center;justify-content:center;gap:14px;box-sizing:border-box;min-height:100vh;padding:24px 16px 64px;text-align:center;font:16px/1.5 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;color:#2f3a34;background:#f8f3e7}
@media(prefers-color-scheme:dark){body{color:#e8e4d8;background:#1c211d}}
.ring{width:38px;height:38px;border:3px solid rgba(47,58,52,.18);border-top-color:#2f6b4f;border-radius:50%;animation:spin .9s linear infinite}
@media(prefers-color-scheme:dark){.ring{border-color:rgba(232,228,216,.18);border-top-color:#7fbf9a}}
@keyframes spin{to{transform:rotate(360deg)}}
@media(prefers-reduced-motion:reduce){.ring{animation:none}}
h1{font-size:18px;font-weight:600;margin:0;overflow-wrap:anywhere}
a{color:#2f6b4f}
@media(prefers-color-scheme:dark){a{color:#7fbf9a}}
.go{padding:8px 18px;border:1px solid currentColor;border-radius:999px;font-size:14px;text-decoration:none}
.foot{position:absolute;bottom:18px;left:16px;right:16px;font-size:12px;line-height:1.6;opacity:.7}
.foot a{text-decoration:underline}
</style>
</head>
<body>
<div class="ring" aria-hidden="true"></div>
<h1>` + title + `</h1>
<a class="go" href="` + html.EscapeString(target) + `">` + html.EscapeString(interstitialText(lang, "continue")) + `</a>
<p class="foot">` + interstitialText(lang, "via") + `</p>
<script>
(function(){var t=` + string(js) + `;var go=function(){location.replace(t+location.hash)};setTimeout(go,` + strconv.Itoa(secs*1000) + `);window.addEventListener("pageshow",function(e){if(e.persisted)go()})})();
</script>
</body>
</html>`
}
