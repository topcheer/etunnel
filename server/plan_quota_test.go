package server

import (
	"net/http"
	"testing"
	"time"
)

// A sold short name is paid for by its unit: it takes none of the plan's own
// custom domains, in use, removed or restored.
func TestSoldShortNameLeavesPlanQuota(t *testing.T) {
	s := newBillingTestServer(t)
	key, err := s.activate("quota@x.com", "short-domain-2") // a free account's own purchase
	if err != nil {
		t.Fatal(err)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "ab"); w.Code != http.StatusOK {
		t.Fatalf("add the bought name: %d %s", w.Code, w.Body.String())
	}
	// The plan's one name is still there to take...
	if w := apiDomain(t, s, key, http.MethodPost, "plan-name"); w.Code != http.StatusOK {
		t.Fatalf("the bought name must not use the plan quota: %d %s", w.Code, w.Body.String())
	}
	// ...and nothing beyond it.
	if w := apiDomain(t, s, key, http.MethodPost, "third-name"); w.Code != http.StatusForbidden {
		t.Fatalf("over the plan quota: %d %s", w.Code, w.Body.String())
	}
	plan := func() int {
		t.Helper()
		a := accountOf(t, s, "quota@x.com")
		return a.planDomainCount(time.Now())
	}
	if got := plan(); got != 1 {
		t.Fatalf("one name is the plan's: %d", got)
	}
	// What the app reads: both names, one short record.
	me := apiMe(t, s, key)
	if len(listField(me, "domains")) != 2 || len(listField(me, "shortDomains")) != 1 {
		t.Fatalf("/api/me: %s", me)
	}
	// Removed, the name is still the purchase's.
	if w := apiDomain(t, s, key, http.MethodDelete, "ab"); w.Code != http.StatusOK || decodeJSON(t, w)["reservedUntil"] == nil {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	if got := plan(); got != 1 {
		t.Fatalf("a removed bought name must not return to the plan quota: %d", got)
	}
	if w := apiDomain(t, s, key, http.MethodPost, "another"); w.Code != http.StatusForbidden {
		t.Fatalf("over the plan quota: %d %s", w.Code, w.Body.String())
	}
	// Back in use, nothing changes either.
	if w := apiDomain(t, s, key, http.MethodPost, "ab"); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if got := plan(); got != 1 {
		t.Fatalf("a restored bought name must not use the plan quota: %d", got)
	}
	// When the purchase expires the reaper takes its name with it: the
	// plan's own name is what remains, and it is the plan's.
	s.accounts.Mutate("quota@x.com", func(a *Account) { a.ShortDomains[0].ExpiresAt = time.Now().Add(-time.Minute) })
	s.reapExpiredShortDomains(time.Now())
	if got := accountOf(t, s, "quota@x.com"); len(got.ShortDomains) != 0 || len(got.Domains) != 1 || got.Domains[0] != "plan-name" {
		t.Fatalf("after the expiry: %+v %v", got.ShortDomains, got.Domains)
	}
	if got := plan(); got != 1 {
		t.Fatalf("after the expiry: %d", got)
	}
}
