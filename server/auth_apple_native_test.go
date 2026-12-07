package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// siwaFixture serves a JWKS shaped like Apple's real one (RSA / RS256 keys)
// plus an EC entry, and mints identity tokens signed with either, so the
// native Sign in with Apple endpoint runs with real signature verification
// and no network access.
type siwaFixture struct {
	rsa           *rsa.PrivateKey
	ecKey         *ecdsa.PrivateKey
	rsaKid, ecKid string
	srv           *httptest.Server
}

func newSiwaFixture(t *testing.T) *siwaFixture {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &siwaFixture{rsa: rsaKey, ecKey: ecKey, rsaKid: "siwa-test-rsa", ecKid: "siwa-test-ec"}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		coord := func(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.FillBytes(make([]byte, 32))) }
		pub := &rsaKey.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
			{"kty": "RSA", "kid": f.rsaKid, "use": "sig", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())},
			{"kty": "EC", "crv": "P-256", "kid": f.ecKid, "use": "sig", "alg": "ES256",
				"x": coord(ecKey.X), "y": coord(ecKey.Y)},
		}})
	}))
	oldURL, oldClient := appleKeys.url, oauthHTTP
	oauthHTTP = &http.Client{}
	t.Cleanup(func() {
		appleKeys.url, oauthHTTP = oldURL, oldClient
		appleKeys.reset()
		f.srv.Close()
	})
	appleKeys.url = f.srv.URL + "/auth/keys"
	appleKeys.reset()
	return f
}

func (j *appleJWKS) reset() {
	j.mu.Lock()
	j.keys, j.fetched = nil, time.Time{}
	j.mu.Unlock()
}

func b64url(v any) string {
	raw, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// sign builds a compact JWT signed to match the header's alg (RS256 or ES256).
func (f *siwaFixture) sign(t *testing.T, hdr, claims map[string]any) string {
	t.Helper()
	signing := b64url(hdr) + "." + b64url(claims)
	sum := sha256.Sum256([]byte(signing))
	var sig []byte
	if hdr["alg"] == "ES256" {
		r, s, err := ecdsa.Sign(rand.Reader, f.ecKey, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		sig = make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
	} else {
		var err error
		if sig, err = rsa.SignPKCS1v15(rand.Reader, f.rsa, crypto.SHA256, sum[:]); err != nil {
			t.Fatal(err)
		}
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// token is what Apple hands the app: RS256, keyed by rsaKid.
func (f *siwaFixture) token(t *testing.T, claims map[string]any) string {
	return f.sign(t, map[string]any{"alg": "RS256", "kid": f.rsaKid, "typ": "JWT"}, claims)
}

const (
	siwaBundleID = "dev.ggcode.etunnel"
	siwaWebID    = "dev.ggcode.etunnel.web"
)

func newSiwaTestServer(t *testing.T) *Server {
	t.Helper()
	s := newOauthTestServer(t, "")
	s.auth.appleID = siwaWebID
	s.appleIAP.BundleID = siwaBundleID
	s.appleAuthLimiter = &registerLimiter{seen: make(map[string]time.Time)}
	return s
}

// goodClaims is what the iOS app's token looks like for the given nonce.
func goodClaims(nonce, sub string) map[string]any {
	return map[string]any{
		"iss": "https://appleid.apple.com", "aud": siwaBundleID,
		"sub": sub, "email": "User@Privaterelay.appleid.com", "email_verified": "true",
		"nonce": sha256Hex(nonce), "iat": time.Now().Unix(), "exp": time.Now().Add(10 * time.Minute).Unix(),
	}
}

// amended returns a copy of claims with some keys replaced and some removed.
func amended(claims map[string]any, replace map[string]any, drop ...string) map[string]any {
	out := make(map[string]any, len(claims))
	for k, v := range claims {
		out[k] = v
	}
	for k, v := range replace {
		out[k] = v
	}
	for _, k := range drop {
		delete(out, k)
	}
	return out
}

func siwaPost(s *Server, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/apple", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.handleAppleNativeSignIn(w, r)
	return w
}

func siwaBody(token, nonce, name string) string {
	raw, _ := json.Marshal(map[string]string{"identityToken": token, "nonce": nonce, "name": name})
	return string(raw)
}

func TestAppleNativeSignInHappyPath(t *testing.T) {
	f := newSiwaFixture(t)
	s := newSiwaTestServer(t)

	w := siwaPost(s, siwaBody(f.token(t, goodClaims("raw-nonce-1", "apple-user-1")), "raw-nonce-1", "Ada Lovelace"))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var res struct{ APIKey, Email, Tier string }
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.APIKey == "" {
		t.Fatalf("response: %s", w.Body.String())
	}
	if res.Email != "user@privaterelay.appleid.com" || res.Tier != "free" {
		t.Fatalf("email %q tier %q", res.Email, res.Tier)
	}
	a, ok := s.accounts.LookupEmail(res.Email)
	if !ok {
		t.Fatal("account missing")
	}
	if a.Provider != "apple" || a.Subject != "apple-user-1" || a.APIKey != res.APIKey || a.Name != "Ada Lovelace" {
		t.Fatalf("account: provider %q subject %q key match %v name %q", a.Provider, a.Subject, a.APIKey == res.APIKey, a.Name)
	}

	// Returning user: Apple omits the email after the first authorization and
	// the full name never arrives twice - same account, same key, name kept.
	returning := amended(goodClaims("raw-nonce-2", "apple-user-1"), nil, "email", "email_verified")
	w = siwaPost(s, siwaBody(f.token(t, returning), "raw-nonce-2", "Someone Else"))
	if w.Code != http.StatusOK {
		t.Fatalf("returning status %d: %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.APIKey != a.APIKey || res.Email != a.Email {
		t.Fatalf("returning user got %q, want the original account/key", res.Email)
	}
	if again, _ := s.accounts.LookupEmail(a.Email); again.Name != "Ada Lovelace" {
		t.Fatalf("name overwritten: %q", again.Name)
	}
	if n := len(s.accounts.List()); n != 1 {
		t.Fatalf("accounts: %d, want 1", n)
	}

	// The web Services ID is the other accepted audience.
	web := amended(goodClaims("raw-nonce-3", "apple-web-user"), map[string]any{"aud": siwaWebID})
	w = siwaPost(s, siwaBody(f.token(t, web), "raw-nonce-3", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("web audience: %d %s", w.Code, w.Body.String())
	}

	// A P-256 key from the JWKS verifies the same way (accepted alternative).
	ec := f.sign(t, map[string]any{"alg": "ES256", "kid": f.ecKid, "typ": "JWT"}, goodClaims("raw-nonce-4", "apple-ec-user"))
	w = siwaPost(s, siwaBody(ec, "raw-nonce-4", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("ec key: %d %s", w.Code, w.Body.String())
	}
}

func TestAppleNativeSignInRejections(t *testing.T) {
	f := newSiwaFixture(t)
	otherRSA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signedByOther := &siwaFixture{rsa: otherRSA, ecKey: f.ecKey, rsaKid: f.rsaKid, ecKid: f.ecKid}
	retired := map[string]any{"alg": "RS256", "kid": "retired-key", "typ": "JWT"}

	// Every case is checked twice: at the verifier (the exact reason, so a
	// broken signature path can never pass as "rejected for another cause")
	// and through the handler (the status the app sees).
	auds := map[string]bool{siwaBundleID: true, siwaWebID: true}
	cases := []struct {
		name, token, nonce, reason string
		status                     int
	}{
		{"nonce mismatch", f.token(t, goodClaims("other-nonce", "u1")), "raw-nonce", "", http.StatusUnauthorized},
		{"nonce absent from token", f.token(t, amended(goodClaims("n", "u1"), nil, "nonce")), "n", "", http.StatusUnauthorized},
		{"wrong audience", f.token(t, amended(goodClaims("n", "u1"), map[string]any{"aud": "com.other.app"})), "n", "audience", http.StatusUnauthorized},
		{"expired", f.token(t, amended(goodClaims("n", "u1"), map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})), "n", "expired", http.StatusUnauthorized},
		{"wrong issuer", f.token(t, amended(goodClaims("n", "u1"), map[string]any{"iss": "https://evil.example"})), "n", "issuer", http.StatusUnauthorized},
		{"bad signature", signedByOther.token(t, goodClaims("n", "u1")), "n", "bad signature", http.StatusUnauthorized},
		{"unknown kid", f.sign(t, retired, goodClaims("n", "u1")), "n", "no RS256 key", http.StatusUnauthorized},
		{"alg none", testJWT(t, goodClaims("n", "u1")), "n", `alg "none"`, http.StatusUnauthorized},
		// The header's alg must match the kid's key type: an RSA kid can never
		// be talked into verifying an EC signature.
		{"ec signature under an rsa kid", f.sign(t, map[string]any{"alg": "ES256", "kid": f.rsaKid, "typ": "JWT"}, goodClaims("n", "u1")), "n", "no ES256 key", http.StatusUnauthorized},
		{"garbage token", "not.a.jwt", "n", "header", http.StatusUnauthorized},
		{"truncated token", "a.b", "n", "malformed", http.StatusUnauthorized},
		{"unverified email", f.token(t, amended(goodClaims("n", "u1"), map[string]any{"email_verified": false})), "n", "", http.StatusForbidden},
	}
	for _, tc := range cases {
		id, err := verifyAppleIdentityToken(tc.token, time.Now(), auds)
		if tc.reason != "" {
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("%s: verify error %v, want it to contain %q", tc.name, err, tc.reason)
			}
		} else if err != nil {
			t.Errorf("%s: token should verify: %v", tc.name, err)
		} else if tc.name == "unverified email" && id.emailVerified {
			t.Error("unverified email parsed as verified")
		}
		// Rejections are throttled per IP; give every case a fresh bucket.
		s := newSiwaTestServer(t)
		w := siwaPost(s, siwaBody(tc.token, tc.nonce, ""))
		if w.Code != tc.status {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, w.Code, tc.status, w.Body.String())
		}
		if len(s.accounts.List()) != 0 {
			t.Errorf("%s: rejected sign-in created an account", tc.name)
		}
	}

	// Request-level problems never reach the verifier.
	for name, body := range map[string]string{
		"missing nonce in request": siwaBody(f.token(t, goodClaims("n", "u1")), "", ""),
		"missing token":            `{"nonce":"n"}`,
		"bad json":                 `{`,
	} {
		if w := siwaPost(newSiwaTestServer(t), body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}

	s := newSiwaTestServer(t)
	r := httptest.NewRequest(http.MethodGet, "/api/auth/apple", nil)
	gw := httptest.NewRecorder()
	s.handleAppleNativeSignIn(gw, r)
	if gw.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", gw.Code)
	}
	s.auth.appleID = ""
	if w := siwaPost(s, "{}"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured: %d", w.Code)
	}
}

func TestAppleNativeSignInThrottlesRejections(t *testing.T) {
	f := newSiwaFixture(t)
	s := newSiwaTestServer(t)
	bad := siwaBody(f.token(t, goodClaims("other", "u1")), "raw-nonce", "")
	if w := siwaPost(s, bad); w.Code != http.StatusUnauthorized {
		t.Fatalf("first rejection: %d", w.Code)
	}
	if w := siwaPost(s, bad); w.Code != http.StatusTooManyRequests {
		t.Fatalf("second rejection within the window: %d, want 429", w.Code)
	}
	// A valid sign-in is never throttled, even right after a rejection.
	for _, sub := range []string{"u1", "u2"} {
		w := siwaPost(s, siwaBody(f.token(t, goodClaims("raw-nonce", sub)), "raw-nonce", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("valid sign-in after rejection (%s): %d %s", sub, w.Code, w.Body.String())
		}
	}
}

func TestAppleNativeSignInKeyAvailability(t *testing.T) {
	f := newSiwaFixture(t)
	s := newSiwaTestServer(t)

	// Apple unreachable and nothing cached: fail closed.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer dead.Close()
	appleKeys.url = dead.URL
	w := siwaPost(s, siwaBody(f.token(t, goodClaims("raw-nonce", "u1")), "raw-nonce", ""))
	if w.Code != http.StatusUnauthorized || len(s.accounts.List()) != 0 {
		t.Fatalf("jwks down: %d accounts %d", w.Code, len(s.accounts.List()))
	}

	// Keys cached by a successful sign-in keep working through an outage.
	appleKeys.url = f.srv.URL + "/auth/keys"
	if w := siwaPost(s, siwaBody(f.token(t, goodClaims("raw-nonce", "u1")), "raw-nonce", "")); w.Code != http.StatusOK {
		t.Fatalf("cached path: %d %s", w.Code, w.Body.String())
	}
	appleKeys.mu.Lock()
	appleKeys.fetched = time.Now().Add(-2 * appleJWKSMaxAge) // aged out
	appleKeys.mu.Unlock()
	appleKeys.url = dead.URL
	if w := siwaPost(s, siwaBody(f.token(t, goodClaims("raw-nonce", "u2")), "raw-nonce", "")); w.Code != http.StatusOK {
		t.Fatalf("stale fallback: %d", w.Code)
	}
}

// TestAppleJWKSLive checks Apple's real document against the parser. Opt-in
// (network): ETUNNEL_LIVE_APPLE=1 go test ./server -run TestAppleJWKSLive.
// It exists because an earlier version assumed ES256 keys; Apple publishes RSA.
func TestAppleJWKSLive(t *testing.T) {
	if os.Getenv("ETUNNEL_LIVE_APPLE") == "" {
		t.Skip("set ETUNNEL_LIVE_APPLE=1 to query Apple's JWKS")
	}
	keys, err := (&appleJWKS{url: appleJWKSURL}).fetch()
	if err != nil {
		t.Fatalf("jwks: %v", err)
	}
	rsaKeys := 0
	for kid, k := range keys {
		t.Logf("kid=%s alg=%s", kid, k.alg)
		if k.alg == "RS256" && k.rsa != nil {
			rsaKeys++
		}
	}
	if rsaKeys == 0 {
		t.Fatalf("no RS256 key in Apple's JWKS: %v", keys)
	}
}

func TestCleanDisplayName(t *testing.T) {
	for in, want := range map[string]string{
		"  Ada\n\tLovelace  ":     "Ada Lovelace",
		"Ada\u0000Lovelace\u007f": "AdaLovelace",
		"":                        "",
		strings.Repeat("名", 100):  strings.Repeat("名", 80),
	} {
		if got := cleanDisplayName(in); got != want {
			t.Errorf("cleanDisplayName(%q) = %q, want %q", in, got, want)
		}
	}
}
