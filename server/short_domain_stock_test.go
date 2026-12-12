package server

// Inventory of the premium short subdomains: the supply per name length is
// finite, one purchase is one name, and a sold-out length stops selling on
// every channel (card/crypto checkout, the payment webhook, Apple's
// ONE_TIME_CHARGE notification and the app's /verify).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// shortDomainPost registers a name through the portal's domain action.
func shortDomainPost(s *Server, email, dom string) *httptest.ResponseRecorder {
	body := `{"email":"` + email + `","domain":"` + dom + `","remove":false}`
	r := httptest.NewRequest(http.MethodPost, "/me/domain", bytes.NewBufferString(body))
	r.AddCookie(s.sessionCookie(email))
	r.Header.Set("Origin", "https://"+s.cfg.Domain)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleMeAction(rec, r, "domain")
	return rec
}

func TestShortDomainSupplyMatchesValidNames(t *testing.T) {
	// Count what validSubdomain accepts, character by character.
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789-"
	count := map[int]int{}
	var walk func(string, int)
	walk = func(prefix string, n int) {
		if len(prefix) == n {
			if validSubdomain(prefix) {
				count[n]++
			}
			return
		}
		for _, c := range chars {
			walk(prefix+string(c), n)
		}
	}
	for n := 1; n <= 3; n++ {
		walk("", n)
	}
	want := map[int]int{1: 36, 2: 1296, 3: 47952}
	for n, w := range want {
		if shortDomainSupply(n) != w || count[n] != w {
			t.Errorf("supply(%d) = %d, valid names = %d, want %d", n, shortDomainSupply(n), count[n], w)
		}
	}
}

func TestShortDomainStockInAPIMe(t *testing.T) {
	s := newBillingTestServer(t)
	key, err := s.activate("stock@x.com", "short-domain-1")
	if err != nil {
		t.Fatal(err)
	}
	type meResp struct {
		ShortDomainStock map[string]shortDomainStockView `json:"shortDomainStock"`
	}
	read := func() map[string]shortDomainStockView {
		t.Helper()
		w := apiMeReq(t, s, key, http.MethodGet, "/api/me", "")
		var resp meResp
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || w.Code != http.StatusOK {
			t.Fatalf("api/me: %d %v", w.Code, err)
		}
		return resp.ShortDomainStock
	}
	// One purchase reserved one of the one-character names that are for sale;
	// the other lengths are untouched. A name the service keeps is one of
	// the names that exist (total) and never one left to buy (remaining).
	stock := read()
	if stock["1"] != (shortDomainStockView{Total: 36, Remaining: shortDomainSellable(1) - 1}) || stock["2"].Total != 1296 || stock["3"].Total != 47952 ||
		stock["2"].Remaining != shortDomainSellable(2) || stock["3"].Remaining != shortDomainSellable(3) {
		t.Fatalf("stock after one purchase: %+v", stock)
	}
	for _, n := range []int{1, 2, 3} {
		if shortDomainSellable(n) >= shortDomainSupply(n) {
			t.Fatalf("length %d: the kept names must leave the stock (%d of %d)", n, shortDomainSellable(n), shortDomainSupply(n))
		}
	}
	// Picking the name turns the reservation into the registered name: the
	// unit stays taken, nothing is counted twice.
	if w := apiMeReq(t, s, key, http.MethodPost, "/api/me/domain", `{"domain":"a"}`); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if stock = read(); stock["1"].Remaining != shortDomainSellable(1)-1 {
		t.Fatalf("stock after picking the name: %+v", stock)
	}
	if got := shortRecord(t, s, "stock@x.com"); got.Name != "a" || got.Released {
		t.Fatalf("the purchase did not record its name: %+v", got)
	}
}

func TestShortDomainOnePurchaseOneName(t *testing.T) {
	s := newBillingTestServer(t)
	s.auth.sessionSecret = "t"
	if _, err := s.activate("u@x.com", "short-domain-2"); err != nil {
		t.Fatal(err)
	}
	if rec := shortDomainPost(s, "u@x.com", "ab"); rec.Code != http.StatusOK {
		t.Fatalf("first name: %d %s", rec.Code, rec.Body.String())
	}
	// Re-adding the purchase's own name stays idempotent.
	if rec := shortDomainPost(s, "u@x.com", "ab"); rec.Code != http.StatusOK {
		t.Fatalf("own name again: %d %s", rec.Code, rec.Body.String())
	}
	// A second 2-character name is another purchase, not part of this one.
	rec := shortDomainPost(s, "u@x.com", "cd")
	if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), `"product":"short-domain-2"`) {
		t.Fatalf("second name on one purchase: %d %s", rec.Code, rec.Body.String())
	}
	if got := shortRecord(t, s, "u@x.com"); got.Name != "ab" {
		t.Fatalf("refused claim changed the purchase: %+v", got)
	}

	// Removing the name releases it: the record - and with it the
	// reservation of the name for its owner - stays until the expiry.
	body := `{"email":"u@x.com","domain":"ab","remove":true}`
	r := httptest.NewRequest(http.MethodPost, "/me/domain", bytes.NewBufferString(body))
	r.AddCookie(s.sessionCookie("u@x.com"))
	r.Header.Set("Origin", "https://"+s.cfg.Domain)
	r.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	s.handleMeAction(rec, r, "domain")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"reservedUntil"`) {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	got := shortRecord(t, s, "u@x.com")
	if got.Name != "ab" || !got.Released || containsStr(accountOf(t, s, "u@x.com").Domains, "ab") {
		t.Fatalf("remove must release the name and keep the record: %+v", got)
	}

	// One purchase, one name: the record is still bound to "ab", so a
	// different name is still another purchase.
	if rec := shortDomainPost(s, "u@x.com", "cd"); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("replacement name on the same purchase: %d %s", rec.Code, rec.Body.String())
	}
	// Nobody else can take the released name while the record lives.
	if _, err := s.activate("other@x.com", "short-domain-2"); err != nil {
		t.Fatal(err)
	}
	if rec := shortDomainPost(s, "other@x.com", "ab"); rec.Code != http.StatusConflict {
		t.Fatalf("released name taken by another account: %d %s", rec.Code, rec.Body.String())
	}
	// The owner restores it for free.
	if rec := shortDomainPost(s, "u@x.com", "ab"); rec.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}
	if got := shortRecord(t, s, "u@x.com"); got.Released || !containsStr(accountOf(t, s, "u@x.com").Domains, "ab") {
		t.Fatalf("restore not recorded: %+v", got)
	}
}

// Two names claimed at once under one purchase: the claim and the spending
// of the purchase are one critical section, so exactly one lands.
func TestShortDomainConcurrentClaimsSpendOnePurchase(t *testing.T) {
	s := newBillingTestServer(t)
	s.auth.sessionSecret = "t"
	if _, err := s.activate("u@x.com", "short-domain-2"); err != nil {
		t.Fatal(err)
	}
	names := []string{"aa", "ab", "ac", "ad", "ae", "af", "ag", "ah"}
	codes := make([]int, len(names))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			<-start
			codes[i] = shortDomainPost(s, "u@x.com", name).Code
		}(i, name)
	}
	close(start)
	wg.Wait()
	ok := 0
	for i, code := range codes {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusPaymentRequired:
		default:
			t.Fatalf("%s: unexpected %d", names[i], code)
		}
	}
	paid := shortRecord(t, s, "u@x.com")
	if ok != 1 || paid.Name == "" {
		t.Fatalf("one purchase landed %d names (record %+v)", ok, paid)
	}
}

// shortDomainFill exhausts the 1-character tier: every name that is for
// sale is bought once.
func shortDomainFill(t *testing.T, s *Server) {
	t.Helper()
	for i := 0; s.shortDomainRemaining(1) > 0; i++ {
		if _, err := s.activate(fmt.Sprintf("one%02d@x.com", i), "short-domain-1"); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	if got := s.shortDomainRemaining(1); got != 0 {
		t.Fatalf("1-character tier not full: %d left", got)
	}
}

func TestShortDomainSoldOutStopsSelling(t *testing.T) {
	s := newBillingTestServer(t)
	s.auth.sessionSecret = "t"
	shortDomainFill(t, s)

	// Card/crypto checkout is refused before any money moves (the buyer is
	// signed in, so the login gate is not what stops it).
	if _, err := s.accounts.Create("late@x.com", "free"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/billing/checkout",
		strings.NewReader(`{"tier":"short-domain-1","provider":"crypto"}`))
	r.AddCookie(s.sessionCookie("late@x.com"))
	rec := httptest.NewRecorder()
	s.handleBillingCheckout(rec, r)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "sold out") {
		t.Fatalf("sold-out checkout: %d %s", rec.Code, rec.Body.String())
	}
	// The payment webhook (what a late provider retry delivers) fails, so the
	// provider retries later, and leaves no half-created account behind.
	if _, err := s.activate("later@x.com", "short-domain-1"); !errors.Is(err, errShortDomainSoldOut) {
		t.Fatalf("sold-out activation: %v", err)
	}
	if _, ok := s.accounts.LookupEmail("later@x.com"); ok {
		t.Fatal("a sold-out purchase created an account")
	}
	// A refund frees one unit; the same purchase then goes through.
	s.revokeShortDomainEntitlement("one00@x.com", "")
	if got := s.shortDomainRemaining(1); got != 1 {
		t.Fatalf("refund did not free a unit: %d left", got)
	}
	if _, err := s.activate("later@x.com", "short-domain-1"); err != nil {
		t.Fatalf("purchase after a release: %v", err)
	}
	// A second unit is sold out like anyone else's: the reservation an
	// account already holds is its first name to pick, not a credit for
	// another.
	if _, err := s.activate("one01@x.com", "short-domain-1"); !errors.Is(err, errShortDomainSoldOut) {
		t.Fatalf("re-purchase at zero stock with own reservation: %v", err)
	}
	if got := s.shortDomainRemaining(1); got != 0 {
		t.Fatalf("a refused purchase must not consume stock: %d left", got)
	}
}

// The last one-character name, bought by several accounts at once.
func TestShortDomainLastUnitGoesToOneBuyer(t *testing.T) {
	s := newBillingTestServer(t)
	for i := 0; i < shortDomainSellable(1)-1; i++ {
		if _, err := s.activate(fmt.Sprintf("one%02d@x.com", i), "short-domain-1"); err != nil {
			t.Fatal(err)
		}
	}
	const buyers = 8
	errs := make([]error, buyers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < buyers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = s.activate(fmt.Sprintf("race%02d@x.com", i), "short-domain-1")
		}(i)
	}
	close(start)
	wg.Wait()
	won := 0
	for i, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, errShortDomainSoldOut):
		default:
			t.Fatalf("buyer %d: %v", i, err)
		}
	}
	if won != 1 || s.shortDomainRemaining(1) != 0 {
		t.Fatalf("last unit sold %d times, %d left", won, s.shortDomainRemaining(1))
	}
}

// Sold out at Apple: the notification is answered 5xx (Apple retries) and
// the app's /verify gets a 409 - neither consumes the transaction, so the
// purchase is applied by the next delivery once a name is released.
func TestAppleConsumableSoldOutIsNotConsumed(t *testing.T) {
	s, ca := appleTestServer(t)
	shortDomainFill(t, s)
	cp := appleTestAccount(t, s, "app@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	tx := appleTransaction{TransactionID: "c-sold", OriginalTransactionID: "c-sold", BundleID: appleTestBundle,
		ProductID: appleTestShort, ProductType: "Consumable", AppAccountToken: appleTestAppToken, Environment: "Production"}

	if w := postApple(t, s, ca.notify(t, "ONE_TIME_CHARGE", "n-sold", tx)); w.Code != http.StatusInternalServerError {
		t.Fatalf("sold-out webhook must ask Apple to retry: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if len(got.ShortDomains) != 0 || len(got.AppStore.Consumed) != 0 {
		t.Fatalf("sold-out purchase was applied or consumed: %+v %+v", got.ShortDomains, got.AppStore)
	}

	call := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/billing/apple/verify",
			strings.NewReader(`{"signedTransaction":`+jsonStr(ca.jws(t, tx, "ES256"))+`}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+cp.APIKey)
		w := httptest.NewRecorder()
		s.handleAppleVerify(w, r)
		return w
	}
	if w := call(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "short_domain_sold_out") {
		t.Fatalf("sold-out verify: %d %s", w.Code, w.Body.String())
	}
	if got = accountOf(t, s, cp.Email); len(got.ShortDomains) != 0 || len(got.AppStore.Consumed) != 0 {
		t.Fatalf("sold-out verify consumed the purchase: %+v %+v", got.ShortDomains, got.AppStore)
	}

	// A name is released: the app's next sync re-sends the transaction.
	s.revokeShortDomainEntitlement("one00@x.com", "")
	if w := call(); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"active"`) {
		t.Fatalf("verify after a release: %d %s", w.Code, w.Body.String())
	}
	got = accountOf(t, s, cp.Email)
	if len(got.ShortDomains) == 0 || got.ShortDomains[0].Len != 1 || len(got.AppStore.Consumed) != 1 {
		t.Fatalf("purchase not applied once: %+v %+v", got.ShortDomains, got.AppStore)
	}
}

// The expiry reaper still releases the name together with the entitlement,
// which puts the unit back in stock.
func TestShortDomainNameReleasedAtExpiry(t *testing.T) {
	s := newBillingTestServer(t)
	key, err := s.activate("named@x.com", "short-domain-3")
	if err != nil {
		t.Fatal(err)
	}
	if w := apiMeReq(t, s, key, http.MethodPost, "/api/me/domain", `{"domain":"dev"}`); w.Code != http.StatusOK {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	if got := s.shortDomainRemaining(3); got != shortDomainSellable(3)-1 {
		t.Fatalf("stock with one registered name: %d left", got)
	}
	s.accounts.Mutate("named@x.com", func(a *Account) {
		if len(a.ShortDomains) == 0 {
			t.Fatal("no record")
		}
		a.ShortDomains[0].ExpiresAt = time.Now().Add(-time.Minute)
	})
	s.reapExpiredShortDomains(time.Now())
	if got := accountOf(t, s, "named@x.com"); len(got.ShortDomains) != 0 || len(got.Domains) != 0 {
		t.Fatalf("expired purchase kept its name: %+v %v", got.ShortDomains, got.Domains)
	}
	if got := s.shortDomainRemaining(3); got != shortDomainSellable(3) {
		t.Fatalf("stock not restored after expiry: %d left", got)
	}
}
