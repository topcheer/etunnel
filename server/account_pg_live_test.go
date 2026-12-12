package server

// Live tests against a real Postgres. Skipped when ET_PG_TEST_DSN is unset.
//
// WARNING: these tests DROP AND RECREATE the accounts table. ET_PG_TEST_DSN
// must point at a throwaway database (a local cluster, a scratch database -
// never the one a server is serving from: on 2026-12-08 the application
// role could not even create a scratch database, so the only safe targets are
// one you created yourself).

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPgAccountStoreLive(t *testing.T) {
	dsn := os.Getenv("ET_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("ET_PG_TEST_DSN not set")
	}
	s, err := newPgAccountStore(dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() {
		s.pool.Exec(context.Background(), `DELETE FROM accounts WHERE email LIKE 'pgtest-%'`)
		s.Close()
	})
	ctx := context.Background()
	s.pool.Exec(ctx, `DELETE FROM accounts WHERE email LIKE 'pgtest-%'`)

	// create
	a, err := s.Create("pgtest-a@x.com", "pro")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	origKey := a.APIKey // copy: a is a shared pointer, ResetKey mutates it
	if a.APIKey == "" || a.Tier != "pro" {
		t.Fatalf("bad account %+v", a)
	}
	// duplicate email
	if _, err := s.Create("pgtest-a@x.com", "free"); err != ErrEmailTaken {
		t.Fatalf("dup email err = %v", err)
	}
	// lookup both ways
	if got, ok := s.Lookup(a.APIKey); !ok || got.Email != "pgtest-a@x.com" {
		t.Fatal("Lookup failed")
	}
	if got, ok := s.LookupEmail("pgtest-a@x.com"); !ok || got.APIKey != a.APIKey {
		t.Fatal("LookupEmail failed")
	}
	// mutate persists domains
	if !s.Mutate("pgtest-a@x.com", func(x *Account) { x.Domains = []string{"dev"} }) {
		t.Fatal("mutate")
	}
	// #460: the premium short-subdomain entitlement must survive the poll's
	// loadAll in BOTH directions - a grant that is not written is dropped on
	// the next 5s poll (customer paid, got nothing), and a revoke that is not
	// written resurrects a refunded entitlement.
	shortExp := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Microsecond)
	if !s.Mutate("pgtest-a@x.com", func(x *Account) { x.ShortDomains = []ShortDomain{{Len: 3, ExpiresAt: shortExp, Name: "dev"}} }) {
		t.Fatal("mutate short_domains")
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll: %v", err)
	}
	if got, _ := s.LookupEmail("pgtest-a@x.com"); len(got.ShortDomains) != 1 || got.ShortDomains[0].Len != 3 || !got.ShortDomains[0].ExpiresAt.Equal(shortExp) || got.ShortDomains[0].Name != "dev" || got.ShortDomains[0].Released {
		t.Fatalf("short-domain record not reloaded from pg: %+v", got.ShortDomains)
	}
	// The legacy column is a mirror of the first live record: a rollback to
	// a binary that only knows paid_short must still find the purchase.
	var mirror []byte
	if err := s.pool.QueryRow(ctx, `SELECT paid_short::text FROM accounts WHERE email = 'pgtest-a@x.com'`).Scan(&mirror); err != nil || len(mirror) == 0 {
		t.Fatalf("paid_short mirror not written: %v %s", err, mirror)
	}
	// The plan parked behind a running one lives in the same JSONB link: it
	// must survive the poll's reload too, or the downgrade is forgotten on
	// the next 5s tick and the account lands on Free instead.
	pendExp := shortExp.Add(30 * 24 * time.Hour)
	if !s.Mutate("pgtest-a@x.com", func(x *Account) {
		l := appleLink(x)
		l.PendingTier, l.PendingProductID, l.PendingExpiresAt, l.PendingOriginalTransactionID = "starter", "dev.starter", pendExp, "orig-s"
	}) {
		t.Fatal("mutate pending plan")
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll pending: %v", err)
	}
	if got, _ := s.LookupEmail("pgtest-a@x.com"); got.AppStore == nil || got.AppStore.PendingTier != "starter" || got.AppStore.PendingProductID != "dev.starter" || !got.AppStore.PendingExpiresAt.Equal(pendExp) || got.AppStore.PendingOriginalTransactionID != "orig-s" {
		t.Fatalf("pending plan not reloaded from pg: %+v", got.AppStore)
	}
	// The stock-gated grant (the path every purchase takes) writes through the
	// same upsert and counts its reservation under the store lock.
	takenBefore := s.ShortStock(time.Now())[2]
	found, err := s.MutateShortStock("pgtest-a@x.com", 2, func(x *Account, remaining int) bool {
		x.ShortDomains = append(x.ShortDomains, ShortDomain{Len: 2, ExpiresAt: shortExp})
		return true
	})
	if !found || err != nil {
		t.Fatalf("MutateShortStock: found=%v err=%v", found, err)
	}
	if got := s.ShortStock(time.Now())[2]; got != takenBefore+1 {
		t.Fatalf("reservation not counted: 2-char taken %d, want %d", got, takenBefore+1)
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll grant: %v", err)
	}
	if got, _ := s.LookupEmail("pgtest-a@x.com"); len(got.ShortDomains) != 2 || got.ShortDomains[1].Len != 2 {
		t.Fatalf("stock-gated grant not reloaded from pg: %+v", got.ShortDomains)
	}
	// The inventory must be read from the FINAL store: applyCluster swaps the
	// JSON store for Postgres after NewServer already ran.
	srv := obsTestServer(t, nil)
	srv.applyCluster(ctx, &ClusterConfig{Store: s, Counter: newMemCounter()}, nil)
	// total is every name; remaining leaves out the names the service keeps.
	if got := srv.shortDomainStockViews()["2"]; got.Total != shortDomainSupply(2) || got.Remaining != shortDomainSellable(2)-1 {
		t.Fatalf("inventory after applyCluster = %+v, want %d/%d", got, shortDomainSellable(2)-1, shortDomainSupply(2))
	}
	if !s.Mutate("pgtest-a@x.com", func(x *Account) { x.ShortDomains = nil }) {
		t.Fatal("mutate short_domains nil")
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll 2: %v", err)
	}
	if got, _ := s.LookupEmail("pgtest-a@x.com"); len(got.ShortDomains) != 0 {
		t.Fatalf("cleared short-domain records resurrected from pg: %+v", got.ShortDomains)
	}
	// snapshot is a copy (key changed above; re-resolve)
	cur, _ := s.LookupEmail("pgtest-a@x.com")
	snap, _ := s.Snapshot(cur.APIKey)
	snap.Domains[0] = "tamper"
	if got, _ := s.Lookup(cur.APIKey); got.Domains[0] != "dev" {
		t.Fatal("Snapshot aliased Domains")
	}
	// reset key
	k2, ok := s.ResetKey("pgtest-a@x.com")
	t.Logf("orig=%q new=%q ok=%v", origKey, k2, ok)
	if !ok {
		t.Fatal("ResetKey returned !ok")
	}
	if k2 == origKey {
		t.Fatal("ResetKey returned the same key")
	}
	if _, ok := s.Lookup(origKey); ok {
		t.Fatal("old key still valid")
	}
	// expiry set + ExpiredPaid + DowngradeToFree keeps marker
	s.Mutate("pgtest-a@x.com", func(x *Account) { x.ExpiresAt = time.Now().Add(-time.Hour) })
	exp := s.ExpiredPaid(time.Now())
	if len(exp) != 1 || exp[0] != "pgtest-a@x.com" {
		t.Fatalf("ExpiredPaid -> %v", exp)
	}
	if !s.DowngradeToFree("pgtest-a@x.com") {
		t.Fatal("DowngradeToFree")
	}
	downgraded, _ := s.LookupEmail("pgtest-a@x.com")
	if downgraded.Tier != "free" || downgraded.LapsedAt.IsZero() {
		t.Fatal("lapse marker missing")
	}
	if !downgraded.EverPaid() {
		t.Fatal("EverPaid after lapse")
	}
	// reload from disk (fresh store) sees the same state
	s2, err := newPgAccountStore(dsn)
	if err != nil {
		t.Fatalf("second store: %v", err)
	}
	defer s2.Close()
	if got, ok := s2.Lookup(k2); !ok || got.Email != "pgtest-a@x.com" || !got.EverPaid() {
		t.Fatalf("reload lost state: %+v ok=%v", got, ok)
	}
	// prune never touches ever-paid
	if n := s.PruneInactive(time.Millisecond, time.Now()); n != 0 {
		t.Fatalf("prune deleted %d ever-paid accounts", n)
	}
	// free-only stale account IS prunable
	s.Create("pgtest-stale@x.com", "free")
	s.Mutate("pgtest-stale@x.com", func(x *Account) { x.Created = time.Now().Add(-time.Hour) })
	if n := s.PruneInactive(time.Millisecond, time.Now()); n != 1 {
		t.Fatalf("prune stale -> %d", n)
	}
	// delete
	s.pool.Exec(ctx, `DELETE FROM accounts WHERE email LIKE 'pgtest-%'`)
}

// The production upgrade path for #460: a table created before paid_short
// existed (the exact pre-#460 schema, row included) must come through
// migrate() with the columns added, the row intact and its entitlement
// readable/writable on the next loadAll. A row written by a binary that
// only knew paid_short is adopted into the record list.
func TestPgPaidShortMigratesFromPre460Schema(t *testing.T) {
	dsn := os.Getenv("ET_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("ET_PG_TEST_DSN not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	pool.Exec(ctx, `DROP TABLE IF EXISTS accounts`)
	// Exact schema newPgAccountStore created before paid_short existed.
	if _, err := pool.Exec(ctx, `
CREATE TABLE accounts (
  api_key    TEXT PRIMARY KEY,
  email      TEXT NOT NULL UNIQUE,
  tier       TEXT NOT NULL,
  created    TIMESTAMPTZ NOT NULL,
  provider   TEXT NOT NULL DEFAULT '',
  subject    TEXT NOT NULL DEFAULT '',
  name       TEXT NOT NULL DEFAULT '',
  domains    TEXT[] NOT NULL DEFAULT '{}',
  expires_at TIMESTAMPTZ,
  lapsed_at  TIMESTAMPTZ,
  last_seen  TIMESTAMPTZ,
  passkeys   JSONB NOT NULL DEFAULT '[]',
  appstore     JSONB,
  devices      JSONB NOT NULL DEFAULT '[]',
  notifications JSONB NOT NULL DEFAULT '[]'
)`); err != nil {
		t.Fatalf("old schema: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (api_key, email, tier, created, domains, appstore)
VALUES ('pgtest-old-key', 'pgtest-old@x.com', 'starter', now(), '{dev}', '{"consumed":["tx-paid"],"autoRenew":false}')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := newPgAccountStore(dsn) // runs migrate(): ALTER TABLE ... ADD COLUMN paid_short / short_domains
	if err != nil {
		t.Fatalf("store over pre-#460 schema: %v", err)
	}
	defer s.Close()
	got, ok := s.LookupEmail("pgtest-old@x.com")
	if !ok || got.Tier != "starter" || len(got.Domains) != 1 || got.Domains[0] != "dev" || got.AppStore == nil || len(got.AppStore.Consumed) != 1 {
		t.Fatalf("row did not survive the migration: %+v ok=%v", got, ok)
	}
	if len(got.ShortDomains) != 0 {
		t.Fatalf("pre-existing row must load without a record: %+v", got.ShortDomains)
	}
	// A row last written by the single-entitlement binary: its paid_short
	// is the record (the name it registered, the expiry), adopted on load.
	legacyExp := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `UPDATE accounts SET paid_short = jsonb_build_object('len', 3, 'expiresAt', $1::timestamptz, 'name', 'dev') WHERE email = 'pgtest-old@x.com'`, legacyExp); err != nil {
		t.Fatalf("legacy row: %v", err)
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll legacy: %v", err)
	}
	got, _ = s.LookupEmail("pgtest-old@x.com")
	if len(got.ShortDomains) != 1 || got.ShortDomains[0].Len != 3 || got.ShortDomains[0].Name != "dev" || got.ShortDomains[0].Released || got.ShortDomains[0].ExpiresAt.Sub(legacyExp).Abs() > time.Second {
		t.Fatalf("legacy paid_short not adopted into the record list: %+v", got.ShortDomains)
	}
	if !s.Mutate("pgtest-old@x.com", func(x *Account) {
		x.ShortDomains = append(x.ShortDomains, ShortDomain{Len: 2, ExpiresAt: time.Now().Add(72 * time.Hour)})
	}) {
		t.Fatal("mutate")
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll: %v", err)
	}
	if got, _ := s.LookupEmail("pgtest-old@x.com"); len(got.ShortDomains) != 2 || got.ShortDomains[1].Len != 2 {
		t.Fatalf("records not durable after migration: %+v", got.ShortDomains)
	}
	// Cleared on the list: the legacy mirror must go NULL with it, or a
	// rollback would resurrect a refunded purchase.
	if _, err := pool.Exec(ctx, `UPDATE accounts SET short_domains = '[]'::jsonb WHERE email = 'pgtest-old@x.com'`); err != nil {
		t.Fatalf("clear list: %v", err)
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("loadAll cleared: %v", err)
	}
	// (paid_short still holds the mirror until the next write: the list is
	// the truth once a row has it.)
	if !s.Mutate("pgtest-old@x.com", func(x *Account) { x.ShortDomains = nil }) {
		t.Fatal("mutate clear")
	}
	var mirror []byte
	if err := s.pool.QueryRow(ctx, `SELECT paid_short::text FROM accounts WHERE email = 'pgtest-old@x.com'`).Scan(&mirror); err != nil || len(mirror) > 0 {
		t.Fatalf("cleared records left a paid_short mirror: %v %q", err, mirror)
	}
	pool.Exec(ctx, `DROP TABLE IF EXISTS accounts`)
}

// TestPgRenewalSurvivesAnInFlightPollLive replays the 2026-12-08 production
// sequence against the real Postgres (account_pg_race_test.go has the
// database-free version): a poll pass frozen between its read and its swap,
// a renewal committed meanwhile, then the next write for the same account.
// Before the writer lock and the stale-snapshot check, the pass swapped the
// ended Pro row in and that next write stored it back over the renewal.
func TestPgRenewalSurvivesAnInFlightPollLive(t *testing.T) {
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
		s.pool.Exec(ctx, `DELETE FROM accounts WHERE email LIKE 'pgtest-%'`)
		s.Close()
	})
	s.pool.Exec(ctx, `DELETE FROM accounts WHERE email LIKE 'pgtest-%'`)

	const email = "pgtest-renewal@x.com"
	ended := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	until := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := s.Create(email, "free"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if !s.Mutate(email, func(a *Account) { a.Tier, a.ExpiresAt = "pro", ended }) {
		t.Fatal("seed the ended Pro period")
	}

	// One pass frozen after its rows (the ended Pro period) are in hand and
	// before the swap.
	rowsRead, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.loadHook = func() { once.Do(func() { close(rowsRead); <-release }) }
	pass := make(chan error, 1)
	go func() { pass <- s.loadAll(ctx) }()
	<-rowsRead

	// The renewal commits while the pass is in flight.
	if found, err := s.mutate(email, func(a *Account) { a.Tier, a.ExpiresAt = "starter", until }); err != nil || !found {
		t.Fatalf("renewal: found=%v err=%v", found, err)
	}
	close(release)
	if err := <-pass; !errors.Is(err, errStaleAccounts) {
		t.Fatalf("in-flight pass returned %v, want errStaleAccounts", err)
	}
	s.loadHook = nil

	// The next write for the account, then a regular poll pass.
	if !s.Mutate(email, func(a *Account) {
		a.Notifications = append(a.Notifications, UserNotification{ID: "n1", Kind: "subscription"})
	}) {
		t.Fatal("history write")
	}
	if err := s.loadAll(ctx); err != nil {
		t.Fatalf("next pass: %v", err)
	}
	a, ok := s.LookupEmail(email)
	if !ok || a.Tier != "starter" || !a.ExpiresAt.Equal(until) || len(a.Notifications) != 1 {
		t.Fatalf("renewal lost after the poll: ok=%v tier=%q until=%s notifications=%d", ok, a.Tier, a.ExpiresAt, len(a.Notifications))
	}
	var tier string
	var exp time.Time
	if err := s.pool.QueryRow(ctx, `SELECT tier, expires_at FROM accounts WHERE email=$1`, email).Scan(&tier, &exp); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if tier != "starter" || !exp.Equal(until) {
		t.Fatalf("postgres holds %s until %s, want starter until %s", tier, exp, until)
	}
}
