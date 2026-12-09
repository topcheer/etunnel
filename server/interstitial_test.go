package server

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// browserNav is the request a person's navigation in a browser produces:
// a typed or bookmarked address, or a clicked link.
func browserNav(target string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://demo.t.test"+target, nil)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	r.Header.Set("Sec-Fetch-Dest", "document")
	r.Header.Set("Sec-Fetch-User", "?1")
	r.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
	return r
}

var (
	interstitialFree = &Tier{Name: "free"}
	interstitialPaid = &Tier{Name: "pro", Rank: 2}
)

func TestInterstitialOffUnlessConfigured(t *testing.T) {
	mk := func(c InterstitialConfig) *Server {
		cfg := Config{
			Domain:          "t.test",
			WSPath:          "/tunnel",
			TLS:             TLSConfig{Mode: TLSModeHTTP},
			AccountsFile:    t.TempDir() + "/accounts.json",
			Interstitial:    c,
			DefaultTier:     "free",
			DefaultPaidTier: "starter",
		}
		cfg.Tiers = DefaultTiers()
		s, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Zero value: nothing is built, so nothing can ever answer for a tunnel.
	if s := mk(InterstitialConfig{}); s.inter != nil {
		t.Fatal("interstitial state built while disabled")
	}
	if s := mk(InterstitialConfig{Enabled: true}); s.inter == nil {
		t.Fatal("interstitial state not built while enabled")
	}
}

func TestInterstitialDefaultsAreClamped(t *testing.T) {
	it := newInterstitialState(InterstitialConfig{})
	if it.every != 2*time.Hour || it.seconds != 5 {
		t.Fatalf("defaults: every=%s seconds=%d, want 2h and 5s", it.every, it.seconds)
	}
	// Both continuations of the default page must wait exactly that long.
	page := interstitialHTML("demo.t.test", "/", "en", it.seconds)
	if !strings.Contains(page, `content="5;url=/"`) || !strings.Contains(page, "setTimeout(go,5000)") {
		t.Fatalf("default page does not continue after 5s; body:\n%s", page)
	}
	it = newInterstitialState(InterstitialConfig{Every: time.Second, Seconds: 99})
	if it.every != time.Minute || it.seconds != 10 {
		t.Fatalf("clamp: every=%s seconds=%d, want 1m and 10s", it.every, it.seconds)
	}
}

func TestInterstitialGate(t *testing.T) {
	free := &Session{sub: "demo", tier: interstitialFree}
	paid := &Session{sub: "demo", tier: interstitialPaid}
	now := time.Now()
	cases := []struct {
		name string
		mut  func(r *http.Request, it *interstitialState)
		sess *Session
		want bool
	}{
		{name: "a person's first visit", sess: free, want: true},
		{name: "paid plan, never", sess: paid, want: false},
		{name: "cookie from a show inside the window", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.AddCookie(&http.Cookie{Name: InterstitialCookie, Value: strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)})
		}},
		{name: "cookie older than the window", sess: free, want: true, mut: func(r *http.Request, _ *interstitialState) {
			r.AddCookie(&http.Cookie{Name: InterstitialCookie, Value: strconv.FormatInt(now.Add(-3*time.Hour).Unix(), 10)})
		}},
		{name: "unreadable cookie counts as absent", sess: free, want: true, mut: func(r *http.Request, _ *interstitialState) {
			r.AddCookie(&http.Cookie{Name: InterstitialCookie, Value: "garbage"})
		}},
		{name: "cookie-less visitor seen from this address already", sess: free, want: false, mut: func(_ *http.Request, it *interstitialState) {
			it.mark("demo|192.0.2.1", now)
		}},
		{name: "cookie-less visitor seen on another tunnel", sess: free, want: true, mut: func(_ *http.Request, it *interstitialState) {
			it.mark("other|192.0.2.1", now)
		}},
		{name: "form post", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) { r.Method = http.MethodPost }},
		{name: "HEAD", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) { r.Method = http.MethodHead }},
		{name: "WebSocket upgrade", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.Header.Set("Upgrade", "websocket")
		}},
		{name: "redirect or script navigation (no user activation)", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.Header.Del("Sec-Fetch-User")
		}},
		{name: "embedded in a frame", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.Header.Set("Sec-Fetch-Dest", "iframe")
		}},
		{name: "API client (no Sec-Fetch headers)", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.Header.Del("Sec-Fetch-Mode")
			r.Header.Del("Sec-Fetch-Dest")
			r.Header.Del("Sec-Fetch-User")
		}},
		{name: "JSON client", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.Header.Set("Accept", "application/json")
		}},
		{name: "crawler without a Sec-Fetch-User", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.Header.Del("Sec-Fetch-User")
			r.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Googlebot/2.1)")
		}},
		{name: "target that is not a same-origin path", sess: free, want: false, mut: func(r *http.Request, _ *interstitialState) {
			r.URL.Path = ""
			r.URL.RawQuery = ""
			r.URL.Opaque = "//evil.example/x"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := browserNav("/page?x=1")
			it := newInterstitialState(InterstitialConfig{})
			if tc.mut != nil {
				tc.mut(r, it)
			}
			rec := httptest.NewRecorder()
			if got := it.serve(rec, r, tc.sess); got != tc.want {
				t.Fatalf("serve = %v, want %v", got, tc.want)
			}
			if got := rec.Body.Len() > 0; got != tc.want {
				t.Fatalf("body written = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInterstitialSecondNavigationPasses(t *testing.T) {
	it := newInterstitialState(InterstitialConfig{})
	free := &Session{sub: "demo", tier: interstitialFree}
	if !it.serve(httptest.NewRecorder(), browserNav("/"), free) {
		t.Fatal("first visit must show the page")
	}
	// The continuation arrives from the same address; with or without the
	// cookie it must go straight to the tunnel.
	if it.serve(httptest.NewRecorder(), browserNav("/"), free) {
		t.Fatal("second visit without a cookie was shown the page again")
	}
}

func TestInterstitialPage(t *testing.T) {
	it := newInterstitialState(InterstitialConfig{Every: 2 * time.Hour, Seconds: 3})
	target := `/page?q=1&next=a"b<c>&x=1`
	r := browserNav(target)
	r.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	rec := httptest.NewRecorder()
	if !it.serve(rec, r, &Session{sub: "demo", tier: interstitialFree}) {
		t.Fatal("expected the page")
	}
	resp := rec.Result()
	body := rec.Body.String()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if xr := resp.Header.Get("X-Robots-Tag"); !strings.Contains(xr, "noindex") {
		t.Fatalf("X-Robots-Tag = %q, want noindex", xr)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("Content-Security-Policy = %q", csp)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != InterstitialCookie {
		t.Fatalf("cookies = %v, want one %s", cookies, InterstitialCookie)
	}
	c := cookies[0]
	if _, err := strconv.ParseInt(c.Value, 10, 64); err != nil {
		t.Fatalf("cookie value %q is not a timestamp", c.Value)
	}
	if c.Path != "/" || c.MaxAge != 7200 || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie = %+v, want path /, Max-Age 7200, HttpOnly, SameSite=Lax", c)
	}
	uri := r.URL.RequestURI()
	wantAttr := html.EscapeString(uri)
	wantJS, _ := json.Marshal(uri)
	if !strings.Contains(body, `content="3;url=`+wantAttr+`"`) {
		t.Fatalf("meta refresh does not carry the escaped target; body:\n%s", body)
	}
	if !strings.Contains(body, `href="`+wantAttr+`"`) {
		t.Fatal("continue link does not carry the escaped target")
	}
	if !strings.Contains(body, "var t="+string(wantJS)+";") {
		t.Fatalf("script target is not a safe JavaScript string; want %s", wantJS)
	}
	if !strings.Contains(body, "location.replace(t+location.hash)") || !strings.Contains(body, "setTimeout(go,3000)") {
		t.Fatal("page does not continue to the tunnel on its own")
	}
	if !strings.Contains(body, `<html lang="zh-CN" dir="ltr">`) || !strings.Contains(body, "正在连接") || !strings.Contains(body, "继续") {
		t.Fatalf("page is not in the request's language; body:\n%s", body)
	}
	if !strings.Contains(body, `<code dir="ltr">demo.t.test</code>`) {
		t.Fatal("page does not name the tunnel host")
	}
	if !strings.Contains(body, interstitialRepo) || !strings.Contains(body, interstitialGgcode) {
		t.Fatal("page does not link etunnel and ggcode")
	}
}

func TestInterstitialLanguages(t *testing.T) {
	for _, lang := range uiLangs {
		if !interstitialHasLang(lang) {
			t.Fatalf("language %s has no complete interstitial table", lang)
		}
		d := interstitialStrings[lang]
		if !strings.Contains(d["via"], `href="`+interstitialRepo+`"`) || !strings.Contains(d["via"], `href="`+interstitialGgcode+`"`) {
			t.Fatalf("language %s: the footer must link etunnel and ggcode", lang)
		}
		if strings.ContainsAny(d["continue"], "<>") {
			t.Fatalf("language %s: the continue label must be plain text", lang)
		}
	}
	if got := interstitialText("xx", "continue"); got != "Continue" {
		t.Fatalf("unknown language: %q, want the English fallback", got)
	}
	page := interstitialHTML("demo.t.test", "/x", "ar", 2)
	if !strings.Contains(page, `<html lang="ar" dir="rtl">`) || !strings.Contains(page, "متابعة") {
		t.Fatal("Arabic page is not right-to-left")
	}
}

func TestInterstitialSeenTableIsBounded(t *testing.T) {
	it := newInterstitialState(InterstitialConfig{})
	now := time.Now()
	for i := 0; i < interstitialSeenCap; i++ {
		it.seen["s|10.0."+strconv.Itoa(i/256)+"."+strconv.Itoa(i%256)] = now.Add(-2 * it.every)
	}
	if !it.mark("fresh|192.0.2.9", now) {
		t.Fatal("a new visitor must be shown the page")
	}
	if len(it.seen) != 1 {
		t.Fatalf("expired entries were not swept: %d left", len(it.seen))
	}
}
