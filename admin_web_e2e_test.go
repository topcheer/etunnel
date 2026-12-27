package etunnel_test

// End-to-end: the web admin console over a real listener. It drives the
// login form, reads a real SDK tunnel on /admin/tunnels, refuses a
// cross-origin post, kicks the tunnel through the console and creates an
// account - all through the same HTTP stack production serves.

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/topcheer/etunnel/server"
)

func adminE2ERequest(t *testing.T, method, target, origin string, form url.Values, cookie *http.Cookie) *http.Response {
	t.Helper()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func adminE2EBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAdminWebConsoleEndToEnd(t *testing.T) {
	const token = "e2e-admin-token"
	_, srvURL := startTestServer(t, func(c *server.Config) {
		c.AdminToken = token
		c.AdminWeb = true
		allow, err := server.ParseAdminAllowIPs("203.0.113.9") // loopback (the test client) is always allowed
		if err != nil {
			t.Fatal(err)
		}
		c.AdminAllowIPs = allow
	})
	local := localMux(t)
	tun := connectTunnel(t, srvURL, local, nil)
	origin := "https://" + testDomain

	// Unauthenticated overview redirects to the login form.
	resp := adminE2ERequest(t, http.MethodGet, srvURL+"/admin", "", nil, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("unauthed /admin: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Login page renders.
	resp = adminE2ERequest(t, http.MethodGet, srvURL+"/admin/login", "", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(adminE2EBody(t, resp), "Sign in") {
		t.Fatalf("login page: %d", resp.StatusCode)
	}
	// Wrong token is refused.
	resp = adminE2ERequest(t, http.MethodPost, srvURL+"/admin/login", origin, url.Values{"token": {"nope"}}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: want 401, got %d", resp.StatusCode)
	}
	// Right token sets the session cookie.
	resp = adminE2ERequest(t, http.MethodPost, srvURL+"/admin/login", origin, url.Values{"token": {token}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("login: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "et_admin" {
			ck = c
		}
	}
	if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie: %+v", ck)
	}

	// Overview carries the live tunnel count (one SDK tunnel is connected).
	resp = adminE2ERequest(t, http.MethodGet, srvURL+"/admin", "", nil, ck)
	body := adminE2EBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Recent admin actions") || strings.Contains(body, token) {
		t.Fatalf("overview: %d (token leaked=%v)", resp.StatusCode, strings.Contains(body, token))
	}
	// Tunnels page lists the real SDK tunnel by hostname and subdomain.
	resp = adminE2ERequest(t, http.MethodGet, srvURL+"/admin/tunnels", "", nil, ck)
	body = adminE2EBody(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, tun.Hostname()) {
		t.Fatalf("tunnels page: %d missing %s", resp.StatusCode, tun.Hostname())
	}

	// Cross-origin kick is refused and the tunnel keeps serving.
	resp = adminE2ERequest(t, http.MethodPost, srvURL+"/admin/kick", "https://evil.test", url.Values{"sub": {tun.Subdomain()}}, ck)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin kick: want 403, got %d", resp.StatusCode)
	}
	cli := clientThroughServer(t, srvURL)
	if r, err := cli.Get(tun.URL() + "/hello"); err != nil || r.StatusCode != 200 {
		t.Fatalf("tunnel should still serve after refused kick: %v %v", r, err)
	} else {
		r.Body.Close()
	}

	// Same-origin kick closes it and the tunnels page no longer lists it.
	resp = adminE2ERequest(t, http.MethodPost, srvURL+"/admin/kick", origin, url.Values{"sub": {tun.Subdomain()}}, ck)
	if resp.StatusCode != http.StatusSeeOther || strings.Contains(resp.Header.Get("Location"), "e=1") {
		t.Fatalf("kick: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp = adminE2ERequest(t, http.MethodGet, srvURL+"/admin/tunnels", "", nil, ck)
		if !strings.Contains(adminE2EBody(t, resp), tun.Hostname()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("kicked tunnel still listed on /admin/tunnels")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Create an account through the console form and see it listed.
	resp = adminE2ERequest(t, http.MethodPost, srvURL+"/admin/account/create", origin,
		url.Values{"email": {"e2e-admin@t.test"}, "tier": {"starter"}}, ck)
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "/admin/account?email=") {
		t.Fatalf("account create: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp = adminE2ERequest(t, http.MethodGet, srvURL+"/admin/accounts", "", nil, ck)
	if body := adminE2EBody(t, resp); !strings.Contains(body, "e2e-admin@t.test") {
		t.Fatalf("accounts page missing the created account")
	}
	// The audit page records the kick and the create.
	resp = adminE2ERequest(t, http.MethodGet, srvURL+"/admin/audit", "", nil, ck)
	body = adminE2EBody(t, resp)
	if !strings.Contains(body, "account.create") || !strings.Contains(body, "kick") {
		t.Fatalf("audit page missing recorded actions")
	}
	// Logout clears the session: the overview redirects to login again.
	resp = adminE2ERequest(t, http.MethodPost, srvURL+"/admin/logout", origin, nil, ck)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin/login" {
		t.Fatalf("logout: %d -> %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}
