package server

// The partner API of docs/partner-burrow.md: another app of this developer
// team sells etunnel's subdomains as its own in-app purchase. etunnel stays
// the only system of record; the partner's backend is the only caller, so
// the bearer token never reaches a device and the account's etunnel key is
// the only credential a device holds.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	partnerTestToken  = "partner-test-token"
	partnerTestBundle = "dev.burrow.Burrow"
	partnerTestFixed  = "dev.burrow.domain.fixed"
	partnerTestShort  = "dev.burrow.domain.three"
)

// partnerTestServer is the Apple test server with the partner API switched
// on for Burrow: one fixed-subdomain product and one short.
func partnerTestServer(t *testing.T) (*Server, *appleTestCA) {
	t.Helper()
	s, ca := appleTestServer(t)
	s.partner = partnerConfig{
		Name:     "burrow",
		Token:    partnerTestToken,
		BundleID: partnerTestBundle,
		Products: map[string]string{partnerTestFixed: customDomainTarget, partnerTestShort: "short-domain-3"},
	}
	return s, ca
}

// partnerCall sends a request to the partner API with the partner token.
func partnerCall(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer "+s.partner.Token)
	w := httptest.NewRecorder()
	s.handlePartner(w, r)
	return w
}

// partnerLink is what POST /api/partner/v1/accounts answers for a subject.
func partnerLink(t *testing.T, s *Server, subject string) map[string]any {
	t.Helper()
	w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", `{"provider":"apple","subject":"`+subject+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("accounts %s: %d %s", subject, w.Code, w.Body.String())
	}
	return decodeJSON(t, w)
}

// partnerBuy sends a Burrow purchase to the partner verify endpoint.
func partnerBuy(t *testing.T, s *Server, ca *appleTestCA, subject string, tx appleTransaction) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"subject": subject, "signedTransaction": ca.jws(t, tx, "ES256")})
	if err != nil {
		t.Fatal(err)
	}
	return partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/verify", string(body))
}

// partnerNotify forwards an App Store notification for subject ("" when
// Burrow does not know the buyer).
func partnerNotify(t *testing.T, s *Server, subject, signedPayload string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"subject": subject, "signedPayload": signedPayload})
	if err != nil {
		t.Fatal(err)
	}
	return partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/notifications", string(body))
}

// fixedTransaction is a consumable bought in Burrow's app.
func fixedTransaction(id, product string) appleTransaction {
	return appleTransaction{TransactionID: id, OriginalTransactionID: id, BundleID: partnerTestBundle,
		ProductID: product, ProductType: "Consumable", Environment: "Production"}
}

// fixedRecord is the account's fixed-subdomain record.
func fixedRecord(t *testing.T, s *Server, email string) ShortDomain {
	t.Helper()
	for _, r := range accountOf(t, s, email).ShortDomains {
		if r.Custom {
			return r
		}
	}
	t.Fatalf("%s holds no fixed-subdomain record: %+v", email, accountOf(t, s, email).ShortDomains)
	return ShortDomain{}
}

// fixedExpiry moves the account's fixed-subdomain record expiry (test clock
// control; the record must be the only one of its kind).
func fixedExpiry(t *testing.T, s *Server, email string, expires time.Time) {
	t.Helper()
	s.accounts.Mutate(email, func(a *Account) {
		for i := range a.ShortDomains {
			if a.ShortDomains[i].Custom {
				a.ShortDomains[i].ExpiresAt = expires
			}
		}
	})
}

// apiMe is GET /api/me for the account's key.
func apiMe(t *testing.T, s *Server, key string) map[string]any {
	t.Helper()
	w := apiMeReq(t, s, key, http.MethodGet, "/api/me", "")
	if w.Code != http.StatusOK {
		t.Fatalf("/api/me: %d %s", w.Code, w.Body.String())
	}
	return decodeJSON(t, w)
}

// listField is a JSON array field of an /api-me-style body (nil: absent).
func listField(m map[string]any, key string) []any {
	v, _ := m[key].([]any)
	return v
}

func TestPartnerAPIIsOffUntilConfigured(t *testing.T) {
	s, _ := partnerTestServer(t)
	s.partner = partnerConfig{}
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/api/partner/v1/accounts"},
		{http.MethodGet, "/api/partner/v1/domains/availability?name=abc"},
		{http.MethodGet, "/api/partner/v1/domains/stock"},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+partnerTestToken)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.handlePartner(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s without PARTNER_BURROW_TOKEN: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
}

func TestPartnerTokenIsRequired(t *testing.T) {
	s, _ := partnerTestServer(t)
	cp := appleTestAccount(t, s, "key-owner@t.test")
	// The comparison is exact: another scheme, another token, or the key of
	// an etunnel user (what a device holds) is not the partner's credential.
	for _, auth := range []string{"", "Bearer wrong", "bearer " + partnerTestToken, "Basic " + partnerTestToken, cp.APIKey} {
		r := httptest.NewRequest(http.MethodGet, "/api/partner/v1/domains/stock", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		s.handlePartner(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("authorization %q: %d %s", auth, w.Code, w.Body.String())
		}
	}
}

func TestPartnerAccountLinkLookupDelete(t *testing.T) {
	s, _ := partnerTestServer(t)
	first := partnerLink(t, s, "apple-sub-1")
	key, _ := first["apiKey"].(string)
	if first["created"] != true || first["source"] != "burrow" || key == "" || first["appAccountToken"] == "" {
		t.Fatalf("first link: %v", first)
	}
	// Without a verified address the account is keyed by Apple's private one.
	if got := first["email"]; got != "apple-sub-1@users.noreply.apple.com" {
		t.Fatalf("email: %v", got)
	}

	// The call is idempotent: the same subject is the same account.
	again := partnerLink(t, s, "apple-sub-1")
	if again["created"] != false || again["apiKey"] != key {
		t.Fatalf("second link must return the same account: %v", again)
	}
	if _, ok := s.accounts.FindByProvider("apple", "apple-sub-1"); !ok {
		t.Fatal("the account is not findable by its Apple identity")
	}

	// A verified address is used when Burrow passes one.
	withEmail := partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts",
		`{"provider":"apple","subject":"apple-sub-2","email":"Me@Example.com","name":"Ann"}`)
	if withEmail.Code != http.StatusOK {
		t.Fatalf("link with email: %d %s", withEmail.Code, withEmail.Body.String())
	}
	if got := decodeJSON(t, withEmail)["email"]; got != "me@example.com" {
		t.Fatalf("email must be normalised: %v", got)
	}

	// Lookup answers the same body.
	w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/accounts/apple/apple-sub-1", "")
	if w.Code != http.StatusOK || decodeJSON(t, w)["apiKey"] != key {
		t.Fatalf("lookup: %d %s", w.Code, w.Body.String())
	}
	if w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/accounts/apple/nobody", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown subject: %d %s", w.Code, w.Body.String())
	}
	if w := partnerCall(t, s, http.MethodPut, "/api/partner/v1/accounts/apple/apple-sub-1", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT: %d", w.Code)
	}

	// Malformed requests are refused before anything is created.
	for _, body := range []string{`{"provider":"google","subject":"x"}`, `{"provider":"apple","subject":""}`, `{"provider":"apple","subject":"` + strings.Repeat("s", 300) + `"}`, `{"email":"x@y.z"}`} {
		if w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", body); w.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", `{"provider":"apple","subject":"x","email":"not an address"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("typed address: %d %s", w.Code, w.Body.String())
	}
	r := httptest.NewRequest(http.MethodPost, "/api/partner/v1/accounts", strings.NewReader(`{"provider":"apple","subject":"x"}`))
	r.Header.Set("Authorization", "Bearer "+partnerTestToken)
	w = httptest.NewRecorder()
	s.handlePartner(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("a body without JSON content type: %d", w.Code)
	}
	if n := len(s.accounts.List()); n != 2 {
		t.Fatalf("refused requests created accounts: %d", n)
	}

	// Delete closes the account; a second delete finds nothing.
	if w := partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/apple-sub-1", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if _, ok := s.accounts.FindByProvider("apple", "apple-sub-1"); ok {
		t.Fatal("the account survived its deletion")
	}
	if _, ok := s.accounts.Lookup(key); ok {
		t.Fatal("the deleted account's key still opens the API")
	}
	if w := partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/apple-sub-1", ""); w.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d", w.Code)
	}
}

// The same Apple ID is the same etunnel account in both apps: a user of the
// etunnel app who links through Burrow gets that account back, with its
// origin - which is what decides a later deletion.
func TestPartnerLinkReusesAnExistingAccount(t *testing.T) {
	s, _ := partnerTestServer(t)
	acct, err := s.accounts.Create("me@t.test", "free")
	if err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate(acct.Email, func(a *Account) { a.Provider, a.Subject = "apple", "both-subs" })
	got := partnerLink(t, s, "both-subs")
	if got["created"] != false || got["apiKey"] != acct.APIKey || got["email"] != acct.Email {
		t.Fatalf("an existing identity must come back as is: %v", got)
	}
	if source, present := got["source"]; present {
		t.Fatalf("an etunnel-made account must not become Burrow's: source=%v", source)
	}
}

// A deletion in Burrow removes only an account that is Burrow's own. One
// that holds etunnel-native data - another origin, a plan bought elsewhere,
// an App Store purchase made in etunnel's app - stays, and Burrow is told.
func TestPartnerDeleteKeepsEtunnelData(t *testing.T) {
	s, _ := partnerTestServer(t)
	refuses := func(subject string) {
		t.Helper()
		w := partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/"+subject, "")
		if w.Code != http.StatusConflict || decodeJSON(t, w)["code"] != "has_etunnel_data" {
			t.Fatalf("delete %s: %d %s", subject, w.Code, w.Body.String())
		}
		if _, ok := s.accounts.FindByProvider("apple", subject); !ok {
			t.Fatalf("%s was deleted", subject)
		}
	}

	// Not created through Burrow.
	native, err := s.accounts.Create("native@t.test", "free")
	if err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate(native.Email, func(a *Account) { a.Provider, a.Subject = "apple", "native-sub" })
	refuses("native-sub")

	// Burrow's, with a passkey.
	withKey := partnerLink(t, s, "passkey-sub")["email"].(string)
	s.accounts.Mutate(withKey, func(a *Account) { a.Passkeys = []Passkey{{}} })
	refuses("passkey-sub")

	// Burrow's, with a plan that is running and was not bought through it.
	paid := partnerLink(t, s, "paid-sub")["email"].(string)
	s.accounts.Mutate(paid, func(a *Account) { a.Tier, a.ExpiresAt = "pro", time.Now().Add(24*time.Hour) })
	refuses("paid-sub")

	// Burrow's, with a purchase made in etunnel's own app.
	bought := partnerLink(t, s, "bought-sub")["email"].(string)
	s.accounts.Mutate(bought, func(a *Account) { appleLink(a).ProductID = appleTestPro })
	refuses("bought-sub")

	// Burrow's with nothing etunnel-native on it: deleted.
	if w := partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/clean-sub", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown subject: %d", w.Code)
	}
	partnerLink(t, s, "clean-sub")
	if w := partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/clean-sub", ""); w.Code != http.StatusNoContent {
		t.Fatalf("clean account: %d %s", w.Code, w.Body.String())
	}
}

// The verify endpoint trusts Apple's signature, then checks that the
// purchase is one it is allowed to apply.
func TestPartnerVerifyRefusesWhatItMust(t *testing.T) {
	s, ca := partnerTestServer(t)
	link := partnerLink(t, s, "buyer")
	key := link["apiKey"].(string)

	// The account must exist first.
	w := partnerBuy(t, s, ca, "stranger", fixedTransaction("v-0", partnerTestFixed))
	if w.Code != http.StatusNotFound || decodeJSON(t, w)["code"] != "account_not_found" {
		t.Fatalf("unknown buyer: %d %s", w.Code, w.Body.String())
	}
	// A transaction of another app - etunnel's own included.
	tx := fixedTransaction("v-1", partnerTestFixed)
	tx.BundleID = appleTestBundle
	if w := partnerBuy(t, s, ca, "buyer", tx); w.Code != http.StatusBadRequest {
		t.Fatalf("another app's transaction: %d %s", w.Code, w.Body.String())
	}
	// A product Burrow did not map.
	if w := partnerBuy(t, s, ca, "buyer", fixedTransaction("v-2", "dev.burrow.llm")); w.Code != http.StatusBadRequest {
		t.Fatalf("unmapped product: %d %s", w.Code, w.Body.String())
	}
	// A sandbox purchase for an account that is not a sandbox tester.
	tx = fixedTransaction("v-3", partnerTestFixed)
	tx.Environment = "Sandbox"
	if w := partnerBuy(t, s, ca, "buyer", tx); w.Code != http.StatusForbidden {
		t.Fatalf("sandbox purchase: %d %s", w.Code, w.Body.String())
	}
	// Malformed requests.
	for _, body := range []string{`{"subject":"buyer"}`, `{"signedTransaction":"x"}`, `{"subject":"buyer","signedTransaction":"not.a.jws"}`} {
		if w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/verify", body); w.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/apple/verify", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET verify: %d", w.Code)
	}
	if got := accountOf(t, s, link["email"].(string)).ShortDomains; len(got) != 0 {
		t.Fatalf("a refused purchase granted something: %+v", got)
	}

	// The other way round: etunnel's own verify endpoint applies only
	// etunnel's products, even for an account Burrow linked.
	own := fixedTransaction("v-4", partnerTestFixed)
	own.BundleID = appleTestBundle
	r := httptest.NewRequest(http.MethodPost, "/api/billing/apple/verify", strings.NewReader(`{"signedTransaction":`+jsonStr(ca.jws(t, own, "ES256"))+`}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+key)
	w = httptest.NewRecorder()
	s.handleAppleVerify(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("etunnel's verify must not know Burrow's products: %d %s", w.Code, w.Body.String())
	}
}

func TestPartnerNotifications(t *testing.T) {
	s, ca := partnerTestServer(t)
	link := partnerLink(t, s, "notified")
	email, token := link["email"].(string), link["appAccountToken"].(string)
	tx := fixedTransaction("n-buy-1", partnerTestFixed)
	tx.AppAccountToken = token
	if w := partnerBuy(t, s, ca, "notified", tx); w.Code != http.StatusOK {
		t.Fatalf("buy: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, link["apiKey"].(string), http.MethodPost, "notified-name"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}

	// A notification for a product Burrow did not map is not ours.
	other := fixedTransaction("n-other", "dev.burrow.llm")
	w := partnerNotify(t, s, "notified", ca.notify(t, "REFUND", "nn-1", other))
	if w.Code != http.StatusOK || decodeJSON(t, w)["handled"] != false {
		t.Fatalf("another product: %d %s", w.Code, w.Body.String())
	}
	// Nor is one for another app.
	foreign := fixedTransaction("n-foreign", partnerTestFixed)
	foreign.BundleID = appleTestBundle
	if w := partnerNotify(t, s, "notified", ca.notify(t, "REFUND", "nn-2", foreign)); w.Code != http.StatusBadRequest {
		t.Fatalf("another app: %d %s", w.Code, w.Body.String())
	}
	// Bad payloads.
	for _, body := range []string{`{"signedPayload":"not.a.jws"}`, `{"subject":"notified"}`, `{"signedPayload":""}`} {
		if w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/notifications", body); w.Code != http.StatusBadRequest {
			t.Fatalf("body %s: %d %s", body, w.Code, w.Body.String())
		}
	}

	// The refund revokes the unit. Burrow does not always know who bought
	// (a notification may arrive after it lost the session): the account is
	// then found by the transaction's appAccountToken.
	w = partnerNotify(t, s, "", ca.notify(t, "REFUND", "nn-3", tx))
	body := decodeJSON(t, w)
	if w.Code != http.StatusOK || body["handled"] != true || body["status"] != "revoked" {
		t.Fatalf("refund: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, email)
	if len(got.ShortDomains) != 0 || containsStr(got.Domains, "notified-name") {
		t.Fatalf("the refund did not revoke record and name: %+v %+v", got.ShortDomains, got.Domains)
	}
	// Apple repeats notifications: a repeat changes nothing.
	w = partnerNotify(t, s, "", ca.notify(t, "REFUND", "nn-3", tx))
	if body := decodeJSON(t, w); w.Code != http.StatusOK || body["handled"] != false {
		t.Fatalf("repeated refund: %d %s", w.Code, w.Body.String())
	}
	// A refund nobody is linked to is nothing to revoke.
	unknown := fixedTransaction("n-nobody", partnerTestFixed)
	w = partnerNotify(t, s, "", ca.notify(t, "REFUND", "nn-4", unknown))
	if body := decodeJSON(t, w); w.Code != http.StatusOK || body["handled"] != false {
		t.Fatalf("refund without an account: %d %s", w.Code, w.Body.String())
	}
	// Test notifications Apple sends from the portal are acknowledged.
	w = partnerNotify(t, s, "notified", ca.notify(t, "TEST", "nn-5", tx))
	if w.Code != http.StatusOK {
		t.Fatalf("TEST notification: %d %s", w.Code, w.Body.String())
	}
}

func TestPartnerAvailability(t *testing.T) {
	s, _ := partnerTestServer(t)
	get := func(query string) map[string]any {
		t.Helper()
		w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/availability"+query, "")
		if w.Code != http.StatusOK {
			t.Fatalf("availability %s: %d %s", query, w.Code, w.Body.String())
		}
		return decodeJSON(t, w)
	}
	cp := appleTestAccount(t, s, "holder@t.test")
	if w := apiDomain(t, s, cp.APIKey, http.MethodPost, "plan-name"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}

	// A fixed name: free, bought by the fixed target, never stocked.
	if got := get("?name=My-App"); got["name"] != "my-app" || got["available"] != true || got["reason"] != "" || got["target"] != customDomainTarget {
		t.Fatalf("fixed name: %v", got)
	} else if _, stocked := got["stock"]; stocked {
		t.Fatalf("a fixed name has no stock: %v", got)
	}
	// The longest name is still a fixed one.
	long := strings.Repeat("a", 63)
	if got := get("?name=" + long); got["valid"] != true || got["target"] != customDomainTarget {
		t.Fatalf("63 characters: %v", got)
	}
	// A short one keeps its stock and its own target.
	if got := get("?name=abc"); got["target"] != "short-domain-3" || got["stock"] == nil || got["available"] != true {
		t.Fatalf("short name: %v", got)
	}
	// Taken and malformed names.
	if got := get("?name=plan-name"); got["reason"] != "taken" || got["available"] != false {
		t.Fatalf("taken name: %v", got)
	}
	for _, name := range []string{"bad_name", "-lead", "trail-", strings.Repeat("a", 64), "with.dot"} {
		if got := get("?name=" + name); got["valid"] != false || got["reason"] != "invalid" {
			t.Fatalf("%s must be invalid: %v", name, got)
		}
	}
	if w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/availability", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("no name: %d", w.Code)
	}
	if w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/domains/availability?name=abc", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST availability: %d", w.Code)
	}

	// The stock of the short lengths is unaffected by longer names.
	w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/stock", "")
	if w.Code != http.StatusOK {
		t.Fatalf("stock: %d", w.Code)
	}
	lens, _ := decodeJSON(t, w)["lens"].(map[string]any)
	if len(lens) != 3 || lens["3"].(map[string]any)["total"] != float64(47952) || lens["1"].(map[string]any)["soldOut"] != false {
		t.Fatalf("stock: %v", lens)
	}
	// Every name of a length is in its total; the kept ones are simply never
	// in what is remaining.
	if got := lens["1"].(map[string]any)["remaining"]; got != float64(shortDomainSellable(1)) {
		t.Fatalf("1-character stock keeps the service's own name out: %v", lens["1"])
	}
	// A name the service keeps is never for sale: a short one or a long
	// one, finished with digits or carrying a brand of this developer.
	for _, name := range []string{"www", "api", "login", "t", "ns1", "etunnel-cli", "burrow2"} {
		if got := get("?name=" + name); got["valid"] != true || got["reason"] != "reserved" || got["available"] != false {
			t.Fatalf("%s must be reserved: %v", name, got)
		}
	}
	// Developer favourites stay free.
	for _, name := range []string{"dev", "my-api", "apiary", "blogs"} {
		if got := get("?name=" + name); got["available"] != true || got["reason"] != "" {
			t.Fatalf("%s must stay available: %v", name, got)
		}
	}
}

func TestPartnerSuggest(t *testing.T) {
	s, _ := partnerTestServer(t)
	get := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		return partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/suggest"+query, "")
	}
	// A name another account holds is never proposed.
	held := appleTestAccount(t, s, "s1@t.test")
	if w := apiDomain(t, s, held.APIKey, http.MethodPost, "plan-name"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	check := func(query string, wantLen, wantCount int) {
		t.Helper()
		w := get(query)
		if w.Code != http.StatusOK {
			t.Fatalf("suggest %s: %d %s", query, w.Code, w.Body.String())
		}
		got := listField(decodeJSON(t, w), "suggestions")
		if len(got) != wantCount {
			t.Fatalf("suggest %s: %d suggestions, want %d: %s", query, len(got), wantCount, w.Body.String())
		}
		seen := map[string]bool{}
		for _, v := range got {
			m := v.(map[string]any)
			name := m["name"].(string)
			if len(name) != wantLen || !validSubdomain(name) || m["len"] != float64(wantLen) {
				t.Fatalf("suggest %s: bad candidate %v", query, m)
			}
			if seen[name] || s.subdomainTakenBy("nobody", name) || reservedSubdomain(name) {
				t.Fatalf("suggest %s: %s is a duplicate, kept or not free", query, name)
			}
			seen[name] = true
		}
	}
	check("?seed=burrow", 3, 12) // the default is a short name
	check("?seed=burrow&len=4&count=5", 4, 5)
	check("?seed=burrow&len=6&count=8", 6, 8)
	check("?seed=my-app&len=20&count=3", 20, 3) // digits pad a seed that is too short
	check("?seed=burrow&len=1&count=2", 1, 2)
	// Candidates are deterministic.
	if a, b := get("?seed=burrow&len=5"), get("?seed=burrow&len=5"); a.Body.String() != b.Body.String() {
		t.Fatal("the same seed must give the same candidates")
	}
	// A brand of this developer is never proposed, whole or as a part.
	for _, query := range []string{"?seed=burrow&len=6&count=50", "?seed=etunnel&len=7&count=50", "?seed=my-app-www&len=11&count=50"} {
		for _, v := range listField(decodeJSON(t, get(query)), "suggestions") {
			if name := v.(map[string]any)["name"].(string); reservedSubdomain(name) {
				t.Fatalf("suggest %s proposed the kept name %s", query, name)
			}
		}
	}
	for _, query := range []string{"?seed=burrow&len=0", "?seed=burrow&len=21", "?seed=burrow&len=x", "?seed=burrow&count=0", "?seed=burrow&count=51",
		"?seed=&len=3", "?len=3", "?seed=" + strings.Repeat("a", 600)} {
		if w := get(query); w.Code != http.StatusBadRequest {
			t.Fatalf("suggest %s: %d %s", query, w.Code, w.Body.String())
		}
	}
}

func TestPartnerConfigFromEnv(t *testing.T) {
	t.Setenv("PARTNER_BURROW_TOKEN", "  tok  ")
	t.Setenv("PARTNER_BURROW_BUNDLE_ID", "")
	t.Setenv("PARTNER_BURROW_PRODUCTS", "dev.burrow.one:short-domain-1;dev.burrow.fixed:custom-domain;dev.burrow.bad:pro;dev.burrow.nocolon")
	c := partnerFromEnv()
	if c.Token != "tok" || c.Name != "burrow" || c.BundleID != "dev.burrow.Burrow" {
		t.Fatalf("token/bundle: %+v", c)
	}
	if len(c.Products) != 2 || c.Products["dev.burrow.one"] != "short-domain-1" || c.Products["dev.burrow.fixed"] != customDomainTarget {
		t.Fatalf("products: %v", c.Products)
	}
	if !c.enabled() || (partnerConfig{}).enabled() {
		t.Fatal("only a configured token switches the partner API on")
	}
	if len(c.Problems) != 2 {
		t.Fatalf("the two bad entries must be reported: %v", c.Problems)
	}
	for _, p := range c.Problems {
		if strings.Contains(p, "tok") {
			t.Fatalf("a problem must not echo the token: %q", p)
		}
	}

	// A token without products would reject every purchase: said out loud.
	t.Setenv("PARTNER_BURROW_PRODUCTS", "")
	if c := partnerFromEnv(); c.Token != "tok" || len(c.Products) != 0 || len(c.Problems) != 1 {
		t.Fatalf("token without products: %+v", c)
	}
	// Nothing configured is not a problem: the API is simply off.
	t.Setenv("PARTNER_BURROW_TOKEN", "")
	if c := partnerFromEnv(); c.Token != "" || len(c.Problems) != 0 {
		t.Fatalf("unconfigured: %+v", c)
	}
	// A short target is still checked for its length.
	for _, target := range []string{"short-domain-0", "short-domain-4", "short-domain", "custom-domain-1", "pro"} {
		if partnerTargetAllowed(target) {
			t.Fatalf("target %q must not be allowed", target)
		}
	}
}
