package server

// Live test against a real Postgres; skipped when ET_PG_TEST_DSN is unset.
// The same warning as account_pg_live_test.go applies: it writes and drops
// rows, so the DSN must point at a throwaway database.

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// The partner integration (docs/partner-burrow.md) adds two things a row
// must carry: the origin of an account (Account.Source - what lets a partner
// delete the accounts it made and never one made in etunnel) and the flag
// that tells a fixed-subdomain purchase from a short one (ShortDomain.Custom).
//
// The Postgres store re-reads every row on each poll. A field lost on the way
// out or on the way back is lost within seconds: a Burrow-made account would
// lose its origin and become undeletable, and a paid fixed subdomain would
// come back as a 0-character short unit that covers no name.
func TestPgPartnerOriginAndFixedDomainRoundTrip(t *testing.T) {
	dsn := os.Getenv("ET_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("ET_PG_TEST_DSN not set")
	}
	s, err := newPgAccountStore(dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	ctx := context.Background()
	t.Cleanup(func() {
		s.pool.Exec(ctx, `DELETE FROM accounts WHERE email LIKE 'pgpartner-%'`)
		s.Close()
	})
	s.pool.Exec(ctx, `DELETE FROM accounts WHERE email LIKE 'pgpartner-%'`)

	// An account a partner made, holding one purchase of each kind.
	if _, err := s.Create("pgpartner-a@x.com", "free"); err != nil {
		t.Fatalf("create: %v", err)
	}
	exp := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Microsecond)
	if !s.Mutate("pgpartner-a@x.com", func(x *Account) {
		x.Provider, x.Subject, x.Source = "apple", "pgpartner-sub", "burrow"
		x.Domains = []string{"abc", "fixed-name"}
		x.ShortDomains = []ShortDomain{
			{Len: 3, ExpiresAt: exp, Name: "abc", Receipts: []string{"r-short"}},
			{Custom: true, ExpiresAt: exp, Name: "fixed-name", Receipts: []string{"r-fixed"}},
		}
	}) {
		t.Fatal("mutate")
	}
	load := func(st *pgAccountStore) Account {
		t.Helper()
		if err := st.loadAll(ctx); err != nil {
			t.Fatalf("loadAll: %v", err)
		}
		got, ok := st.FindByProvider("apple", "pgpartner-sub")
		if !ok {
			t.Fatal("the account is not findable by its Apple identity")
		}
		return *got
	}
	check := func(got Account) {
		t.Helper()
		if got.Source != "burrow" {
			t.Fatalf("origin not reloaded from pg: %q", got.Source)
		}
		if len(got.ShortDomains) != 2 {
			t.Fatalf("records not reloaded from pg: %+v", got.ShortDomains)
		}
		short, fixed := got.ShortDomains[0], got.ShortDomains[1]
		if short.Custom || short.Len != 3 || short.Name != "abc" || len(short.Receipts) != 1 || short.Receipts[0] != "r-short" {
			t.Fatalf("short record changed: %+v", short)
		}
		if !fixed.Custom || fixed.Len != 0 || fixed.Name != "fixed-name" || !fixed.ExpiresAt.Equal(exp) || len(fixed.Receipts) != 1 || fixed.Receipts[0] != "r-fixed" {
			t.Fatalf("fixed record changed: %+v", fixed)
		}
	}
	check(load(s))

	// A restart reads the same state.
	s2, err := newPgAccountStore(dsn)
	if err != nil {
		t.Fatalf("second store: %v", err)
	}
	defer s2.Close()
	check(load(s2))

	// The legacy mirror carries the short record only: an older binary must
	// not read a fixed purchase as a premium short one.
	var mirror []byte
	if err := s.pool.QueryRow(ctx, `SELECT paid_short::text FROM accounts WHERE email = 'pgpartner-a@x.com'`).Scan(&mirror); err != nil {
		t.Fatalf("paid_short mirror: %v", err)
	}
	var legacy ShortDomain
	if err := json.Unmarshal(mirror, &legacy); err != nil || legacy.Len != 3 || legacy.Name != "abc" || legacy.Custom {
		t.Fatalf("legacy mirror must hold the short record: %s (%v)", mirror, err)
	}

	// An account made in etunnel has no origin: the column default is empty.
	if _, err := s.Create("pgpartner-b@x.com", "free"); err != nil {
		t.Fatalf("create etunnel account: %v", err)
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll: %v", err)
	}
	if got, _ := s.LookupEmail("pgpartner-b@x.com"); got.Source != "" {
		t.Fatalf("an etunnel-made account must have no origin: %q", got.Source)
	}
	// A cleared origin is written as cleared, not merged back.
	if !s.Mutate("pgpartner-a@x.com", func(x *Account) { x.Source = "" }) {
		t.Fatal("mutate origin")
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll: %v", err)
	}
	if got, _ := s.LookupEmail("pgpartner-a@x.com"); got.Source != "" {
		t.Fatalf("a cleared origin came back: %q", got.Source)
	}

	// The stock a fixed unit takes is nobody's: the Postgres store counts
	// it the same way as the JSON store.
	if _, err := s.Create("pgpartner-c@x.com", "free"); err != nil {
		t.Fatalf("create: %v", err)
	}
	before := s.ShortStock(time.Now())
	if found, err := s.MutateShortStock("pgpartner-c@x.com", 1, func(x *Account, _ int) bool {
		x.ShortDomains = append(x.ShortDomains, ShortDomain{Custom: true, ExpiresAt: exp})
		return true
	}); !found || err != nil {
		t.Fatalf("MutateShortStock: found=%v err=%v", found, err)
	}
	if after := s.ShortStock(time.Now()); len(after) != len(before) {
		t.Fatalf("a fixed unit changed the short stock: %v -> %v", before, after)
	}

	// A short name the service keeps is nobody's stock: a record that holds
	// one takes no unit, and the gate under the lock leaves it out.
	if !s.Mutate("pgpartner-c@x.com", func(x *Account) {
		x.ShortDomains = append(x.ShortDomains, ShortDomain{Len: 3, ExpiresAt: exp, Name: "www", Receipts: []string{"r-kept"}})
	}) {
		t.Fatal("mutate kept name")
	}
	if after := s.ShortStock(time.Now()); after[3] != before[3] {
		t.Fatalf("a kept name took a unit of stock: %v -> %v", before, after)
	}
	inLock := -1
	if found, err := s.MutateShortStock("pgpartner-c@x.com", 1, func(_ *Account, remaining int) bool {
		inLock = remaining
		return false
	}); !found || err != nil {
		t.Fatalf("gate: found=%v err=%v", found, err)
	}
	if want := shortDomainSellable(1) - s.ShortStock(time.Now())[1]; inLock != want || inLock == shortDomainSupply(1) {
		t.Fatalf("the Postgres gate sees %d free one-character names, want %d (the kept one left out)", inLock, want)
	}
}
