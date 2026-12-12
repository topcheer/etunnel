package server

// Lifecycle of a fixed subdomain (4-63 characters, the partner target
// custom-domain of docs/partner-burrow.md). It is sold like a premium short
// one - one purchase, one name, one period, renewable, revoked by a refund -
// with two differences: no stock (long names are not scarce) and the name
// is not one of the plan's own custom domains.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFixedDomainLifecycle(t *testing.T) {
	s, ca := partnerTestServer(t)
	const subject = "fixed-owner"
	link := partnerLink(t, s, subject)
	key, email := link["apiKey"].(string), link["email"].(string)
	availability := func(name string) map[string]any {
		t.Helper()
		w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/availability?name="+name, "")
		if w.Code != http.StatusOK {
			t.Fatalf("availability %s: %d %s", name, w.Code, w.Body.String())
		}
		return decodeJSON(t, w)
	}
	buy := func(id string) map[string]any {
		t.Helper()
		w := partnerBuy(t, s, ca, subject, fixedTransaction(id, partnerTestFixed))
		if w.Code != http.StatusOK {
			t.Fatalf("buy %s: %d %s", id, w.Code, w.Body.String())
		}
		return decodeJSON(t, w)
	}

	// Before the purchase the name is free and is bought by the fixed target.
	if got := availability("myapp"); got["available"] != true || got["target"] != customDomainTarget {
		t.Fatalf("availability before the purchase: %v", got)
	}

	// 1. The purchase is an unpicked unit, listed apart from short records.
	resp := buy("f-1")
	expires, err := time.Parse(time.RFC3339, resp["expiresAt"].(string))
	if resp["entitlement"] != customDomainTarget || resp["status"] != "active" || err != nil {
		t.Fatalf("verify answer: %v (%v)", resp, err)
	}
	if d := time.Until(expires); d < subscriptionPeriod-time.Minute || d > subscriptionPeriod+time.Minute {
		t.Fatalf("one purchase is one period (%v from now)", d)
	}
	me := apiMe(t, s, key)
	custom, short := listField(me, "customDomains"), listField(me, "shortDomains")
	if len(custom) != 1 || len(short) != 0 {
		t.Fatalf("an unpicked fixed unit must be listed under customDomains only: %s", me)
	}
	unpicked := custom[0].(map[string]any)
	if _, has := unpicked["name"]; has {
		t.Fatalf("the unit has no name yet: %v", unpicked)
	}
	if _, has := unpicked["len"]; has {
		t.Fatalf("a fixed record carries no length: %v", unpicked)
	}
	if got := accountOf(t, s, email); containsStr(got.Domains, "myapp") || len(got.ShortDomains) != 1 || !got.ShortDomains[0].Custom {
		t.Fatalf("the purchase must be a record and no name: %+v %+v", got.Domains, got.ShortDomains)
	}

	// 2. The owner picks the name with the account's key - the endpoint every
	// domain uses. A fixed unit does not serve a short name.
	if w := apiDomain(t, s, key, http.MethodPost, "abc"); w.Code != http.StatusPaymentRequired {
		t.Fatalf("a short name needs its own purchase: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, key, http.MethodPost, "bad_name"); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed name: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, key, http.MethodPost, "myapp"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	rec := fixedRecord(t, s, email)
	if rec.Name != "myapp" || rec.Len != 0 || rec.Released || len(rec.Receipts) != 1 || rec.Receipts[0] != "f-1" {
		t.Fatalf("bound record: %+v", rec)
	}
	if got := availability("myapp"); got["reason"] != "taken" || got["available"] != false {
		t.Fatalf("a registered name is taken: %v", got)
	}
	if v := listField(apiMe(t, s, key), "customDomains")[0].(map[string]any); v["name"] != "myapp" {
		t.Fatalf("bound unit in /api/me: %v", v)
	}

	// 3. The bought name is not one of the plan's: the free plan's own name
	// is still there to take, and nothing beyond it.
	if w := apiDomain(t, s, key, http.MethodPost, "planname"); w.Code != http.StatusOK {
		t.Fatalf("the plan's own name: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, key, http.MethodPost, "third-name"); w.Code != http.StatusForbidden {
		t.Fatalf("over the plan quota: %d %s", w.Code, w.Body.String())
	}

	// 4. Removing the name keeps it reserved for its owner until the expiry.
	w := apiDomain(t, s, key, http.MethodDelete, "myapp")
	until := decodeJSON(t, w)["reservedUntil"]
	if w.Code != http.StatusOK || until == nil || until != rec.ExpiresAt.UTC().Format(time.RFC3339) {
		t.Fatalf("remove a bought name: %d %s", w.Code, w.Body.String())
	}
	if got := availability("myapp"); got["reason"] != "reserved" || got["available"] != false {
		t.Fatalf("a removed bought name stays reserved: %v", got)
	}
	// A plan name has no record to keep.
	if w := apiDomain(t, s, key, http.MethodDelete, "planname"); w.Code != http.StatusOK || decodeJSON(t, w)["reservedUntil"] != nil {
		t.Fatalf("remove a plan name: %d %s", w.Code, w.Body.String())
	}
	// Nobody else may take the reserved name; the owner gets it back.
	other := appleTestAccount(t, s, "other@t.test")
	if w := apiDomain(t, s, other.APIKey, http.MethodPost, "myapp"); w.Code != http.StatusConflict {
		t.Fatalf("a reserved name is nobody else's: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, key, http.MethodPost, "myapp"); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if rec := fixedRecord(t, s, email); rec.Released || len(accountOf(t, s, email).ShortDomains) != 1 {
		t.Fatalf("restore must reuse the record: %+v", rec)
	}

	// 5. Renewal: only inside the window, armed on the server, then paid.
	w = apiRenew(t, s, key, http.MethodPost, "myapp")
	if w.Code != http.StatusConflict || decodeJSON(t, w)["code"] != "short_domain_renew_early" {
		t.Fatalf("the window is shut: %d %s", w.Code, w.Body.String())
	}
	old := time.Now().Add(48 * time.Hour)
	fixedExpiry(t, s, email, old)
	w = apiRenew(t, s, key, http.MethodPost, "myapp")
	if w.Code != http.StatusOK || decodeJSON(t, w)["product"] != customDomainTarget {
		t.Fatalf("renewal intent: %d %s", w.Code, w.Body.String())
	}
	if !fixedRecord(t, s, email).RenewUntil.After(time.Now()) {
		t.Fatal("the renewal intent was not recorded")
	}
	buy("f-2")
	rec = fixedRecord(t, s, email)
	if len(accountOf(t, s, email).ShortDomains) != 1 {
		t.Fatal("a renewal must extend the record, not add one")
	}
	if d := rec.ExpiresAt.Sub(old); d != subscriptionPeriod {
		t.Fatalf("a renewal is one period from the old expiry: %v", d)
	}
	if len(rec.Receipts) != 2 || rec.Receipts[0] != "f-1" || rec.Receipts[1] != "f-2" || !rec.RenewUntil.IsZero() {
		t.Fatalf("receipts after the renewal: %+v", rec)
	}

	// 6. Expiry drops the record and releases the name; plan names stay.
	fixedExpiry(t, s, email, time.Now().Add(-time.Minute))
	s.reapExpiredShortDomains(time.Now())
	got := accountOf(t, s, email)
	if len(got.ShortDomains) != 0 || containsStr(got.Domains, "myapp") {
		t.Fatalf("the reaper must drop record and name: %+v %+v", got.ShortDomains, got.Domains)
	}
	if got := availability("myapp"); got["available"] != true {
		t.Fatalf("an expired name is free: %v", got)
	}
	if w := apiRenew(t, s, key, http.MethodPost, "myapp"); w.Code != http.StatusNotFound {
		t.Fatalf("an expired record does not renew: %d", w.Code)
	}

	// 7. A refund revokes the unit at once, with its name.
	buy("f-3")
	if w := apiDomain(t, s, key, http.MethodPost, "second"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	tx := fixedTransaction("f-3", partnerTestFixed)
	w = partnerNotify(t, s, subject, ca.notify(t, "REFUND", "fx-refund", tx))
	if body := decodeJSON(t, w); w.Code != http.StatusOK || body["status"] != "revoked" {
		t.Fatalf("refund: %d %s", w.Code, w.Body.String())
	}
	got = accountOf(t, s, email)
	if len(got.ShortDomains) != 0 || containsStr(got.Domains, "second") || len(got.Domains) != 0 {
		t.Fatalf("the refund must release record and name: %+v %+v", got.ShortDomains, got.Domains)
	}

	// 8. A purchase after everything ran out is a new unit again.
	buy("f-4")
	if rec := fixedRecord(t, s, email); rec.Name != "" || len(rec.Receipts) != 1 || rec.Receipts[0] != "f-4" {
		t.Fatalf("a fresh purchase is a fresh unit: %+v", rec)
	}
	// Replaying a transaction applies it once.
	if w := partnerBuy(t, s, ca, subject, fixedTransaction("f-4", partnerTestFixed)); w.Code != http.StatusOK {
		t.Fatalf("replay: %d %s", w.Code, w.Body.String())
	}
	if got := accountOf(t, s, email); len(got.ShortDomains) != 1 {
		t.Fatalf("a replayed purchase granted a second unit: %+v", got.ShortDomains)
	}
}

// A fixed unit is never short stock, and a short one is unaffected by it.
func TestFixedDomainNeverTouchesShortStock(t *testing.T) {
	s, ca := partnerTestServer(t)
	link := partnerLink(t, s, "stock-sub")
	if w := partnerBuy(t, s, ca, "stock-sub", fixedTransaction("st-1", partnerTestFixed)); w.Code != http.StatusOK {
		t.Fatalf("buy fixed: %d %s", w.Code, w.Body.String())
	}
	if w := apiDomain(t, s, link["apiKey"].(string), http.MethodPost, "not-short"); w.Code != http.StatusOK {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	if taken := s.accounts.ShortStock(time.Now()); len(taken) != 0 {
		t.Fatalf("a fixed unit and its name are not short stock: %v", taken)
	}
	if w := partnerBuy(t, s, ca, "stock-sub", fixedTransaction("st-2", partnerTestShort)); w.Code != http.StatusOK {
		t.Fatalf("buy short: %d %s", w.Code, w.Body.String())
	}
	if taken := s.accounts.ShortStock(time.Now()); len(taken) != 1 || taken[3] != 1 {
		t.Fatalf("the short unit is stock: %v", taken)
	}
	// A short unit serves no long name: the plan quota is what is left.
	me := apiMe(t, s, link["apiKey"].(string))
	if len(listField(me, "customDomains")) != 1 || len(listField(me, "shortDomains")) != 1 {
		t.Fatalf("one unit of each kind: %s", me)
	}
}

// One purchase, one name: concurrent registrations spend one unit once.
func TestFixedDomainOnePurchaseOneName(t *testing.T) {
	s, ca := partnerTestServer(t)
	link := partnerLink(t, s, "race-sub")
	key := link["apiKey"].(string)
	// The plan's own name is taken first, so only the unit can admit a name.
	if w := apiDomain(t, s, key, http.MethodPost, "plan-name"); w.Code != http.StatusOK {
		t.Fatalf("plan name: %d %s", w.Code, w.Body.String())
	}
	if w := partnerBuy(t, s, ca, "race-sub", fixedTransaction("race-1", partnerTestFixed)); w.Code != http.StatusOK {
		t.Fatalf("buy: %d %s", w.Code, w.Body.String())
	}
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = apiDomain(t, s, key, http.MethodPost, "name-"+string(rune('a'+i))).Code
		}(i)
	}
	wg.Wait()
	winners := map[string]bool{}
	for i, code := range codes {
		if code == http.StatusOK {
			winners["name-"+string(rune('a'+i))] = true
		} else if code != http.StatusForbidden {
			t.Fatalf("name %d: %d", i, code)
		}
	}
	recs := accountOf(t, s, link["email"].(string)).ShortDomains
	if len(winners) != 1 || len(recs) != 1 || !recs[0].Custom || !winners[recs[0].Name] {
		t.Fatalf("one purchase must admit one name: codes %v records %+v", codes, recs)
	}
}

// The record model keeps the two kinds apart.
func TestFixedDomainRecordsKeepTheKindsApart(t *testing.T) {
	now := time.Now()
	a := &Account{}
	if g, exp := a.grantShortDomain(3, "s-1", now, 5); g != shortGrantUnit || !exp.Equal(now.Add(subscriptionPeriod)) {
		t.Fatalf("short grant: %v %v", g, exp)
	}
	if g, exp := a.grantCustomDomain("f-1", now); g != shortGrantUnit || !exp.Equal(now.Add(subscriptionPeriod)) {
		t.Fatalf("fixed grant: %v %v", g, exp)
	}
	if len(a.ShortDomains) != 2 || a.ShortDomains[1].Len != 0 || !a.ShortDomains[1].Custom || a.ShortDomains[0].Custom {
		t.Fatalf("records: %+v", a.ShortDomains)
	}
	// A short unit is for one length, a fixed unit for any long name.
	for dom, want := range map[string]int{"abc": 0, "abcd": 1, strings.Repeat("z", 63): 1, "ab": -1, "a": -1} {
		if got := a.shortDomainSlot(dom, now); got != want {
			t.Fatalf("slot for %q (len %d): %d, want %d", dom, len(dom), got, want)
		}
	}
	a.claimShortDomain("abcd", 1)
	a.claimShortDomain("abc", 0)
	if got := a.shortDomainSlot("abcde", now); got != -1 {
		t.Fatalf("a spent unit covers no second name: %d", got)
	}
	// A held name - in use or released - is nobody else's.
	if !a.holdsShortDomain("abcd", now) || a.holdsShortDomain("abcde", now) {
		t.Fatal("holds")
	}
	// Removed, the name stays with its record and can be restored.
	a.Domains = []string{"abc", "abcd"}
	if _, kept := a.releaseShortDomain("abcd", now); !kept {
		t.Fatal("a bought name is kept for its owner")
	}
	if got := a.shortDomainSlot("abcd", now); got != 1 {
		t.Fatalf("restore slot: %d", got)
	}
	if _, kept := a.releaseShortDomain("not-bought", now); kept {
		t.Fatal("a name without a record has nothing to keep")
	}

	// Stock counts short units only.
	taken := shortStockTaken(map[string]*Account{"x": a}, now)
	if len(taken) != 1 || taken[3] != 1 {
		t.Fatalf("stock: %v", taken)
	}
	// Views: short ones as before, fixed ones apart, with no length.
	if v := shortDomainViews(*a, now); len(v) != 1 || v[0].Len != 3 || v[0].Name != "abc" {
		t.Fatalf("short views: %+v", v)
	}
	raw, err := json.Marshal(customDomainViews(*a, now))
	if err != nil {
		t.Fatal(err)
	}
	if v := customDomainViews(*a, now); len(v) != 1 || v[0].Name != "abcd" || !v[0].Released {
		t.Fatalf("fixed views: %+v", v)
	}
	if strings.Contains(string(raw), `"len"`) {
		t.Fatalf("a fixed view has no length: %s", raw)
	}
	// The legacy single field is fed by short records only.
	if l := a.legacyShortDomain(); l == nil || l.Name != "abc" {
		t.Fatalf("legacy: %+v", l)
	}
	// The flag survives the stored form.
	stored, err := json.Marshal(a.ShortDomains)
	if err != nil {
		t.Fatal(err)
	}
	var back []ShortDomain
	if err := json.Unmarshal(stored, &back); err != nil || !back[1].Custom || back[0].Custom {
		t.Fatalf("round trip: %v %v", back, err)
	}
	// The plan quota pays for a name only while no purchase holds it. Both
	// names here are paid for by their unit - abc by a short one, abcd by a
	// fixed one, in use or released - so none of them counts.
	a.ShortDomains[1].Released = false
	if a.planDomainCount(now) != 0 {
		t.Fatalf("both names are paid for by their purchases: %d", a.planDomainCount(now))
	}
	a.ShortDomains[1].ExpiresAt = now.Add(-time.Hour)
	if a.planDomainCount(now) != 1 || a.shortDomainSlot("abcd", now) != -1 {
		t.Fatalf("an expired fixed record covers nothing: %d", a.planDomainCount(now))
	}
	a.ShortDomains[0].ExpiresAt = now.Add(-time.Hour)
	if a.planDomainCount(now) != 2 {
		t.Fatalf("an expired short record covers nothing: %d", a.planDomainCount(now))
	}
}

// A renewal extends the record whose renewal the owner started, and only
// that one; any other purchase is a new unit.
func TestFixedDomainRenewalExtendsOnlyAnArmedRecord(t *testing.T) {
	now := time.Now()
	a := &Account{}
	a.grantCustomDomain("r-1", now)
	a.grantCustomDomain("r-2", now)
	a.claimShortDomain("first", 0)
	a.claimShortDomain("second", 1)
	a.Domains = []string{"first", "second"}
	if err := a.markShortDomainRenew("second", now, time.Hour); !errors.Is(err, errShortDomainRenewEarly) {
		t.Fatalf("the window is shut on a fresh record: %v", err)
	}
	old := now.Add(24 * time.Hour)
	a.ShortDomains[1].ExpiresAt = old
	if err := a.markShortDomainRenew("second", now, time.Hour); err != nil {
		t.Fatal(err)
	}
	g, exp := a.grantCustomDomain("r-3", now)
	if g != shortGrantRenewal || len(a.ShortDomains) != 2 || !exp.Equal(old.Add(subscriptionPeriod)) {
		t.Fatalf("renewal: %v %d %v", g, len(a.ShortDomains), exp)
	}
	if r := a.ShortDomains[1].Receipts; len(r) != 2 || r[0] != "r-2" || r[1] != "r-3" {
		t.Fatalf("the renewal paid for the armed record: %v", r)
	}
	if r := a.ShortDomains[0].Receipts; len(r) != 1 || r[0] != "r-1" {
		t.Fatalf("the other record is untouched: %v", r)
	}
	// Nothing armed: the next purchase is a new unit.
	if g, _ = a.grantCustomDomain("r-4", now); g != shortGrantUnit || len(a.ShortDomains) != 3 {
		t.Fatalf("unarmed purchase: %v %d", g, len(a.ShortDomains))
	}
	// A removed name goes back in use when its renewal is paid.
	a.ShortDomains[1].ExpiresAt = now.Add(time.Hour)
	if _, kept := a.releaseShortDomain("second", now); !kept {
		t.Fatal("release")
	}
	if err := a.markShortDomainRenew("second", now, time.Hour); err != nil {
		t.Fatal(err)
	}
	a.grantCustomDomain("r-5", now)
	if r := a.ShortDomains[1]; r.Released || !containsStr(a.Domains, "second") {
		t.Fatalf("a paid renewal restores the name: %+v %+v", r, a.Domains)
	}
}
