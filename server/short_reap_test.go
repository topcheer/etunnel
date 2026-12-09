package server

// #95: an expired short-domain record is reclaimed by the tier reaper
// together with the name it covered; longer tier-quota domains survive,
// and so does everything another record - or a renewal still being paid -
// still binds.

import (
	"testing"
	"time"
)

func TestReapExpiredShortDomains(t *testing.T) {
	s := newBillingTestServer(t)
	now := time.Now()

	// An expired record: its short name goes, the regular custom domain stays.
	if _, err := s.activate("a@x.com", "starter"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.activate("b@x.com", "starter"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.activate("c@x.com", "free"); err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate("a@x.com", func(a *Account) {
		a.Tier = "free"
		a.Domains = []string{"abc", "zz", "myapp"}
		a.ShortDomains = []ShortDomain{{Len: 3, ExpiresAt: now.Add(-time.Hour), Name: "abc"}}
	})
	// A live record must be untouched.
	s.accounts.Mutate("b@x.com", func(a *Account) {
		a.Tier = "free"
		a.Domains = []string{"xy"}
		a.ShortDomains = []ShortDomain{{Len: 2, ExpiresAt: now.Add(time.Hour), Name: "xy"}}
	})
	// A Free account whose record is past its expiry but whose owner is
	// still paying a renewal: kept until that intent lapses. A released
	// record past its expiry is dropped like any other.
	s.accounts.Mutate("c@x.com", func(a *Account) {
		a.ShortDomains = []ShortDomain{
			{Len: 3, ExpiresAt: now.Add(-time.Minute), Name: "old", Released: true},
			{Len: 1, ExpiresAt: now.Add(-time.Minute), Name: "k", RenewUntil: now.Add(time.Hour)},
		}
	})

	s.reapExpiredTiers(now)

	a, _ := s.accounts.LookupEmail("a@x.com")
	if len(a.ShortDomains) != 0 {
		t.Fatal("expired record not reclaimed")
	}
	if containsStr(a.Domains, "abc") {
		t.Fatalf("expired short name still registered: %v", a.Domains)
	}
	// A short name no record ever covered has no expiry to enforce.
	if !containsStr(a.Domains, "zz") || !containsStr(a.Domains, "myapp") {
		t.Fatalf("names without an expired record must survive: %v", a.Domains)
	}

	b, _ := s.accounts.LookupEmail("b@x.com")
	if len(b.ShortDomains) != 1 || !containsStr(b.Domains, "xy") {
		t.Fatal("live record was touched")
	}

	c, _ := s.accounts.LookupEmail("c@x.com")
	if len(c.ShortDomains) != 1 || c.ShortDomains[0].Name != "k" {
		t.Fatalf("a record held only by a pending renewal must stay until it lapses: %+v", c.ShortDomains)
	}
	// The intent lapses: the next pass drops the record with its name.
	s.accounts.Mutate("c@x.com", func(a *Account) { a.ShortDomains[0].RenewUntil = time.Time{} })
	s.reapExpiredShortDomains(now)
	if c, _ = s.accounts.LookupEmail("c@x.com"); len(c.ShortDomains) != 0 {
		t.Fatalf("record outlived its lapsed renewal: %+v", c.ShortDomains)
	}
	// The buyer was a paying customer: never swept like an anonymous free
	// account once the purchase ran out.
	if c.Tier != "free" || c.LapsedAt.IsZero() {
		t.Fatalf("a lapsed short-domain buyer must count as ever paid: tier %q lapsedAt %v", c.Tier, c.LapsedAt)
	}
}
