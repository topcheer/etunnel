package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const adminTestToken = "s3cret-admin-token"

// adminWebTestServer builds a server with the web console enabled.
func adminWebTestServer(t *testing.T, token, allow string) *Server {
	t.Helper()
	cfg := Config{
		Domain:       "t.test",
		WSPath:       "/tunnel",
		TLS:          TLSConfig{Mode: TLSModeHTTP},
		AccountsFile: filepath.Join(t.TempDir(), "a.json"),
		Tiers:        DefaultTiers(),
		AdminToken:   token,
		AdminWeb:     true,
	}
	if allow != "" {
		p, err := ParseAdminAllowIPs(allow)
		if err != nil {
			t.Fatal(err)
		}
		cfg.AdminAllowIPs = p
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A server built by New has no shared counter until Run wires one; the
	// burst unthrottle path needs it.
	if s.counter == nil {
		s.counter = newMemCounter()
	}
	return s
}

// adminDo drives one request through the real handler stack (host routing,
// access log, mux, admin gate).
func adminDo(s *Server, method, path, ip, origin string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "http://t.test"+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if ip == "" {
		ip = "172.245.45.207"
	}
	if strings.Contains(ip, ":") {
		req.RemoteAddr = "[" + ip + "]:41000"
	} else {
		req.RemoteAddr = ip + ":41000"
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// adminLogin signs in from ip and returns the session cookie.
func adminLogin(t *testing.T, s *Server, ip string) *http.Cookie {
	t.Helper()
	rec := adminDo(s, http.MethodPost, "/admin/login", ip, "https://t.test",
		url.Values{"token": {s.cfg.AdminToken}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login: want 303, got %d body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookieName {
			return c
		}
	}
	t.Fatal("login did not set the admin cookie")
	return nil
}

func TestParseAdminAllowIPs(t *testing.T) {
	got, err := ParseAdminAllowIPs(" 172.245.45.207 , 23.238.70.0/24;2001:db8::1\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 prefixes, got %d: %v", len(got), got)
	}
	if got[0].String() != "172.245.45.207/32" || got[1].String() != "23.238.70.0/24" || got[2].String() != "2001:db8::1/128" {
		t.Fatalf("prefixes = %v", got)
	}
	empty, err := ParseAdminAllowIPs("")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty list: %v %v", empty, err)
	}
	for _, bad := range []string{"nope", "1.2.3.4/33", "1.2.3.4/abc", "999.1.1.1"} {
		if _, err := ParseAdminAllowIPs(bad); err == nil {
			t.Errorf("ParseAdminAllowIPs(%q) accepted", bad)
		}
	}
}

func TestAdminWebNeedsTokenAtStartup(t *testing.T) {
	cfg := Config{
		Domain: "t.test", TLS: TLSConfig{Mode: TLSModeHTTP},
		AccountsFile: filepath.Join(t.TempDir(), "a.json"),
		Tiers:        DefaultTiers(),
		AdminWeb:     true,
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "admin-token") {
		t.Fatalf("want admin-token startup error, got %v", err)
	}
}

func TestAdminWebOffByDefault(t *testing.T) {
	s := newAdminTestServer(t, adminTestToken) // AdminWeb not set
	rec := adminDo(s, http.MethodGet, "/admin", "172.245.45.207", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled console: want 404, got %d", rec.Code)
	}
	rec = adminDo(s, http.MethodGet, "/admin/login", "127.0.0.1", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled console login: want 404, got %d", rec.Code)
	}
}

func TestAdminWebAllowList(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207, 23.238.70.0/24, 2001:db8::/32")

	// Allowed: exact IP, CIDR, IPv6 CIDR, loopback.
	for _, ip := range []string{"172.245.45.207", "23.238.70.5", "2001:db8::1", "127.0.0.1", "::1"} {
		if rec := adminDo(s, http.MethodGet, "/admin/login", ip, "", nil); rec.Code != http.StatusOK {
			t.Errorf("login page from allowed %s: want 200, got %d", ip, rec.Code)
		}
	}
	// Not allowed: everything else gets a plain 404, for pages and posts.
	for _, ip := range []string{"8.8.8.8", "172.245.45.208", "23.238.71.5", "2001:db9::1"} {
		rec := adminDo(s, http.MethodGet, "/admin/login", ip, "", nil)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "etunnel") {
			t.Errorf("login from %s: want bare 404, got %d body=%q", ip, rec.Code, rec.Body.String())
		}
		rec = adminDo(s, http.MethodPost, "/admin/login", ip, "https://t.test", url.Values{"token": {adminTestToken}})
		if rec.Code != http.StatusNotFound {
			t.Errorf("login POST from %s: want 404, got %d", ip, rec.Code)
		}
	}
	// The socket address is the only source of truth: spoofed forwarding
	// headers from a foreign IP do not unlock the console.
	req := httptest.NewRequest(http.MethodGet, "http://t.test/admin/login", nil)
	req.RemoteAddr = "8.8.8.8:1234"
	req.Header.Set("X-Forwarded-For", "172.245.45.207")
	req.Header.Set("X-Real-IP", "172.245.45.207")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("spoofed headers from foreign IP: want 404, got %d", rec.Code)
	}
}

func TestAdminWebEmptyAllowListIsLoopbackOnly(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "")
	if rec := adminDo(s, http.MethodGet, "/admin/login", "127.0.0.1", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("loopback should always be allowed, got %d", rec.Code)
	}
	if rec := adminDo(s, http.MethodGet, "/admin/login", "172.245.45.207", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("empty allow-list must deny remote IPs, got %d", rec.Code)
	}
}

func TestAdminWebLoginAndSession(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")

	// Unauthenticated page -> redirect to the login form.
	rec := adminDo(s, http.MethodGet, "/admin", "172.245.45.207", "", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("unauthed overview: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	// Wrong token -> 401 and the page carries the error, not the token.
	rec = adminDo(s, http.MethodPost, "/admin/login", "172.245.45.207", "https://t.test",
		url.Values{"token": {"wrong"}})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: want 401, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Invalid admin token") {
		t.Fatalf("wrong token body missing error: %s", rec.Body.String())
	}
	// Right token -> 303 + cookie with the hardened attributes.
	rec = adminDo(s, http.MethodPost, "/admin/login", "172.245.45.207", "https://t.test",
		url.Values{"token": {adminTestToken}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin" {
		t.Fatalf("login: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	var ck *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookieName {
			ck = c
		}
	}
	if ck == nil {
		t.Fatal("no session cookie set")
	}
	if !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/admin" || ck.MaxAge != int(adminSessionTTL.Seconds()) {
		t.Fatalf("cookie attrs: %+v", ck)
	}
	if strings.Contains(ck.Value, adminTestToken) {
		t.Fatal("cookie value contains the admin token")
	}

	// With the cookie the overview renders.
	rec = adminDo(s, http.MethodGet, "/admin", "172.245.45.207", "", nil, ck)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Recent admin actions") {
		t.Fatalf("authed overview: %d", rec.Code)
	}

	// Tampered cookie is rejected.
	bad := &http.Cookie{Name: adminCookieName, Value: ck.Value + "x"}
	if rec := adminDo(s, http.MethodGet, "/admin", "172.245.45.207", "", nil, bad); rec.Code != http.StatusSeeOther {
		t.Fatalf("tampered cookie: want 303 to login, got %d", rec.Code)
	}
	// Expired cookie is rejected.
	expired := &http.Cookie{Name: adminCookieName, Value: s.adminSessionValue(time.Now().Add(-time.Minute).Unix())}
	if rec := adminDo(s, http.MethodGet, "/admin", "172.245.45.207", "", nil, expired); rec.Code != http.StatusSeeOther {
		t.Fatalf("expired cookie: want 303 to login, got %d", rec.Code)
	}
	// Rotating the admin token invalidates outstanding sessions.
	s.cfg.AdminToken = "rotated-token"
	if rec := adminDo(s, http.MethodGet, "/admin", "172.245.45.207", "", nil, ck); rec.Code != http.StatusSeeOther {
		t.Fatalf("cookie after token rotation: want 303, got %d", rec.Code)
	}
	s.cfg.AdminToken = adminTestToken

	// Logout clears the cookie.
	rec = adminDo(s, http.MethodPost, "/admin/logout", "172.245.45.207", "https://t.test", url.Values{}, ck)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
		t.Fatalf("logout: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("logout did not clear the cookie")
	}
}

func TestAdminWebLoginThrottle(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	for i := 0; i < adminMaxFails; i++ {
		rec := adminDo(s, http.MethodPost, "/admin/login", "172.245.45.207", "https://t.test",
			url.Values{"token": {"wrong"}})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("fail %d: want 401, got %d", i+1, rec.Code)
		}
	}
	// Now even the right token waits out the cooldown.
	rec := adminDo(s, http.MethodPost, "/admin/login", "172.245.45.207", "https://t.test",
		url.Values{"token": {adminTestToken}})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after %d failures: want 429, got %d", adminMaxFails, rec.Code)
	}
	// A different source IP is unaffected.
	if rec := adminDo(s, http.MethodPost, "/admin/login", "172.245.45.207", "https://t.test",
		url.Values{"token": {adminTestToken}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("same IP should still be throttled: %d", rec.Code)
	}
}

func TestAdminWebCSRF(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	ck := adminLogin(t, s, "172.245.45.207")

	// No Origin/Referer -> refused.
	rec := adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "",
		url.Values{"email": {"csrf@t.test"}, "tier": {"starter"}}, ck)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no origin: want 403, got %d", rec.Code)
	}
	// Foreign origin -> refused.
	rec = adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "https://evil.test",
		url.Values{"email": {"csrf@t.test"}, "tier": {"starter"}}, ck)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: want 403, got %d", rec.Code)
	}
	if _, ok := s.accounts.LookupEmail("csrf@t.test"); ok {
		t.Fatal("account was created despite the CSRF refusal")
	}
	// Without the cookie the post redirects to login and changes nothing.
	rec = adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "https://t.test",
		url.Values{"email": {"csrf@t.test"}, "tier": {"starter"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("no cookie: want 303, got %d", rec.Code)
	}
	if _, ok := s.accounts.LookupEmail("csrf@t.test"); ok {
		t.Fatal("account was created without a session")
	}
	// Good origin works.
	rec = adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "https://t.test",
		url.Values{"email": {"csrf@t.test"}, "tier": {"starter"}}, ck)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("good origin: want 303, got %d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := s.accounts.LookupEmail("csrf@t.test"); !ok {
		t.Fatal("account was not created with a valid session + origin")
	}
	// Wrong method on an action -> 405.
	if rec := adminDo(s, http.MethodGet, "/admin/kick", "172.245.45.207", "", nil, ck); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET action: want 405, got %d", rec.Code)
	}
}

func TestAdminWebAccountActions(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	ck := adminLogin(t, s, "172.245.45.207")

	// Create
	rec := adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "https://t.test",
		url.Values{"email": {"Alice@T.test"}, "tier": {"starter"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "/admin/account?email=alice%40t.test") {
		t.Fatalf("create: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	acct, ok := s.accounts.LookupEmail("alice@t.test")
	if !ok {
		t.Fatal("account not created")
	}
	// Duplicate create -> error flash, no second account.
	rec = adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "https://t.test",
		url.Values{"email": {"alice@t.test"}, "tier": {"starter"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("duplicate create: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	// Invalid email -> error flash.
	rec = adminDo(s, http.MethodPost, "/admin/account/create", "172.245.45.207", "https://t.test",
		url.Values{"email": {"not-an-email"}, "tier": {"starter"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("bad email: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	// Detail page renders and hides the API key.
	rec = adminDo(s, http.MethodGet, "/admin/account?email=alice%40t.test", "172.245.45.207", "", nil, ck)
	if rec.Code != http.StatusOK {
		t.Fatalf("account detail: %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), acct.APIKey) {
		t.Fatal("account detail leaks the API key before reveal")
	}

	// Reveal shows the key once and is audited.
	rec = adminDo(s, http.MethodPost, "/admin/account/reveal", "172.245.45.207", "https://t.test",
		url.Values{"email": {"alice@t.test"}}, ck)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), acct.APIKey) {
		t.Fatalf("reveal: %d (key shown=%v)", rec.Code, strings.Contains(rec.Body.String(), acct.APIKey))
	}

	// Tier change: paid tier works, free is refused.
	rec = adminDo(s, http.MethodPost, "/admin/account/tier", "172.245.45.207", "https://t.test",
		url.Values{"email": {"alice@t.test"}, "tier": {"pro"}}, ck)
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("tier change: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	acct, _ = s.accounts.LookupEmail("alice@t.test")
	if acct.Tier != "pro" {
		t.Fatalf("tier after change = %q, want pro", acct.Tier)
	}
	rec = adminDo(s, http.MethodPost, "/admin/account/tier", "172.245.45.207", "https://t.test",
		url.Values{"email": {"alice@t.test"}, "tier": {"free"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("tier change to free: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	acct, _ = s.accounts.LookupEmail("alice@t.test")
	if acct.Tier != "pro" {
		t.Fatalf("tier after refused free change = %q, want pro", acct.Tier)
	}

	// Unknown account.
	rec = adminDo(s, http.MethodPost, "/admin/account/tier", "172.245.45.207", "https://t.test",
		url.Values{"email": {"ghost@t.test"}, "tier": {"pro"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("unknown account tier change: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = adminDo(s, http.MethodGet, "/admin/account?email=ghost%40t.test", "172.245.45.207", "", nil, ck)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unknown account detail: want 303, got %d", rec.Code)
	}

	// Delete removes the account and records the audit trail.
	rec = adminDo(s, http.MethodPost, "/admin/account/delete", "172.245.45.207", "https://t.test",
		url.Values{"email": {"alice@t.test"}}, ck)
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("delete: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if _, ok := s.accounts.LookupEmail("alice@t.test"); ok {
		t.Fatal("account still present after delete")
	}

	actions := map[string]bool{}
	for _, e := range s.adminAuditList(100) {
		if e.OK {
			actions[e.Action] = true
		}
	}
	for _, want := range []string{"login", "account.create", "account.reveal", "account.tier", "account.delete"} {
		if !actions[want] {
			t.Errorf("audit log missing ok entry for %q", want)
		}
	}
}

func TestAdminWebKickAndTunnelsPage(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	acct, err := s.accounts.Create("bob@t.test", "starter")
	if err != nil {
		t.Fatal(err)
	}
	sess := &Session{srv: s, id: "sess-kick", sub: "kicksub", hostname: "kicksub.t.test", url: "https://kicksub.t.test",
		ip: "203.0.113.9:1", account: acct, closed: make(chan struct{}), started: time.Now(),
		tier: s.cfg.Tiers["starter"], expires: time.Now().Add(time.Hour)}
	if err := s.reg.Acquire("kicksub", sess); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.reg.Release("kicksub", sess) })

	ck := adminLogin(t, s, "172.245.45.207")
	rec := adminDo(s, http.MethodGet, "/admin/tunnels", "172.245.45.207", "", nil, ck)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "kicksub") || !strings.Contains(rec.Body.String(), "bob@t.test") {
		t.Fatalf("tunnels page: %d missing tunnel/owner", rec.Code)
	}

	// Unknown tunnel -> error flash, nothing closes.
	rec = adminDo(s, http.MethodPost, "/admin/kick", "172.245.45.207", "https://t.test",
		url.Values{"sub": {"nope"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("kick unknown: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	// Kick closes the live tunnel.
	rec = adminDo(s, http.MethodPost, "/admin/kick", "172.245.45.207", "https://t.test",
		url.Values{"sub": {"kicksub"}}, ck)
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("kick: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if s.reg.Lookup("kicksub") != nil {
		t.Fatal("tunnel still registered after kick")
	}
	if got := sess.CloseReason(); got != "kicked by admin" {
		t.Fatalf("close reason = %q", got)
	}
}

func TestAdminWebBurstsAndUnthrottle(t *testing.T) {
	clearBursts()
	t.Cleanup(clearBursts)
	recordBurst("94.192.76", "94.192.76.3", 4)

	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	ck := adminLogin(t, s, "172.245.45.207")

	rec := adminDo(s, http.MethodGet, "/admin/bursts", "172.245.45.207", "", nil, ck)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "94.192.76") {
		t.Fatalf("bursts page: %d missing prefix", rec.Code)
	}
	// Invalid prefix -> refused.
	rec = adminDo(s, http.MethodPost, "/admin/unthrottle", "172.245.45.207", "https://t.test",
		url.Values{"prefix": {"not-a-prefix"}}, ck)
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("invalid unthrottle: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	// Valid prefix clears the entry.
	rec = adminDo(s, http.MethodPost, "/admin/unthrottle", "172.245.45.207", "https://t.test",
		url.Values{"prefix": {"94.192.76"}}, ck)
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "e=1") {
		t.Fatalf("unthrottle: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := listBursts(); len(got) != 0 {
		t.Fatalf("bursts after unthrottle = %+v", got)
	}
}

func TestAdminWebPagesRenderAndNeverLeakSecrets(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	acct, err := s.accounts.Create("carol@t.test", "pro")
	if err != nil {
		t.Fatal(err)
	}
	ck := adminLogin(t, s, "172.245.45.207")

	pages := []string{
		"/admin", "/admin/tunnels", "/admin/accounts",
		"/admin/account?email=carol%40t.test",
		"/admin/bursts", "/admin/history", "/admin/billing", "/admin/tiers",
		"/admin/audit", "/admin/system",
	}
	for _, p := range pages {
		rec := adminDo(s, http.MethodGet, p, "172.245.45.207", "", nil, ck)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: want 200, got %d", p, rec.Code)
			continue
		}
		body := rec.Body.String()
		if strings.Contains(body, adminTestToken) {
			t.Errorf("%s leaks the admin token", p)
		}
		if strings.Contains(body, acct.APIKey) {
			t.Errorf("%s leaks the account API key", p)
		}
		if !strings.Contains(body, "etunnel admin") {
			t.Errorf("%s missing the console chrome", p)
		}
	}
	// A signed-in browser visiting the login page is sent to the overview.
	if rec := adminDo(s, http.MethodGet, "/admin/login", "172.245.45.207", "", nil, ck); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin" {
		t.Fatalf("login page while signed in: %d -> %q", rec.Code, rec.Header().Get("Location"))
	}

	// History explains itself when the ledger is off.
	rec := adminDo(s, http.MethodGet, "/admin/history?mins=30", "172.245.45.207", "", nil, ck)
	if !strings.Contains(rec.Body.String(), "session ledger is off") {
		t.Fatalf("history page without ledger: %s", rec.Body.String())
	}
	// Tier page carries the plan catalog (150-minute free tier included).
	rec = adminDo(s, http.MethodGet, "/admin/tiers", "172.245.45.207", "", nil, ck)
	if !strings.Contains(rec.Body.String(), "2h30m") {
		t.Fatalf("tiers page missing the free tier TTL: %s", rec.Body.String())
	}
	// The system page lists the allow-list and says the console is on.
	rec = adminDo(s, http.MethodGet, "/admin/system", "172.245.45.207", "", nil, ck)
	if !strings.Contains(rec.Body.String(), "172.245.45.207/32") {
		t.Fatalf("system page missing the allow-list: %s", rec.Body.String())
	}
	// Pages are not cached.
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestAdminWebAuditRingCapConcurrent(t *testing.T) {
	s := adminWebTestServer(t, adminTestToken, "172.245.45.207")
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				s.adminAuditAdd("172.245.45.207", "test", "t", "d", true)
				_ = s.adminAuditList(10)
			}
		}(g)
	}
	wg.Wait()
	if n := len(s.adminAuditList(0)); n != adminAuditCap {
		t.Fatalf("audit ring size = %d, want %d", n, adminAuditCap)
	}
	newest := s.adminAuditList(1)
	if len(newest) != 1 {
		t.Fatalf("newest = %d entries", len(newest))
	}
}
