package server

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func apiMeReq(t *testing.T, s *Server, key, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	s.handleAPIMe(w, r)
	return w
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad JSON %q: %v", w.Body.String(), err)
	}
	return out
}

func newAPITestAccount(t *testing.T, s *Server, email, tier string) Account {
	t.Helper()
	acct, err := s.accounts.Create(email, tier)
	if err != nil {
		t.Fatal(err)
	}
	cp, _ := s.accounts.Snapshot(acct.APIKey)
	return cp
}

func TestAPIMeRequiresAPIKey(t *testing.T) {
	s := obsTestServer(t, nil)
	if w := apiMeReq(t, s, "", http.MethodGet, "/api/me", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("missing key: %d", w.Code)
	}
	if w := apiMeReq(t, s, "not-a-key", http.MethodGet, "/api/me", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad key: %d", w.Code)
	}
	cp := newAPITestAccount(t, s, "me@t.test", "pro")
	w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me", "")
	if w.Code != http.StatusOK {
		t.Fatalf("me: %d %s", w.Code, w.Body.String())
	}
	got := decodeJSON(t, w)
	if got["email"] != "me@t.test" || got["tier"] != "pro" || got["tierName"] != "Pro" || got["serverVersion"] != Version {
		t.Fatalf("me payload wrong: %v", got)
	}
	limits := got["limits"].(map[string]any)
	if limits["bandwidthMbps"] != float64(10) || limits["customDomains"] != float64(5) || limits["maxTunnels"] != float64(20) || limits["paid"] != true {
		t.Fatalf("limits wrong: %v", limits)
	}
	if got["subscription"].(map[string]any)["source"] != "none" {
		t.Fatalf("a lapsed pro account has no live subscription: %v", got["subscription"])
	}
	if got["domains"].([]any) == nil || len(got["domains"].([]any)) != 0 {
		t.Fatalf("domains must be an empty list, not null: %v", got["domains"])
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/nothing", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown resource: %d", w.Code)
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/me: %d", w.Code)
	}
	// A live web period is reported as such.
	s.accounts.Mutate("me@t.test", func(a *Account) { a.ExpiresAt = time.Now().Add(48 * time.Hour) })
	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me", "")
	if sub := decodeJSON(t, w)["subscription"].(map[string]any); sub["source"] != "web" {
		t.Fatalf("web subscription not reported: %v", sub)
	}
}

func TestAPIDevicesNotificationsAndKeyReset(t *testing.T) {
	s := obsTestServer(t, nil)
	cp := newAPITestAccount(t, s, "dev@t.test", "free")
	w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/notifications", "")
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("empty notifications: %d %s", w.Code, w.Body.String())
	}
	// Without devices nothing is written (web-only accounts carry no history).
	s.notifyUser("dev@t.test", "billing", "title", "body", nil)
	if got := accountOf(t, s, "dev@t.test"); got.Notifications != nil {
		t.Fatal("notification recorded for an account without devices")
	}
	token := strings.Repeat("ab", 32)
	w = apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/devices", fmt.Sprintf(`{"token":%q,"environment":"Sandbox","name":"iPhone"}`, strings.ToUpper(token)))
	if w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, "dev@t.test")
	if len(got.Devices) != 1 || got.Devices[0].Token != token || got.Devices[0].Environment != "sandbox" || got.Devices[0].Name != "iPhone" {
		t.Fatalf("device not normalized/stored: %+v", got.Devices)
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/devices", `{"token":"zz"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad token accepted: %d", w.Code)
	}
	// Re-registering the same token updates in place instead of duplicating.
	w = apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/devices", fmt.Sprintf(`{"token":%q,"environment":"production"}`, token))
	if got = accountOf(t, s, "dev@t.test"); len(got.Devices) != 1 || got.Devices[0].Environment != "production" {
		t.Fatalf("re-register duplicated or did not update: %+v", got.Devices)
	}
	for i := 0; i < 12; i++ {
		if w := apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/devices", fmt.Sprintf(`{"token":"%064x"}`, i+100)); w.Code != http.StatusOK {
			t.Fatalf("bulk register %d: %d", i, w.Code)
		}
	}
	if got = accountOf(t, s, "dev@t.test"); len(got.Devices) != maxAccountDevices {
		t.Fatalf("device cap not enforced: %d", len(got.Devices))
	}
	w = apiMeReq(t, s, cp.APIKey, http.MethodDelete, "/api/me/devices/"+token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("remove: %d", w.Code)
	}
	for _, d := range accountOf(t, s, "dev@t.test").Devices {
		if d.Token == token {
			t.Fatal("device not removed")
		}
	}
	s.notifyUser("dev@t.test", "billing", "Payment issue", "Apple could not renew", map[string]string{"tier": "pro"})
	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/notifications", "")
	var list []UserNotification
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].Kind != "billing" || list[0].Data["tier"] != "pro" || list[0].ID == "" {
		t.Fatalf("notifications wrong: %s (%v)", w.Body.String(), err)
	}
	// Key reset: new key works, old key is rejected.
	w = apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/key/reset", "")
	var out struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.APIKey == "" || out.APIKey == cp.APIKey {
		t.Fatalf("reset: %d %s", w.Code, w.Body.String())
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me", ""); w.Code != http.StatusUnauthorized {
		t.Fatal("old key still accepted after reset")
	}
	if w := apiMeReq(t, s, out.APIKey, http.MethodGet, "/api/me", ""); w.Code != http.StatusOK {
		t.Fatalf("new key rejected: %d", w.Code)
	}
}

func TestAPITunnelsAndStats(t *testing.T) {
	s := obsTestServer(t, nil)
	cp := newAPITestAccount(t, s, "stats@t.test", "free")
	sess := &Session{srv: s, id: "sess-stats", sub: "livesub", url: "https://livesub.t.test", ip: "203.0.113.9:1",
		account: &cp, closed: make(chan struct{}), started: time.Now().Add(-time.Minute)}
	if err := s.reg.Acquire("livesub", sess); err != nil {
		t.Fatal(err)
	}
	sess.noteVisitor("203.0.113.5")
	sess.noteVisitor("203.0.113.6")
	sess.noteVisitor("203.0.113.5") // same visitor counted once
	sess.addBytes(300, 700)
	s.usage.record("stats@t.test", tunnelRecord{Subdomain: "oldsub", URL: "https://oldsub.t.test",
		Started: time.Now().Add(-2 * time.Hour), Ended: time.Now().Add(-time.Hour), Requests: 5, BytesIn: 1000, BytesOut: 2000, Visitors: 2})
	s.usage.record("other@t.test", tunnelRecord{Subdomain: "foreign", Requests: 999})

	w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/tunnels", "")
	var live []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &live); err != nil || len(live) != 1 {
		t.Fatalf("live tunnels: %s (%v)", w.Body.String(), err)
	}
	if live[0]["subdomain"] != "livesub" || live[0]["live"] != true || live[0]["url"] != "https://livesub.t.test" ||
		live[0]["requests"] != float64(3) || live[0]["bytesIn"] != float64(300) || live[0]["bytesOut"] != float64(700) || live[0]["visitors"] != float64(2) {
		t.Fatalf("live view wrong: %v", live[0])
	}

	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/tunnels/livesub/stats", "")
	got := decodeJSON(t, w)
	if got["live"] == nil || got["totals"].(map[string]any)["requests"] != float64(3) {
		t.Fatalf("live stats wrong: %v", got)
	}
	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/tunnels/oldsub/stats", "")
	got = decodeJSON(t, w)
	if got["live"] != nil || len(got["history"].([]any)) != 1 || got["totals"].(map[string]any)["bytesOut"] != float64(2000) {
		t.Fatalf("history stats wrong: %v", got)
	}
	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/stats?days=30", "")
	got = decodeJSON(t, w)
	totals := got["totals"].(map[string]any)
	if totals["requests"] != float64(8) || totals["sessions"] != float64(2) || totals["bytesIn"] != float64(1300) {
		t.Fatalf("window totals wrong (other accounts must not leak): %v", totals)
	}
	if subs := got["tunnels"].([]any); len(subs) != 2 {
		t.Fatalf("per-tunnel summary wrong: %v", subs)
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/stats?days=500", ""); decodeJSON(t, w)["days"] != float64(30) {
		t.Fatal("out-of-range window must fall back to 30 days")
	}

	sess.Close("test done")
	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/tunnels", "")
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("closed tunnel still listed: %s", w.Body.String())
	}
	w = apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/tunnels/livesub/stats", "")
	got = decodeJSON(t, w)
	if got["live"] != nil || len(got["history"].([]any)) != 1 {
		t.Fatalf("closed tunnel not in history: %v", got)
	}
}

func TestAPICloseTunnels(t *testing.T) {
	s := obsTestServer(t, nil)
	cp := newAPITestAccount(t, s, "close@t.test", "free")
	sess := &Session{srv: s, id: "sess-close", sub: "closesub", url: "https://closesub.t.test", ip: "203.0.113.9:1",
		account: &cp, closed: make(chan struct{})}
	if err := s.reg.Acquire("closesub", sess); err != nil {
		t.Fatal(err)
	}
	w := apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/close", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"closed":1`) {
		t.Fatalf("close: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-sess.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("tunnel not closed")
	}
}

func TestAPIAppStoreTokenIsStableUUID(t *testing.T) {
	s := obsTestServer(t, nil)
	cp := newAPITestAccount(t, s, "token@t.test", "free")
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	first := ""
	for i := 0; i < 2; i++ {
		w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/appstore-token", "")
		tok := decodeJSON(t, w)["token"].(string)
		if !uuid.MatchString(tok) {
			t.Fatalf("not a v4 UUID: %q", tok)
		}
		if first == "" {
			first = tok
		} else if tok != first {
			t.Fatal("appAccountToken must be stable across calls")
		}
	}
	if email, ok := s.appleAccts.lookup(first, ""); !ok || email != "token@t.test" {
		t.Fatal("issued token not indexed")
	}
}

func TestAPIDomainClaimAndRelease(t *testing.T) {
	s := obsTestServer(t, nil)
	cp := newAPITestAccount(t, s, "dom@t.test", "free")
	w := apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/domain", `{"domain":"myapp"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("claim: %d %s", w.Code, w.Body.String())
	}
	if got := accountOf(t, s, "dom@t.test"); len(got.Domains) != 1 || got.Domains[0] != "myapp" {
		t.Fatalf("domain not claimed: %v", got.Domains)
	}
	// The free tier holds one custom name: a second claim is refused.
	if w := apiMeReq(t, s, cp.APIKey, http.MethodPost, "/api/me/domain", `{"domain":"another"}`); w.Code != http.StatusForbidden {
		t.Fatalf("second claim on free tier: %d %s", w.Code, w.Body.String())
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodDelete, "/api/me/domain/myapp", ""); w.Code != http.StatusOK {
		t.Fatalf("release: %d", w.Code)
	}
	if got := accountOf(t, s, "dom@t.test"); len(got.Domains) != 0 {
		t.Fatalf("domain not released: %v", got.Domains)
	}
	if w := apiMeReq(t, s, cp.APIKey, http.MethodGet, "/api/me/domain/myapp", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET domain: %d", w.Code)
	}
}

// --- APNs relay -------------------------------------------------------------

func apnsTestKeyPEM(t *testing.T) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(newP256(t))
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestAPNSPushDeliversAndCachesToken(t *testing.T) {
	type seen struct {
		path, auth, topic string
		body              []byte
	}
	var got []seen
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("apns-topic"), b})
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	a, err := newAPNS(apnsConfig{TeamID: "TEAM", KeyID: "KEY1", Topic: "dev.ggcode.etunnel", PrivateKey: apnsTestKeyPEM(t)})
	if err != nil {
		t.Fatal(err)
	}
	a.endpoint, a.client = srv.URL, srv.Client()
	for i := 0; i < 2; i++ {
		if err := a.push(context.Background(), "a1b2", "production", "Hello", "Body", map[string]string{"subdomain": "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[0].path != "/3/device/a1b2" || got[0].topic != "dev.ggcode.etunnel" {
		t.Fatalf("request wrong: %+v", got)
	}
	if !strings.HasPrefix(got[0].auth, "bearer ") || strings.Count(got[0].auth, ".") != 2 {
		t.Fatalf("not a bearer JWT: %q", got[0].auth)
	}
	if got[0].auth != got[1].auth {
		t.Fatal("provider token must be reused within its lifetime")
	}
	var payload struct {
		Aps struct {
			Alert struct{ Title, Body string }
		} `json:"aps"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(got[0].body, &payload); err != nil || payload.Aps.Alert.Title != "Hello" || payload.Data["subdomain"] != "x" {
		t.Fatalf("payload wrong: %s (%v)", got[0].body, err)
	}
}

func TestNotifyUserDropsUnregisteredDevice(t *testing.T) {
	s := obsTestServer(t, nil)
	cp := newAPITestAccount(t, s, "push@t.test", "free")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"reason":"Unregistered"}`))
	}))
	defer srv.Close()
	a, err := newAPNS(apnsConfig{TeamID: "TEAM", KeyID: "KEY1", Topic: "dev.ggcode.etunnel", PrivateKey: apnsTestKeyPEM(t)})
	if err != nil {
		t.Fatal(err)
	}
	a.endpoint, a.client = srv.URL, srv.Client()
	s.apns = a
	s.accounts.Mutate(cp.Email, func(a *Account) {
		a.Devices = []Device{{Token: strings.Repeat("cd", 32), Environment: "production"}}
	})
	s.notifyUser(cp.Email, "billing", "Refunded", "Your purchase was refunded.", nil)
	got := accountOf(t, s, cp.Email)
	if len(got.Devices) != 0 {
		t.Fatalf("unregistered token not dropped: %+v", got.Devices)
	}
	if len(got.Notifications) != 1 || got.Notifications[0].Kind != "billing" {
		t.Fatalf("in-app history not written: %+v", got.Notifications)
	}
}

func TestNewAPNSConfigurationGates(t *testing.T) {
	if a, err := newAPNS(apnsConfig{}); a != nil || err != nil {
		t.Fatal("unconfigured APNs must be off, not an error")
	}
	if _, err := newAPNS(apnsConfig{TeamID: "T", KeyID: "K", PrivateKey: []byte("not a pem")}); err == nil {
		t.Fatal("a broken APNs key must fail startup")
	}
}
