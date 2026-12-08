package server

// The Postgres account store keeps every account in memory, writes each
// change through, and replaces the maps with fresh rows on a 5s poll. On
// 2026-12-08 that combination cost a paying customer their renewal: Apple's
// DID_RENEW moved the account to Starter until the next day, a poll pass that
// read its rows during that write came back with the ended Pro row and
// swapped it in, and the next write for the same account (the "Subscription
// active" history entry) wrote the stale whole row back over the renewal. The
// hourly reaper then saw an expired account and downgraded it to Free.
//
// These tests replay that sequence without a database: upsertExec stands in
// for Postgres (recording the row each write would store), queryExec for the
// SELECT (freezing a pass between the read and the swap).

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pgRows stands in for the accounts table: every upsert stores a copy of the
// row it was handed, so a test can see which write won.
type pgRows struct {
	mu   sync.Mutex
	rows []*Account
}

func (r *pgRows) upsert(_ context.Context, a *Account) error {
	cp := *a
	r.mu.Lock()
	r.rows = append(r.rows, &cp)
	r.mu.Unlock()
	return nil
}

func (r *pgRows) last() *Account {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rows) == 0 {
		return nil
	}
	return r.rows[len(r.rows)-1]
}

func newRaceStore(a *Account, pg *pgRows) *pgAccountStore {
	return &pgAccountStore{
		byKey:      map[string]*Account{a.APIKey: a},
		byMail:     map[string]*Account{a.Email: a},
		upsertExec: pg.upsert,
	}
}

// A pass that read its rows before the renewal wrote must not swap them in,
// and the write that follows it must still carry the renewal.
func TestPGPollDropsRowsReadBeforeAFinishedWrite(t *testing.T) {
	ended := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	pg := &pgRows{}
	s := newRaceStore(&Account{APIKey: "k1", Email: "pg@x.com", Tier: "pro", ExpiresAt: ended}, pg)

	// One poll pass is in flight: its rows are the ended Pro period, read
	// before the renewal, and it has not swapped them in yet.
	rowsRead := make(chan struct{})
	release := make(chan struct{})
	s.queryExec = func(context.Context) (map[string]*Account, map[string]*Account, error) {
		stale := &Account{APIKey: "k1", Email: "pg@x.com", Tier: "pro", ExpiresAt: ended}
		close(rowsRead)
		<-release
		return map[string]*Account{"k1": stale}, map[string]*Account{"pg@x.com": stale}, nil
	}
	pass := make(chan error, 1)
	go func() { pass <- s.loadAll(context.Background()) }()
	<-rowsRead

	// Apple's DID_RENEW lands while the pass is in flight.
	if found, err := s.mutate("pg@x.com", func(a *Account) { a.Tier, a.ExpiresAt = "starter", until }); err != nil || !found {
		t.Fatalf("renewal: found=%v err=%v", found, err)
	}
	close(release)
	if err := <-pass; !errors.Is(err, errStaleAccounts) {
		t.Fatalf("in-flight pass returned %v, want errStaleAccounts: rows read before the renewal must not be swapped in", err)
	}

	// The next write for the same account - the "Subscription active" entry
	// - must build on the renewal, not on the rows the pass read.
	if found, err := s.mutate("pg@x.com", func(a *Account) {
		a.Notifications = append(a.Notifications, UserNotification{ID: "n1", Kind: "subscription"})
	}); err != nil || !found {
		t.Fatalf("history write: found=%v err=%v", found, err)
	}
	last := pg.last()
	if last.Tier != "starter" || !last.ExpiresAt.Equal(until) || len(last.Notifications) != 1 {
		t.Fatalf("lost update: last row written is %s until %s with %d notifications, want starter until %s with 1",
			last.Tier, last.ExpiresAt, len(last.Notifications), until)
	}
}

// While one write is mid-flight (its change applied, Postgres not yet
// updated) a second writer for the account must wait: given the object as it
// was before the first change, it would write that whole stale row back.
func TestPGSecondWriterWaitsForTheFirst(t *testing.T) {
	until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	pg := &pgRows{}
	s := newRaceStore(&Account{APIKey: "k1", Email: "pg@x.com", Tier: "free"}, pg)

	firstInFlight := make(chan struct{})
	releaseFirst := make(chan struct{})
	var writes atomic.Int32
	s.upsertExec = func(ctx context.Context, a *Account) error {
		if writes.Add(1) == 1 {
			close(firstInFlight)
			<-releaseFirst // frozen: the renewal has not reached Postgres
		}
		return pg.upsert(ctx, a)
	}

	first := make(chan struct{})
	go func() {
		defer close(first)
		_, _ = s.mutate("pg@x.com", func(a *Account) { a.Tier, a.ExpiresAt = "starter", until })
	}()
	<-firstInFlight

	second := make(chan struct{})
	go func() {
		defer close(second)
		_, _ = s.mutate("pg@x.com", func(a *Account) {
			a.Notifications = append(a.Notifications, UserNotification{ID: "n1", Kind: "subscription"})
		})
	}()
	select {
	case <-second:
		t.Fatal("the second writer finished while the first was still mid-write")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseFirst)
	<-first
	<-second
	last := pg.last()
	if last.Tier != "starter" || !last.ExpiresAt.Equal(until) || len(last.Notifications) != 1 {
		t.Fatalf("lost update: last row written is %s until %s with %d notifications, want starter until %s with 1",
			last.Tier, last.ExpiresAt, len(last.Notifications), until)
	}
}

// The guard must not starve the poll: when no write finished during the
// pass, its rows are installed.
func TestPGPollInstallsRowsWhenNoWriteFinished(t *testing.T) {
	until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	pg := &pgRows{}
	s := newRaceStore(&Account{APIKey: "k1", Email: "pg@x.com", Tier: "free"}, pg)
	fresh := &Account{APIKey: "k1", Email: "pg@x.com", Tier: "pro", ExpiresAt: until}
	s.queryExec = func(context.Context) (map[string]*Account, map[string]*Account, error) {
		return map[string]*Account{"k1": fresh}, map[string]*Account{"pg@x.com": fresh}, nil
	}
	if err := s.loadAll(context.Background()); err != nil {
		t.Fatalf("loadAll: %v", err)
	}
	a, ok := s.LookupEmail("pg@x.com")
	if !ok || a.Tier != "pro" {
		t.Fatalf("fresh rows not installed: ok=%v tier=%q", ok, a.Tier)
	}
}

// A dropped pass is retried at once, so a node does not serve the older rows
// for a whole poll period after every coinciding write.
func TestPGPollRetriesRightAfterADroppedPass(t *testing.T) {
	until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	pg := &pgRows{}
	s := &pgAccountStore{byKey: map[string]*Account{}, byMail: map[string]*Account{}, upsertExec: pg.upsert}
	var queries atomic.Int32
	s.queryExec = func(context.Context) (map[string]*Account, map[string]*Account, error) {
		if queries.Add(1) == 1 {
			// A write attempt finishes while this pass's rows are in flight
			// (here: for an account that does not exist - still a writer).
			if found, _ := s.mutate("pgtest-missing@x.com", func(*Account) {}); found {
				t.Fatal("missing account reported as found")
			}
			old := &Account{APIKey: "k1", Email: "pg@x.com", Tier: "free"}
			return map[string]*Account{"k1": old}, map[string]*Account{"pg@x.com": old}, nil
		}
		fresh := &Account{APIKey: "k1", Email: "pg@x.com", Tier: "starter", ExpiresAt: until}
		return map[string]*Account{"k1": fresh}, map[string]*Account{"pg@x.com": fresh}, nil
	}
	s.pollOnce(context.Background())
	if got := queries.Load(); got != 2 {
		t.Fatalf("SELECT ran %d times, want 2: the dropped pass must be retried", got)
	}
	a, ok := s.LookupEmail("pg@x.com")
	if !ok || a.Tier != "starter" {
		t.Fatalf("retry did not install the fresh rows: ok=%v tier=%q", ok, a.Tier)
	}
}
