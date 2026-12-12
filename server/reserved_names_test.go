package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Which names the service keeps, and which it leaves to everybody.
func TestReservedSubdomainRules(t *testing.T) {
	kept := []string{
		"www", "api", "admin", "login", "billing", "support", "mail", "ns", "t",
		// A trailing run of digits does not free a name.
		"www2", "api3", "login2024", "t9", "ns0", "ns99",
		// A brand of this developer, whole or as a hyphen-separated part.
		"etunnel", "etun", "ggcode", "burrow", "topcheer", "easytunnel", "ggcode2",
		"etunnel-cli", "my-burrow-app", "shop-ggcode", "topcheer3-dev",
	}
	for _, name := range kept {
		if !validSubdomain(name) || !reservedSubdomain(name) {
			t.Errorf("%s must be kept", name)
		}
	}
	free := []string{
		"myapp", "my-app", "my-api", "apiary", "blogs", "weblog", "mailer", "www-dev",
		// What developers name their tunnels.
		"dev", "test", "demo", "staging", "localhost", "todo-api", "auth-demo", "my-login",
		// Brands are whole words: these only sound like them.
		"etunes", "burrows", "ggcodex", "tunnelx",
	}
	for _, name := range free {
		if !validSubdomain(name) || reservedSubdomain(name) {
			t.Errorf("%s must stay free", name)
		}
	}
}

// The list itself: every entry is a name the rules accept, lowercase and
// digit-free (the digits rule adds the numbered forms), and not also a brand
// - the two are kept apart so a brand can be recognised inside a longer name.
func TestReservedListIsClean(t *testing.T) {
	for name := range reservedSubdomains {
		if !validSubdomain(name) || name != strings.ToLower(name) || strings.Trim(name, "0123456789") != name {
			t.Errorf("bad entry %q", name)
		}
		if reservedBrands[name] {
			t.Errorf("%q is both a name and a brand", name)
		}
	}
	for brand := range reservedBrands {
		if !validSubdomain(brand) || brand != strings.ToLower(brand) || strings.Contains(brand, "-") {
			t.Errorf("bad brand %q", brand)
		}
	}
	if len(reservedSubdomains) < 50 {
		t.Fatalf("the list lost most of its names: %d left", len(reservedSubdomains))
	}
}

// reservedShortNamesOf is exactly the set of kept names of each short length:
// every valid name is walked and asked.
func TestReservedShortNamesAreComplete(t *testing.T) {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789-"
	kept := 0
	var walk func(string, int)
	walk = func(prefix string, n int) {
		if len(prefix) == n {
			if validSubdomain(prefix) && reservedSubdomain(prefix) {
				kept++
				if _, ok := reservedShortNamesOf[n][prefix]; !ok {
					t.Errorf("%s is kept but not listed for length %d", prefix, n)
				}
			}
			return
		}
		for _, c := range chars {
			walk(prefix+string(c), n)
		}
	}
	for n := 1; n <= 3; n++ {
		kept = 0
		walk("", n)
		if kept != len(reservedShortNamesOf[n]) {
			t.Errorf("length %d: %d kept names, the set lists %d", n, kept, len(reservedShortNamesOf[n]))
		}
		for name := range reservedShortNamesOf[n] {
			if len(name) != n || !validSubdomain(name) || !reservedSubdomain(name) {
				t.Errorf("length %d lists %q, which is not a kept name of that length", n, name)
			}
		}
		// What a length can sell is what it has minus what is kept.
		if shortDomainSupply(n)-len(reservedShortNamesOf[n]) != shortDomainSellable(n) {
			t.Errorf("length %d: sellable %d, supply %d, kept %d", n, shortDomainSellable(n), shortDomainSupply(n), len(reservedShortNamesOf[n]))
		}
	}
	// No unit is ever sold for a kept name: with every sellable name of a
	// length taken, the length is sold out - a kept one is not a spare.
	s := newBillingTestServer(t)
	shortDomainFill(t, s)
	if got := s.accounts.ShortStock(time.Now())[1]; got != shortDomainSellable(1) {
		t.Fatalf("the fill sold %d units; the length has %d names for sale", got, shortDomainSellable(1))
	}
	// The gate itself, asked under its own lock: both stores count from the
	// sellable names, so a kept one is never a spare unit.
	if _, err := s.accounts.Create("gate@x.com", "free"); err != nil {
		t.Fatal(err)
	}
	inLock := -1
	if found, err := s.accounts.MutateShortStock("gate@x.com", 1, func(_ *Account, remaining int) bool {
		inLock = remaining
		return false
	}); !found || err != nil {
		t.Fatalf("MutateShortStock: found=%v err=%v", found, err)
	}
	if inLock != 0 {
		t.Fatalf("the sold-out gate still sees %d free one-character name(s)", inLock)
	}
	if _, err := s.activate("late@x.com", "short-domain-1"); !errors.Is(err, errShortDomainSoldOut) {
		t.Fatalf("one more purchase with every sellable name sold: %v", err)
	}
	if got := s.shortDomainRemaining(1); got != 0 {
		t.Fatalf("a refused purchase must not consume stock: %d left", got)
	}
}

// A kept name is refused at registration, on both APIs, and before that by
// the /me page's probe. A purchase cannot be spent on one.
func TestReservedNameIsNeverRegistered(t *testing.T) {
	s, ca := partnerTestServer(t)
	s.auth.sessionSecret = "t"
	cp := appleTestAccount(t, s, "buyer@t.test")
	for _, name := range []string{"www", "API", "billing", "etunnel-cli", "t"} {
		w := apiDomain(t, s, cp.APIKey, http.MethodPost, name)
		if w.Code != http.StatusForbidden || decodeJSON(t, w)["code"] != "subdomain_reserved" {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// The portal form shares the rule.
	if w := shortDomainPost(s, "buyer@t.test", "www"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "subdomain_reserved") {
		t.Fatalf("portal add: %d %s", w.Code, w.Body.String())
	}
	if got := domainCheck(t, s, "buyer@t.test", "www"); got["ok"] != false || got["reason"] != "reserved" {
		t.Fatalf("the probe must report a kept name: %v", got)
	}
	if got := domainCheck(t, s, "buyer@t.test", "my-www"); got["ok"] != true {
		t.Fatalf("only the exact name is kept: %v", got)
	}
	if got := accountOf(t, s, "buyer@t.test"); len(got.Domains) != 0 {
		t.Fatalf("a kept name was registered: %v", got.Domains)
	}
	// The page tells a kept name apart from a taken one.
	r := httptest.NewRequest(http.MethodGet, "/me", nil)
	r.AddCookie(s.sessionCookie("buyer@t.test"))
	r.AddCookie(&http.Cookie{Name: "et_lang", Value: "en"})
	w := httptest.NewRecorder()
	s.handleMe(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "j.reason === 'reserved'") ||
		!strings.Contains(w.Body.String(), "kept by the service - choose another name") {
		t.Fatalf("/me does not know the kept answer: %d", w.Code)
	}

	// A purchase does not buy a kept name: the unit stays unpicked, and is
	// still good for a name that is for sale.
	const subject = "kept-buyer"
	link := partnerLink(t, s, subject)
	if w := partnerBuy(t, s, ca, subject, fixedTransaction("k-1", partnerTestShort)); w.Code != http.StatusOK {
		t.Fatalf("buy: %d %s", w.Code, w.Body.String())
	}
	key, email := link["apiKey"].(string), link["email"].(string)
	if w := apiDomain(t, s, key, http.MethodPost, "www"); w.Code != http.StatusForbidden {
		t.Fatalf("a purchase was spent on a kept name: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, email); rec.Name != "" || rec.Released {
		t.Fatalf("the unit must still be unpicked: %+v", rec)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "kep"); w.Code != http.StatusOK {
		t.Fatalf("the unit is still good: %d %s", w.Code, w.Body.String())
	}
}

// An account that had a kept name before it was kept keeps it, and a
// purchase that already holds one can still be restored and renewed until it
// expires.
func TestReservedNameAlreadyHeldStays(t *testing.T) {
	s, _ := partnerTestServer(t)
	s.auth.sessionSecret = "t"
	legacy := appleTestAccount(t, s, "legacy@t.test")
	s.accounts.Mutate("legacy@t.test", func(a *Account) { a.Domains = []string{"www"} })

	// The name keeps working for its holder...
	if w := apiDomain(t, s, legacy.APIKey, http.MethodPost, "www"); w.Code != http.StatusOK {
		t.Fatalf("re-add of a name the account already has: %d %s", w.Code, w.Body.String())
	}
	if got := domainCheck(t, s, "legacy@t.test", "www"); got["ok"] != true {
		t.Fatalf("the holder's own probe: %v", got)
	}
	// ...and is nobody else's: taken while it is registered, kept as soon
	// as it is not.
	other := appleTestAccount(t, s, "other@t.test")
	if w := apiDomain(t, s, other.APIKey, http.MethodPost, "www"); w.Code != http.StatusConflict {
		t.Fatalf("another account took a registered name: %d %s", w.Code, w.Body.String())
	}
	// Removed, it is gone for good: nothing was bought for it.
	if w := apiDomain(t, s, legacy.APIKey, http.MethodDelete, "www"); w.Code != http.StatusOK || decodeJSON(t, w)["reservedUntil"] != nil {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, legacy.APIKey, http.MethodPost, "www"); w.Code != http.StatusForbidden {
		t.Fatalf("a removed kept name came back: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, other.APIKey, http.MethodPost, "www"); w.Code != http.StatusForbidden {
		t.Fatalf("the name went to somebody else once it was removed: %d %s", w.Code, w.Body.String())
	}

	// A purchase that holds a kept name (bought before the list) is
	// restorable, and answers the renewal request like any record.
	buyer := appleTestAccount(t, s, "early@t.test")
	s.accounts.Mutate("early@t.test", func(a *Account) {
		a.ShortDomains = []ShortDomain{{Len: 3, Name: "www", ExpiresAt: time.Now().Add(20 * 24 * time.Hour), Released: true, Receipts: []string{"old-receipt"}}}
	})
	if w := apiRenew(t, s, buyer.APIKey, http.MethodPost, "www"); w.Code != http.StatusConflict || decodeJSON(t, w)["code"] != "short_domain_renew_early" {
		t.Fatalf("the record must still be found (the window is shut, that is all): %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, buyer.APIKey, http.MethodPost, "www"); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if rec := shortRecord(t, s, "early@t.test"); rec.Released {
		t.Fatalf("restore must put the record back in use: %+v", rec)
	}
	// Once the purchase has expired the name is nobody's.
	apiDomain(t, s, buyer.APIKey, http.MethodDelete, "www")
	s.accounts.Mutate("early@t.test", func(a *Account) { a.ShortDomains[0].ExpiresAt = time.Now().Add(-time.Minute) })
	s.reapExpiredShortDomains(time.Now())
	if w := apiDomain(t, s, buyer.APIKey, http.MethodPost, "www"); w.Code != http.StatusForbidden {
		t.Fatalf("an expired purchase left the name to its buyer: %d %s", w.Code, w.Body.String())
	}
}
