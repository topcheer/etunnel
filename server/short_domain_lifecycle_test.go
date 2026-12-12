package server

// Lifecycle of a premium short subdomain: the purchase is a record bound to
// ONE name until it expires. Removing the name keeps the record (and the
// name reserved for its owner) until the expiry; the owner can restore it
// or, in the last five days, renew it with another purchase; at the expiry
// the reaper drops record and name.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shortRecord returns the account's only short-domain record.
func shortRecord(t *testing.T, s *Server, email string) ShortDomain {
	t.Helper()
	recs := accountOf(t, s, email).ShortDomains
	if len(recs) != 1 {
		t.Fatalf("%s holds %d short-domain records, want 1: %+v", email, len(recs), recs)
	}
	return recs[0]
}

// shortExpiry moves the account's record expiry (test clock control).
func shortExpiry(t *testing.T, s *Server, email string, expires time.Time) time.Time {
	t.Helper()
	s.accounts.Mutate(email, func(a *Account) {
		if len(a.ShortDomains) != 1 {
			t.Fatalf("one record expected: %+v", a.ShortDomains)
		}
		a.ShortDomains[0].ExpiresAt = expires
	})
	return expires
}

// apiDomain calls POST/DELETE /api/me/domain[/name] with the account's key.
func apiDomain(t *testing.T, s *Server, key, method, name string) *httptest.ResponseRecorder {
	t.Helper()
	path, body := "/api/me/domain", ""
	if method == http.MethodDelete {
		path += "/" + name
	} else {
		body = `{"domain":"` + name + `"}`
	}
	return apiMeReq(t, s, key, method, path, body)
}

func apiRenew(t *testing.T, s *Server, key, method, domain string) *httptest.ResponseRecorder {
	t.Helper()
	return apiMeReq(t, s, key, method, "/api/me/domain/renew", `{"domain":"`+domain+`"}`)
}

// domainCheck is the portal's availability probe for a signed-in account.
func domainCheck(t *testing.T, s *Server, email, name string) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/me/domain-check?d="+name, nil)
	r.AddCookie(s.sessionCookie(email))
	w := httptest.NewRecorder()
	s.handleDomainCheck(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("domain-check %s: %d %s", name, w.Code, w.Body.String())
	}
	return decodeJSON(t, w)
}

func TestShortDomainRemovalKeepsTheRecordUntilExpiry(t *testing.T) {
	s := newBillingTestServer(t)
	s.auth.sessionSecret = "t"
	key, err := s.activate("u@x.com", "short-domain-3")
	if err != nil {
		t.Fatal(err)
	}
	expiry := shortRecord(t, s, "u@x.com").ExpiresAt
	if w := apiDomain(t, s, key, http.MethodPost, "dev"); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}

	// Remove: the name leaves the account, the record stays with it.
	w := apiDomain(t, s, key, http.MethodDelete, "dev")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"reservedUntil"`) {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "u@x.com"); rec.Name != "dev" || !rec.Released || !rec.ExpiresAt.Equal(expiry) {
		t.Fatalf("remove must keep the record bound to its name: %+v", rec)
	}
	acct := accountOf(t, s, "u@x.com")
	if containsStr(acct.Domains, "dev") {
		t.Fatalf("removed name still in use: %v", acct.Domains)
	}

	// What the app reads: the name is gone from the active domains, the
	// record shows as released, the legacy single-record shape is empty.
	w = apiMeReq(t, s, key, http.MethodGet, "/api/me", "")
	me := decodeJSON(t, w)
	if names, _ := me["domains"].([]any); len(names) != 0 {
		t.Fatalf("released name still listed as a domain: %v", me["domains"])
	}
	if me["paidShort"] != nil {
		t.Fatalf("a released record must not show as the live legacy entitlement: %v", me["paidShort"])
	}
	recs, _ := me["shortDomains"].([]any)
	if len(recs) != 1 {
		t.Fatalf("shortDomains = %v, want the released record", me["shortDomains"])
	}
	rec := recs[0].(map[string]any)
	if rec["name"] != "dev" || rec["released"] != true || rec["len"] != float64(3) {
		t.Fatalf("released record view = %v", rec)
	}

	// Reserved for its owner: nobody else can register it, in use or not.
	if _, err := s.activate("other@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	other, _ := s.accounts.LookupEmail("other@x.com")
	if w := apiDomain(t, s, other.APIKey, http.MethodPost, "dev"); w.Code != http.StatusConflict {
		t.Fatalf("another account took a reserved name: %d %s", w.Code, w.Body.String())
	}
	if got := domainCheck(t, s, "other@x.com", "dev"); got["ok"] != false {
		t.Fatalf("reserved name shows available to others: %v", got)
	}
	// The stock still counts it: it is not back in the pool.
	if got := s.shortDomainRemaining(3); got != shortDomainSellable(3)-2 {
		t.Fatalf("a released record must keep its unit taken: %d left", got)
	}

	// The owner's probe says the name is theirs to restore.
	got := domainCheck(t, s, "u@x.com", "dev")
	if got["ok"] != true || got["premium"] == true || got["reservedUntil"] == nil {
		t.Fatalf("owner's released name must read as restorable: %v", got)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "dev"); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "u@x.com"); rec.Released || !containsStr(accountOf(t, s, "u@x.com").Domains, "dev") {
		t.Fatalf("restore not recorded: %+v", rec)
	}

	// The expiry ends the reservation: record and name go, the name is free.
	apiDomain(t, s, key, http.MethodDelete, "dev") // released again
	shortExpiry(t, s, "u@x.com", time.Now().Add(-time.Minute))
	s.reapExpiredShortDomains(time.Now())
	if got := accountOf(t, s, "u@x.com"); len(got.ShortDomains) != 0 || containsStr(got.Domains, "dev") {
		t.Fatalf("expired record survived: %+v %v", got.ShortDomains, got.Domains)
	}
	if w := apiDomain(t, s, other.APIKey, http.MethodPost, "dev"); w.Code != http.StatusOK {
		t.Fatalf("expired name not free for others: %d %s", w.Code, w.Body.String())
	}
}

func TestShortDomainRenewalWindowAndExtension(t *testing.T) {
	s := newBillingTestServer(t)
	key, err := s.activate("u@x.com", "short-domain-3")
	if err != nil {
		t.Fatal(err)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "dev"); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	renew := func() *httptest.ResponseRecorder { return apiRenew(t, s, key, http.MethodPost, "dev") }

	// Closed until five days before the expiry.
	w := renew()
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "short_domain_renew_early") || !strings.Contains(w.Body.String(), "renewalOpensAt") {
		t.Fatalf("renewal outside the window: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "u@x.com"); !rec.RenewUntil.IsZero() {
		t.Fatalf("a refused renewal must not arm anything: %+v", rec)
	}

	// Inside the window the renewal is armed, and the purchase extends the
	// SAME record by a period counted from its old expiry.
	inWindow := shortExpiry(t, s, "u@x.com", time.Now().Add(2*24*time.Hour))
	w = renew()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"product":"short-domain-3"`) {
		t.Fatalf("renewal in the window: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "u@x.com"); !rec.RenewUntil.After(time.Now()) {
		t.Fatalf("renewal intent not armed: %+v", rec)
	}
	stockBefore := s.shortDomainRemaining(3)
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	rec := shortRecord(t, s, "u@x.com")
	if !rec.ExpiresAt.Equal(inWindow.Add(subscriptionPeriod)) || !rec.RenewUntil.IsZero() || rec.Released {
		t.Fatalf("renewal did not extend the record: %+v", rec)
	}
	if got := s.shortDomainRemaining(3); got != stockBefore {
		t.Fatalf("a renewal must not take a new unit of stock: %d -> %d", stockBefore, got)
	}

	// A released name is renewed back into use.
	shortExpiry(t, s, "u@x.com", time.Now().Add(24*time.Hour))
	apiDomain(t, s, key, http.MethodDelete, "dev")
	if w := renew(); w.Code != http.StatusOK {
		t.Fatalf("renew a released name: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	if rec := shortRecord(t, s, "u@x.com"); rec.Released || !containsStr(accountOf(t, s, "u@x.com").Domains, "dev") {
		t.Fatalf("a renewal must put a released name back in use: %+v", rec)
	}

	// Without an intent the same purchase is a new unit.
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	if got := accountOf(t, s, "u@x.com"); len(got.ShortDomains) != 2 || got.ShortDomains[1].Name != "" {
		t.Fatalf("a purchase without an intent must add a unit: %+v", got.ShortDomains)
	}

	// A cancelled renewal: the intent goes, the next purchase is a new unit.
	s.accounts.Mutate("u@x.com", func(a *Account) { a.ShortDomains[0].ExpiresAt = time.Now().Add(24 * time.Hour) })
	if w := renew(); w.Code != http.StatusOK {
		t.Fatalf("renew: %d %s", w.Code, w.Body.String())
	}
	if w := apiRenew(t, s, key, http.MethodDelete, "dev"); w.Code != http.StatusOK {
		t.Fatalf("cancel renewal: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	if got := accountOf(t, s, "u@x.com"); len(got.ShortDomains) != 3 {
		t.Fatalf("a cancelled renewal must not renew: %+v", got.ShortDomains)
	}

	// The payment lands after the expiry while the intent still runs: the
	// record is renewed from now, not from the expiry that already passed.
	s.accounts.Mutate("u@x.com", func(a *Account) {
		a.ShortDomains[0].ExpiresAt = time.Now().Add(-time.Hour)
		a.ShortDomains[0].RenewUntil = time.Now().Add(time.Hour)
	})
	before := time.Now()
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	if got := accountOf(t, s, "u@x.com"); len(got.ShortDomains) != 3 {
		t.Fatalf("the renewal took a new unit: %+v", got.ShortDomains)
	} else if d := got.ShortDomains[0].ExpiresAt.Sub(before); d < subscriptionPeriod-time.Minute || d > subscriptionPeriod+time.Minute {
		t.Fatalf("a lapsed record must start its period now: %v", got.ShortDomains[0].ExpiresAt)
	}

	// Only a name a purchase covers renews.
	if w := apiRenew(t, s, key, http.MethodPost, "zzz"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown name: %d %s", w.Code, w.Body.String())
	}
	// A long name is a valid request - a fixed subdomain renews the same
	// way (TestFixedDomainLifecycle) - so one no purchase covers is not
	// found, and a malformed one is still refused before any lookup.
	if w := apiRenew(t, s, key, http.MethodPost, "toolong"); w.Code != http.StatusNotFound {
		t.Fatalf("long name without a purchase: %d %s", w.Code, w.Body.String())
	}
	if w := apiRenew(t, s, key, http.MethodPost, "bad_name"); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed name: %d %s", w.Code, w.Body.String())
	}
}

// The portal's Renew button: the checkout request names the record, the
// purchase then extends it. Only the signed-in owner may start it, and a
// plain checkout is a new purchase, not the renewal of a stale intent.
func TestShortDomainCheckoutRenewIntent(t *testing.T) {
	s := newBillingTestServer(t)
	s.auth.sessionSecret = "t"
	key, err := s.activate("u@x.com", "short-domain-3")
	if err != nil {
		t.Fatal(err)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "dev"); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	checkout := func(email, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/billing/checkout", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if email != "" {
			r.AddCookie(s.sessionCookie(email))
		}
		w := httptest.NewRecorder()
		s.handleBillingCheckout(w, r)
		return w
	}
	// No payment provider is configured here: the intent is armed before
	// the provider is consulted, and the checkout itself answers 503.
	const paid = `{"email":"u@x.com","tier":"short-domain-3","provider":"crypto","renew":"dev"}`
	const plain = `{"email":"u@x.com","tier":"short-domain-3","provider":"crypto"}`

	// Window shut: 409 with the code, nothing armed.
	if w := checkout("u@x.com", paid); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "short_domain_renew_early") {
		t.Fatalf("checkout renewal outside the window: %d %s", w.Code, w.Body.String())
	}
	shortExpiry(t, s, "u@x.com", time.Now().Add(48*time.Hour))
	// Not the owner: refused.
	if w := checkout("other@x.com", paid); w.Code != http.StatusForbidden {
		t.Fatalf("renewal started by another session: %d %s", w.Code, w.Body.String())
	}
	if w := checkout("", paid); w.Code != http.StatusForbidden {
		t.Fatalf("renewal started without a session: %d %s", w.Code, w.Body.String())
	}
	// Another name's length: refused.
	if w := checkout("u@x.com", `{"email":"u@x.com","tier":"short-domain-2","provider":"crypto","renew":"dev"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("length mismatch: %d %s", w.Code, w.Body.String())
	}
	// Unknown: 404.
	if w := checkout("u@x.com", `{"email":"u@x.com","tier":"short-domain-3","provider":"crypto","renew":"zzz"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown name: %d %s", w.Code, w.Body.String())
	}
	// Armed.
	if w := checkout("u@x.com", paid); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("checkout (no provider configured): %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "u@x.com"); !rec.RenewUntil.After(time.Now().Add(24 * time.Hour)) {
		t.Fatalf("web renewal intent should outlive a checkout session: %+v", rec)
	}
	// A plain checkout of the same length drops the intent.
	if w := checkout("u@x.com", plain); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("plain checkout: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "u@x.com"); !rec.RenewUntil.IsZero() {
		t.Fatalf("a plain checkout must drop a stale renewal intent: %+v", rec)
	}
}

// The App Store path: the app arms the renewal, the consumable that arrives
// extends the record and is consumed once.
func TestShortDomainAppleRenewalThroughIntent(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "renew@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := appleTransaction{TransactionID: "r-1", OriginalTransactionID: "r-1", BundleID: appleTestBundle,
		ProductID: appleTestShort, ProductType: "Consumable", AppAccountToken: appleTestAppToken, Environment: "Production"}
	if w := postApple(t, s, ca.notify(t, "ONE_TIME_CHARGE", "n-r1", tx)); w.Code != http.StatusOK {
		t.Fatalf("purchase: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, cp.APIKey, http.MethodPost, "k"); w.Code != http.StatusOK {
		t.Fatalf("pick the name: %d %s", w.Code, w.Body.String())
	}
	inWindow := shortExpiry(t, s, cp.Email, time.Now().Add(3*24*time.Hour))
	if w := apiRenew(t, s, cp.APIKey, http.MethodPost, "k"); w.Code != http.StatusOK {
		t.Fatalf("arm the renewal: %d %s", w.Code, w.Body.String())
	}
	renewal := tx
	renewal.TransactionID, renewal.OriginalTransactionID = "r-2", "r-2"
	if w := postApple(t, s, ca.notify(t, "ONE_TIME_CHARGE", "n-r2", renewal)); w.Code != http.StatusOK {
		t.Fatalf("renewal purchase: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if len(got.ShortDomains) != 1 || !got.ShortDomains[0].ExpiresAt.Equal(inWindow.Add(subscriptionPeriod)) {
		t.Fatalf("the consumable did not renew the record: %+v", got.ShortDomains)
	}
	if r := got.ShortDomains[0].Receipts; len(r) != 2 || r[0] != "r-1" || r[1] != "r-2" {
		t.Fatalf("receipts must name both purchases: %v", r)
	}
	if len(got.AppStore.Consumed) != 2 {
		t.Fatalf("consumed = %v", got.AppStore.Consumed)
	}
	// Replayed: applied once.
	if w := postApple(t, s, ca.notify(t, "ONE_TIME_CHARGE", "n-r2b", renewal)); w.Code != http.StatusOK {
		t.Fatalf("replay: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); len(got.ShortDomains) != 1 || len(got.AppStore.Consumed) != 2 {
		t.Fatalf("renewal applied twice: %+v %v", got.ShortDomains, got.AppStore.Consumed)
	}
	// The renewal moved the expiry out of the window: not renewable again.
	if w := apiRenew(t, s, cp.APIKey, http.MethodPost, "k"); w.Code != http.StatusConflict {
		t.Fatalf("renewal window must follow the new expiry: %d %s", w.Code, w.Body.String())
	}
}

// A refund takes the record its receipt paid for - and only that one. An
// empty receipt (a web refund whose order the caller does not know) takes
// every record of the account.
func TestShortDomainRefundRevokesByReceipt(t *testing.T) {
	s := newBillingTestServer(t)
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate("u@x.com", func(a *Account) { a.ShortDomains[0].Receipts = []string{"order-1"} })
	if _, err := s.activate("u@x.com", "short-domain-3"); err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate("u@x.com", func(a *Account) { a.ShortDomains[1].Receipts = []string{"order-2"} })
	s.revokeShortDomainEntitlement("u@x.com", "order-1")
	got := accountOf(t, s, "u@x.com")
	if len(got.ShortDomains) != 1 || got.ShortDomains[0].Receipts[0] != "order-2" {
		t.Fatalf("refund took the wrong record: %+v", got.ShortDomains)
	}
	s.revokeShortDomainEntitlement("u@x.com", "order-unknown")
	if got = accountOf(t, s, "u@x.com"); len(got.ShortDomains) != 1 {
		t.Fatalf("an unrelated receipt must not revoke: %+v", got.ShortDomains)
	}
	s.revokeShortDomainEntitlement("u@x.com", "")
	if got = accountOf(t, s, "u@x.com"); len(got.ShortDomains) != 0 {
		t.Fatalf("an empty receipt must revoke every record: %+v", got.ShortDomains)
	}
}

// A row last written by the single-entitlement binary (`paidShort`) loads
// into the record list; the next save writes both shapes.
func TestShortDomainLegacyJSONRowIsAdopted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	future := time.Now().Add(10 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if err := os.WriteFile(path, []byte(`[
	  {"apiKey":"et_a","email":"a@x.com","tier":"free","created":"2026-01-01T00:00:00Z","domains":["ab"],
	   "paidShort":{"len":2,"expiresAt":"`+future+`","name":"ab"}},
	  {"apiKey":"et_b","email":"b@x.com","tier":"free","created":"2026-01-01T00:00:00Z",
	   "paidShort":{"len":1,"expiresAt":"`+future+`"}}
	]`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewAccountStore(path)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := store.LookupEmail("a@x.com")
	if len(a.ShortDomains) != 1 || a.ShortDomains[0].Name != "ab" || a.ShortDomains[0].Released || a.ShortDomains[0].Len != 2 {
		t.Fatalf("named legacy entitlement not adopted: %+v", a.ShortDomains)
	}
	b, _ := store.LookupEmail("b@x.com")
	if len(b.ShortDomains) != 1 || b.ShortDomains[0].Name != "" {
		t.Fatalf("unpicked legacy entitlement not adopted: %+v", b.ShortDomains)
	}
	// The next save writes the list and the legacy mirror side by side.
	if !store.Mutate("a@x.com", func(x *Account) { x.Name = "n" }) {
		t.Fatal("mutate")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"shortDomains"`) || !strings.Contains(string(raw), `"paidShort"`) {
		t.Fatalf("both shapes must be written: %s", raw)
	}
	// A re-parse keeps the record: the mirror never doubles it.
	if again, err := NewAccountStore(path); err != nil {
		t.Fatal(err)
	} else if a, _ = again.LookupEmail("a@x.com"); len(a.ShortDomains) != 1 {
		t.Fatalf("record list not stable across a reload: %+v", a.ShortDomains)
	}
}

// A Free account that bought a short name owns no plan domain: while the
// record lives, the retention sweep must keep the account.
func TestShortDomainBuyerSurvivesRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	store, err := NewAccountStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("buyer@x.com", "free"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-90 * 24 * time.Hour)
	store.Mutate("buyer@x.com", func(a *Account) { a.Created = old })
	if _, err := store.Create("anon@x.com", "free"); err != nil {
		t.Fatal(err)
	}
	store.Mutate("anon@x.com", func(a *Account) { a.Created = old })
	store.Mutate("buyer@x.com", func(a *Account) {
		a.ShortDomains = []ShortDomain{{Len: 2, ExpiresAt: time.Now().Add(time.Hour), Name: "ab", Released: true}}
	})
	if got := store.PruneInactive(30*24*time.Hour, time.Now()); got != 1 {
		t.Fatalf("pruned %d accounts, want only the anonymous one", got)
	}
	if _, ok := store.LookupEmail("buyer@x.com"); !ok {
		t.Fatal("a short-domain buyer was swept like an anonymous account")
	}
}

// The /me page lists the short-subdomain records with what may be done with
// them, and every domain chip has its own remove.
func TestShortDomainPortalPage(t *testing.T) {
	s := newBillingTestServer(t)
	s.auth.sessionSecret = "t"
	key, err := s.activate("u@x.com", "short-domain-3")
	if err != nil {
		t.Fatal(err)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "dev"); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if _, err := s.activate("u@x.com", "short-domain-2"); err != nil { // a second purchase, name not picked
		t.Fatal(err)
	}
	page := func(lang string) string {
		r := httptest.NewRequest(http.MethodGet, "/me", nil)
		r.AddCookie(s.sessionCookie("u@x.com"))
		r.AddCookie(&http.Cookie{Name: "et_lang", Value: lang})
		w := httptest.NewRecorder()
		s.handleMe(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("/me: %d", w.Code)
		}
		return w.Body.String()
	}
	has := func(body string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Fatalf("page lacks %q: %.400s", w, body)
			}
		}
	}
	body := page("en")
	has(body, "Short subdomains", "yours until", "pick one 2-character name until", `domRemove('dev')`)
	if strings.Contains(body, "domRestore('") || strings.Contains(body, "domRenew('") {
		t.Fatal("nothing is released or renewable yet")
	}
	// Removed: the record reads as reserved, with its restore.
	if w := apiDomain(t, s, key, http.MethodDelete, "dev"); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	has(page("en"), "reserved for you until", `domRestore('dev')`)
	// In the renewal window the record offers the renewal checkouts.
	s.accounts.Mutate("u@x.com", func(a *Account) {
		for i := range a.ShortDomains {
			if a.ShortDomains[i].Name == "dev" {
				a.ShortDomains[i].ExpiresAt = time.Now().Add(48 * time.Hour)
			}
		}
	})
	has(page("en"), `domRenew('crypto','dev')`, `domRenew('paypal','dev')`)
	// The same page in Chinese.
	has(page("zh-CN"), "短域名", "已删除——为你保留至", "前选一个 2 字符的域名")
	// And in Arabic (RTL).
	has(page("ar"), "نطاقات فرعية قصيرة")
}
