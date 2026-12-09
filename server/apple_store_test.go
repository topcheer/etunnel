package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// appleTestCA is a three-tier PKI shaped like Apple's: root (trust anchor)
// -> intermediate -> leaf that signs the JWS payloads.
type appleTestCA struct {
	roots           *x509.CertPool
	leafDER, intDER []byte
	leafKey         *ecdsa.PrivateKey
}

func newP256(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newAppleTestCA(t *testing.T) *appleTestCA {
	t.Helper()
	now := time.Now()
	caTmpl := func(serial int64, cn string) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn, Organization: []string{"Apple Test"}},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		}
	}
	rootKey := newP256(t)
	rootTmpl := caTmpl(1, "Test Apple Root")
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := x509.ParseCertificate(rootDER)
	intKey := newP256(t)
	intDER, err := x509.CreateCertificate(rand.Reader, caTmpl(2, "Test WWDR"), root, &intKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	intCert, _ := x509.ParseCertificate(intDER)
	leafKey := newP256(t)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "Test App Store"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, intCert, &leafKey.PublicKey, intKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return &appleTestCA{roots: roots, leafDER: leafDER, intDER: intDER, leafKey: leafKey}
}

// jws signs payload the way Apple does: ES256 over header.payload with the
// x5c chain [leaf, intermediate] in the header.
func (ca *appleTestCA) jws(t *testing.T, payload any, alg string) string {
	t.Helper()
	pb, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	hdr, _ := json.Marshal(map[string]any{
		"alg": alg,
		"x5c": []string{base64.StdEncoding.EncodeToString(ca.leafDER), base64.StdEncoding.EncodeToString(ca.intDER)},
	})
	signing := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pb)
	sig, err := signES256(ca.leafKey, signing)
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + sig
}

func (ca *appleTestCA) notify(t *testing.T, typ, uuid string, tx appleTransaction) string {
	t.Helper()
	return ca.jws(t, map[string]any{
		"notificationType": typ, "subtype": "INITIAL_BUY", "notificationUUID": uuid,
		"data": map[string]any{
			"bundleId": tx.BundleID, "environment": tx.Environment,
			"signedTransactionInfo": ca.jws(t, tx, "ES256"),
		},
	}, "ES256")
}

const (
	appleTestBundle    = "dev.ggcode.etunnel"
	appleTestPro       = "dev.ggcode.etunnel.pro"
	appleTestStarter   = "dev.ggcode.etunnel.starter"
	appleTestShort     = "dev.ggcode.etunnel.short1"
	appleTestAppToken  = "11111111-1111-4111-8111-111111111111"
	appleTestAppToken2 = "22222222-2222-4222-8222-222222222222"
)

func appleTestServer(t *testing.T) (*Server, *appleTestCA) {
	t.Helper()
	s := obsTestServer(t, nil)
	ca := newAppleTestCA(t)
	s.appleIAP = appleIAPConfig{
		BundleID:      appleTestBundle,
		Products:      map[string]string{appleTestPro: "pro", appleTestStarter: "starter", appleTestShort: "short-domain-1"},
		SandboxEmails: map[string]bool{"sandbox@t.test": true},
		Roots:         ca.roots,
	}
	return s, ca
}

func appleTestAccount(t *testing.T, s *Server, email string) Account {
	t.Helper()
	acct, err := s.accounts.Create(email, "free")
	if err != nil {
		t.Fatal(err)
	}
	cp, _ := s.accounts.Snapshot(acct.APIKey)
	return cp
}

func linkApple(t *testing.T, s *Server, email, token string) {
	t.Helper()
	s.accounts.Mutate(email, func(a *Account) { appleLink(a).AppAccountToken = token })
	s.appleAccts.rebuild(s.accounts.List())
}

func postApple(t *testing.T, s *Server, signedPayload string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"signedPayload": signedPayload})
	r := httptest.NewRequest(http.MethodPost, "/webhooks/appstore", strings.NewReader(string(body)))
	w := httptest.NewRecorder()
	s.handleAppStoreWebhook(w, r)
	return w
}

func accountOf(t *testing.T, s *Server, email string) Account {
	t.Helper()
	cp, ok := s.accountByEmail(email)
	if !ok {
		t.Fatalf("account %s missing", email)
	}
	return cp
}

func proTransaction(id, orig string, expires time.Time) appleTransaction {
	return appleTransaction{
		TransactionID: id, OriginalTransactionID: orig, BundleID: appleTestBundle,
		ProductID: appleTestPro, ProductType: "Auto-Renewable Subscription",
		ExpiresDate: expires.UnixMilli(), AppAccountToken: appleTestAppToken, Environment: "Production",
	}
}

func TestAppleJWSVerify(t *testing.T) {
	ca := newAppleTestCA(t)
	tok := ca.jws(t, map[string]string{"hello": "world"}, "ES256")
	got, err := verifyAppleJWS(tok, ca.roots, time.Now())
	if err != nil || !strings.Contains(string(got), "world") {
		t.Fatalf("valid jws rejected: %v (%s)", err, got)
	}
	parts := strings.Split(tok, ".")
	tampered := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"hello":"tampered"}`)) + "." + parts[2]
	if _, err := verifyAppleJWS(tampered, ca.roots, time.Now()); err == nil {
		t.Fatal("tampered payload accepted")
	}
	if _, err := verifyAppleJWS(tok, newAppleTestCA(t).roots, time.Now()); err == nil {
		t.Fatal("jws signed by an unknown root accepted")
	}
	if _, err := verifyAppleJWS(ca.jws(t, map[string]string{"a": "b"}, "RS256"), ca.roots, time.Now()); err == nil {
		t.Fatal("non-ES256 alg accepted")
	}
	if _, err := verifyAppleJWS(tok, ca.roots, time.Now().Add(48*time.Hour)); err == nil {
		t.Fatal("expired signing certificate accepted")
	}
	if _, err := verifyAppleJWS("not.a.jws", ca.roots, time.Now()); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestAppleIAPFromEnv(t *testing.T) {
	t.Setenv("APPLE_IAP_BUNDLE_ID", " dev.ggcode.etunnel ")
	t.Setenv("APPLE_IAP_PRODUCTS", "p.pro:pro;p.short:short-domain-1;;bad-entry")
	t.Setenv("APPLE_IAP_SANDBOX_EMAILS", "A@T.test, b@t.test")
	c := appleIAPFromEnv()
	if !c.enabled() || c.Roots == nil {
		t.Fatal("expected the embedded Apple Root CA - G3 to enable the channel")
	}
	if c.Products["p.pro"] != "pro" || c.Products["p.short"] != "short-domain-1" || len(c.Problems) != 1 {
		t.Fatalf("products parsed wrong: %v / problems %v", c.Products, c.Problems)
	}
	if !c.SandboxEmails["a@t.test"] || !c.SandboxEmails["b@t.test"] {
		t.Fatal("sandbox allow-list must be lower-cased")
	}
	t.Setenv("APPLE_IAP_BUNDLE_ID", "")
	if appleIAPFromEnv().enabled() {
		t.Fatal("channel must stay off without a bundle id")
	}
}

func TestAppleIAPSandboxWildcard(t *testing.T) {
	t.Setenv("APPLE_IAP_BUNDLE_ID", "dev.x")
	t.Setenv("APPLE_IAP_PRODUCTS", "p:pro")
	t.Setenv("APPLE_IAP_SANDBOX_EMAILS", "a@t.test, *")
	c := appleIAPFromEnv()
	if !c.sandboxAllowed("A@T.test") || !c.sandboxAllowed("anyone@else.test") {
		t.Fatal("the wildcard must let every account redeem sandbox purchases")
	}
	if len(c.Problems) != 1 || !strings.Contains(c.Problems[0], "APPLE_IAP_SANDBOX_EMAILS=*") {
		t.Fatalf("an open sandbox list must be reported at startup: %v", c.Problems)
	}
	t.Setenv("APPLE_IAP_SANDBOX_EMAILS", "a@t.test")
	c = appleIAPFromEnv()
	if !c.sandboxAllowed("a@t.test") || c.sandboxAllowed("anyone@else.test") || len(c.Problems) != 0 {
		t.Fatal("without the wildcard only the listed accounts pass")
	}
}

// Apple answers 401 to a Server API token whose audience or bundle claim is
// wrong, and In-App Purchase keys are app-scoped: without bid nothing works.
func TestAppleServerJWTCarriesDocumentedClaims(t *testing.T) {
	key := newP256(t)
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1796600000, 0)
	tok, err := appleServerJWT("KEY123", "issuer-uuid", "dev.ggcode.etunnel", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("want 3 JWS parts, got %d", len(parts))
	}
	var hdr struct{ Alg, Kid string }
	if hb, _ := base64.RawURLEncoding.DecodeString(parts[0]); json.Unmarshal(hb, &hdr) != nil || hdr.Alg != "ES256" || hdr.Kid != "KEY123" {
		t.Fatalf("header wrong: %s", parts[0])
	}
	var claims map[string]any
	pb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if err := json.Unmarshal(pb, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["iss"] != "issuer-uuid" || claims["aud"] != "appstoreconnect-v1" || claims["bid"] != "dev.ggcode.etunnel" {
		t.Fatalf("claims wrong: %s", pb)
	}
	if _, has := claims["bundleId"]; has || claims["iat"] != float64(now.Unix()) || claims["exp"] != float64(now.Add(5*time.Minute).Unix()) {
		t.Fatalf("claims wrong: %s", pb)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("signature is not a raw R||S ES256 signature over the signing input")
	}
}

func TestAppStoreSubscribedGrantsTierAndDedupes(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "buyer@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	expires := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second)
	tx := proTransaction("tx-1", "orig-1", expires)
	signed := ca.notify(t, "SUBSCRIBED", "n-1", tx)
	if w := postApple(t, s, signed); w.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != expires.Unix() {
		t.Fatalf("tier not granted: %+v", got)
	}
	if got.AppStore == nil || got.AppStore.OriginalTransactionID != "orig-1" || !got.AppStore.AutoRenew {
		t.Fatalf("app store link not recorded: %+v", got.AppStore)
	}
	if w := postApple(t, s, signed); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "duplicate") {
		t.Fatalf("replay must be a no-op duplicate: %d %s", w.Code, w.Body.String())
	}
	// A renewal without the token still finds the account through the
	// original transaction id and extends the period.
	tx2 := proTransaction("tx-2", "orig-1", expires.Add(24*time.Hour))
	tx2.AppAccountToken = ""
	if w := postApple(t, s, ca.notify(t, "DID_RENEW", "n-2", tx2)); w.Code != http.StatusOK {
		t.Fatalf("renewal: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); got.ExpiresAt.Unix() != expires.Add(24*time.Hour).Unix() {
		t.Fatalf("renewal did not extend the period: %v", got.ExpiresAt)
	}
	// A longer entitlement from another channel is never shortened.
	s.accounts.Mutate(cp.Email, func(a *Account) { a.ExpiresAt = time.Now().Add(60 * 24 * time.Hour) })
	if w := postApple(t, s, ca.notify(t, "DID_RENEW", "n-3", tx2)); w.Code != http.StatusOK {
		t.Fatalf("renewal 2: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); got.ExpiresAt.Before(time.Now().Add(59 * 24 * time.Hour)) {
		t.Fatal("apple renewal shortened a longer web entitlement")
	}
}

func TestAppStoreRefundDowngradesAndKicksTunnel(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "refund@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := proTransaction("tx-r", "orig-r", time.Now().Add(30*24*time.Hour))
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-sub", tx)); w.Code != http.StatusOK {
		t.Fatalf("subscribe: %d", w.Code)
	}
	snap := accountOf(t, s, cp.Email)
	sess := &Session{srv: s, id: "sess-refund", sub: "refundsub", url: "https://refundsub.t.test", ip: "203.0.113.9:1", account: &snap, closed: make(chan struct{})}
	if err := s.reg.Acquire("refundsub", sess); err != nil {
		t.Fatal(err)
	}
	if w := postApple(t, s, ca.notify(t, "REFUND", "n-refund", tx)); w.Code != http.StatusOK {
		t.Fatalf("refund: %d", w.Code)
	}
	if got := accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatalf("refund did not downgrade: %s", got.Tier)
	}
	select {
	case <-sess.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("refund did not kick the account's tunnel")
	}
}

func TestAppStoreExpiryKeepsLongerWebEntitlement(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "web@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	// The account holds a web period well into the future; Apple's EXPIRED
	// (for a sub that ended now) must not cut it.
	s.accounts.Mutate(cp.Email, func(a *Account) { a.Tier = "pro"; a.ExpiresAt = time.Now().Add(20 * 24 * time.Hour) })
	tx := proTransaction("tx-e", "orig-e", time.Now().Add(-time.Hour))
	if w := postApple(t, s, ca.notify(t, "EXPIRED", "n-exp", tx)); w.Code != http.StatusOK {
		t.Fatalf("expired: %d", w.Code)
	}
	if got := accountOf(t, s, cp.Email); got.Tier != "pro" {
		t.Fatal("EXPIRED cut an entitlement owned by another channel")
	}
}

func TestAppleConsumableAppliedOnce(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "short@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := appleTransaction{TransactionID: "c-1", OriginalTransactionID: "c-1", BundleID: appleTestBundle,
		ProductID: appleTestShort, ProductType: "Consumable", AppAccountToken: appleTestAppToken, Environment: "Production"}
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-c1", tx)); w.Code != http.StatusOK {
		t.Fatalf("consumable: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if len(got.ShortDomains) != 1 {
		t.Fatal("short-domain record not granted")
	}
	first := got.ShortDomains[0].ExpiresAt
	// The record is bound to the purchase that paid for it.
	if r := got.ShortDomains[0].Receipts; len(r) != 1 || r[0] != "c-1" {
		t.Fatalf("receipt not bound to the record: %v", r)
	}
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-c2", tx)); w.Code != http.StatusOK {
		t.Fatalf("replayed consumable: %d", w.Code)
	}
	got = accountOf(t, s, cp.Email)
	if len(got.AppStore.Consumed) != 1 || !got.ShortDomains[0].ExpiresAt.Equal(first) {
		t.Fatalf("consumable applied twice: consumed=%v expires=%v", got.AppStore.Consumed, got.ShortDomains[0].ExpiresAt)
	}
	// Refund releases the names (same path as the other channels).
	if w := postApple(t, s, ca.notify(t, "REFUND", "n-c3", tx)); w.Code != http.StatusOK {
		t.Fatalf("consumable refund: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); len(got.ShortDomains) != 0 {
		t.Fatal("refund did not revoke the short-domain record")
	}
	// A refund only takes the record its transaction paid for: another
	// purchase of the account survives it.
	tx2 := tx
	tx2.TransactionID, tx2.OriginalTransactionID = "c-9", "c-9"
	if w := postApple(t, s, ca.notify(t, "ONE_TIME_CHARGE", "n-c9", tx2)); w.Code != http.StatusOK {
		t.Fatalf("second consumable: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); len(got.ShortDomains) != 1 {
		t.Fatalf("second purchase not granted: %+v", got.ShortDomains)
	}
	// (c-1 was consumed already, so refunding it again finds nothing.)
	if w := postApple(t, s, ca.notify(t, "REFUND", "n-c10", tx)); w.Code != http.StatusOK {
		t.Fatalf("refund of the old transaction: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); len(got.ShortDomains) != 1 {
		t.Fatalf("a refund took a record its receipt did not pay for: %+v", got.ShortDomains)
	}
	if w := postApple(t, s, ca.notify(t, "REFUND", "n-c11", tx2)); w.Code != http.StatusOK {
		t.Fatalf("refund of the second purchase: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); len(got.ShortDomains) != 0 {
		t.Fatalf("refund of its own transaction did not revoke the record: %+v", got.ShortDomains)
	}
}

// Apple bills a consumable as ONE_TIME_CHARGE, not SUBSCRIBED (the live
// journal showed ONE_TIME_CHARGE falling into the unhandled branch): the
// webhook alone must credit the purchase, for when the app's /verify never
// arrives.
func TestAppleConsumableWebhookIsONE_TIME_CHARGE(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "otc@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := appleTransaction{TransactionID: "c-otc", OriginalTransactionID: "c-otc", BundleID: appleTestBundle,
		ProductID: appleTestShort, ProductType: "Consumable", AppAccountToken: appleTestAppToken, Environment: "Production"}
	if w := postApple(t, s, ca.notify(t, "ONE_TIME_CHARGE", "n-otc", tx)); w.Code != http.StatusOK {
		t.Fatalf("ONE_TIME_CHARGE: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if len(got.ShortDomains) == 0 || len(got.AppStore.Consumed) != 1 {
		t.Fatalf("webhook-only consumable not credited: records=%+v consumed=%v", got.ShortDomains, got.AppStore.Consumed)
	}
}

// The webhook and the app's verify call can deliver the same consumable
// transaction concurrently; exactly one apply may go through (#460: the
// check-then-apply split recorded one sandbox transaction twice).
func TestAppleConsumableConcurrentApplyGrantsOnce(t *testing.T) {
	s, _ := appleTestServer(t)
	cp := appleTestAccount(t, s, "race@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := appleTransaction{TransactionID: "c-race", OriginalTransactionID: "c-race", BundleID: appleTestBundle,
		ProductID: appleTestShort, ProductType: "Consumable", AppAccountToken: appleTestAppToken, Environment: "Production"}
	const n = 16
	target := s.appleIAP.Products[appleTestShort] // the server-side "short-domain-N" id
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = s.applyAppleConsumable(cp.Email, target, tx)
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("apply %d: %v", i, err)
		}
	}
	got := accountOf(t, s, cp.Email)
	if len(got.ShortDomains) == 0 || got.ShortDomains[0].Len != shortDomainLen(target) {
		t.Fatalf("record not granted: %+v", got.ShortDomains)
	}
	if len(got.AppStore.Consumed) != 1 {
		t.Fatalf("transaction applied %d times: %v", len(got.AppStore.Consumed), got.AppStore.Consumed)
	}
}

// A renewal that lands through the app's /verify carries the record's new
// expiry back, so the app can say "renewed until" without a second round
// trip - and a first purchase reports the expiry it started with.
func TestAppleVerifyReportsShortDomainExpiry(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "renew@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := appleTransaction{TransactionID: "c-renew-1", OriginalTransactionID: "c-renew-1", BundleID: appleTestBundle,
		ProductID: appleTestShort, ProductType: "Consumable", AppAccountToken: appleTestAppToken, Environment: "Production"}
	call := func(tx appleTransaction) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/billing/apple/verify", strings.NewReader(`{"signedTransaction":`+jsonStr(ca.jws(t, tx, "ES256"))+`}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+cp.APIKey)
		w := httptest.NewRecorder()
		s.handleAppleVerify(w, r)
		return w
	}
	w := call(tx)
	first := shortRecord(t, s, cp.Email).ExpiresAt
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"expiresAt":"`+first.UTC().Format(time.RFC3339)+`"`) {
		t.Fatalf("first purchase must report its expiry: %d %s", w.Code, w.Body.String())
	}
	// Into the renewal window; the owner starts the renewal on the server.
	// Only a held name is renewable, so the unit gets its name first.
	if w := apiDomain(t, s, cp.APIKey, http.MethodPost, "k"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	shortExpiry(t, s, cp.Email, time.Now().Add(48*time.Hour))
	if w := apiRenew(t, s, cp.APIKey, http.MethodPost, "k"); w.Code != http.StatusOK {
		t.Fatalf("renew intent: %d %s", w.Code, w.Body.String())
	}
	if !shortRecord(t, s, cp.Email).RenewUntil.After(time.Now()) {
		t.Fatal("renew intent not recorded")
	}
	renewed := tx
	renewed.TransactionID, renewed.OriginalTransactionID = "c-renew-2", "c-renew-2"
	w = call(renewed)
	want := shortRecord(t, s, cp.Email).ExpiresAt
	if len(accountOf(t, s, cp.Email).ShortDomains) != 1 {
		t.Fatal("the renewal must extend the record, not add one")
	}
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"expiresAt":"`+want.UTC().Format(time.RFC3339)+`"`) {
		t.Fatalf("renewal must report the new expiry: %d %s", w.Code, w.Body.String())
	}
	if !want.After(first) {
		t.Fatalf("expiry not moved: %s -> %s", first, want)
	}
}

func TestAppleSandboxRequiresAllowList(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "dev@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := proTransaction("tx-s", "orig-s", time.Now().Add(30*24*time.Hour))
	tx.Environment = "Sandbox"
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-s1", tx)); w.Code != http.StatusOK {
		t.Fatalf("sandbox: %d", w.Code)
	}
	if got := accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatal("sandbox purchase credited an account that is not allow-listed")
	}
	s.appleIAP.SandboxEmails["dev@t.test"] = true
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-s2", tx)); w.Code != http.StatusOK {
		t.Fatalf("sandbox 2: %d", w.Code)
	}
	if got := accountOf(t, s, cp.Email); got.Tier != "pro" || got.AppStore.Environment != "Sandbox" {
		t.Fatalf("allow-listed sandbox purchase not credited: %+v", got)
	}
}

func TestAppleUnlinkedAndUnmappedNotificationsAreAccepted(t *testing.T) {
	s, ca := appleTestServer(t)
	tx := proTransaction("tx-u", "orig-u", time.Now().Add(30*24*time.Hour))
	tx.AppAccountToken = "" // nobody linked: must 200 (Apple must not retry)
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-u", tx)); w.Code != http.StatusOK {
		t.Fatalf("unlinked: %d", w.Code)
	}
	tx2 := tx
	tx2.ProductID = "com.other.product"
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", "n-u2", tx2)); w.Code != http.StatusOK {
		t.Fatalf("unmapped: %d", w.Code)
	}
	if w := postApple(t, s, "garbage"); w.Code != http.StatusBadRequest {
		t.Fatalf("garbage payload: %d", w.Code)
	}
	s.appleIAP = appleIAPConfig{}
	if w := postApple(t, s, "x"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled channel must 503: %d", w.Code)
	}
}

func TestAppleVerifyEndpoint(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "app@t.test")
	tx := proTransaction("tx-v", "orig-v", time.Now().Add(30*24*time.Hour))
	tx.AppAccountToken = appleTestAppToken2
	call := func(key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/billing/apple/verify", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		s.handleAppleVerify(w, r)
		return w
	}
	if w := call("", `{"signedTransaction":"x"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", w.Code)
	}
	if w := call(cp.APIKey, `{"signedTransaction":"not-a-jws"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("bad jws: %d", w.Code)
	}
	other := tx
	other.BundleID = "com.someone.else"
	if w := call(cp.APIKey, `{"signedTransaction":`+jsonStr(ca.jws(t, other, "ES256"))+`}`); w.Code != http.StatusBadRequest {
		t.Fatalf("foreign bundle: %d", w.Code)
	}
	w := call(cp.APIKey, `{"signedTransaction":`+jsonStr(ca.jws(t, tx, "ES256"))+`}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"active"`) || !strings.Contains(w.Body.String(), `"tier":"pro"`) {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.AppStore == nil || got.AppStore.AppAccountToken != appleTestAppToken2 {
		t.Fatalf("verify did not bind/grant: %+v", got)
	}
	if email, ok := s.appleAccts.lookup(appleTestAppToken2, ""); !ok || email != cp.Email {
		t.Fatal("token not indexed for later notifications")
	}
	// A revoked transaction is reported and the tier ends.
	revoked := tx
	revoked.RevocationDate = time.Now().UnixMilli()
	if w := call(cp.APIKey, `{"signedTransaction":`+jsonStr(ca.jws(t, revoked, "ES256"))+`}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"revoked"`) {
		t.Fatalf("revoked: %d %s", w.Code, w.Body.String())
	}
	if got = accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatal("revoked transaction left the tier active")
	}
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestAppleVerifyServerCrossCheck(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "xcheck@t.test")
	tx := proTransaction("tx-x", "orig-x", time.Now().Add(30*24*time.Hour))
	srvKey := newP256(t)
	der, _ := x509.MarshalPKCS8PrivateKey(srvKey)
	var gotPath, gotAuth string
	serverTx := tx
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]string{"signedTransactionInfo": ca.jws(t, serverTx, "ES256")})
	}))
	defer api.Close()
	s.appleIAP.KeyID, s.appleIAP.IssuerID = "KEY1", "issuer-1"
	s.appleIAP.ServerKey = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	s.appleIAP.ServerURL = api.URL
	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/billing/apple/verify", strings.NewReader(`{"signedTransaction":`+jsonStr(ca.jws(t, tx, "ES256"))+`}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+cp.APIKey)
		w := httptest.NewRecorder()
		s.handleAppleVerify(w, r)
		return w
	}
	if w := call(); w.Code != http.StatusOK {
		t.Fatalf("cross-check ok case: %d %s", w.Code, w.Body.String())
	}
	if gotPath != "/inApps/v1/transactions/tx-x" || !strings.HasPrefix(gotAuth, "Bearer ") || strings.Count(gotAuth, ".") != 2 {
		t.Fatalf("server api call wrong: path=%q auth=%q", gotPath, gotAuth)
	}
	// Apple's copy naming another product than the client claimed must
	// refuse to grant.
	mismatch := serverTx
	mismatch.ProductID = appleTestShort
	serverTx = mismatch
	s.accounts.Mutate(cp.Email, func(a *Account) { a.Tier = "free" })
	if w := call(); w.Code != http.StatusBadGateway {
		t.Fatalf("mismatch: %d %s", w.Code, w.Body.String())
	}
	if got := accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatal("mismatched server transaction granted a tier")
	}
}
