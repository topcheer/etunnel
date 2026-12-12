package server

// Postgres AccountStore: the cluster-mode account backend. Enabled with
// ETUNNEL_PG_DSN (postgres://user:pass@host:5432/dbname); without it the
// JSON-file store keeps working exactly as before.
//
// Schema (one table, created on first use):
//
//	CREATE TABLE IF NOT EXISTS accounts (
//	  api_key   TEXT PRIMARY KEY,
//	  email     TEXT NOT NULL UNIQUE,
//	  tier      TEXT NOT NULL,
//	  created   TIMESTAMPTZ NOT NULL,
//	  provider  TEXT NOT NULL DEFAULT '',
//	  subject   TEXT NOT NULL DEFAULT '',
//	  name      TEXT NOT NULL DEFAULT '',
//	  domains   TEXT[] NOT NULL DEFAULT '{}',
//	  expires_at TIMESTAMPTZ,   -- NULL = no expiry
//	  lapsed_at  TIMESTAMPTZ,   -- NULL = never paid
//	  last_seen  TIMESTAMPTZ,   -- NULL = never seen
//	  paid_short JSONB          -- legacy single short-subdomain entitlement (a mirror of the first record, for rollbacks)
//	  short_domains JSONB      -- premium short-subdomain records: [{len, expiresAt, name, released, ...}]
//	);
//
// The store keeps the same in-memory maps as the JSON store (hot path stays
// lock-free reads) and writes through to Postgres on every mutation. On a
// multi-instance cluster each node caches all accounts and refreshes on a
// short poll (ETUNNEL_PG_POLL, default 5s) plus an explicit Reload used by
// the gossip layer when a peer signals a change.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
// ErrEmailTaken mirrors the JSON store's sentinel.
// (Reused from account.go - same value.)
// ErrEmailTaken = errors.New(...)
)

type pgAccountStore struct {
	mu     sync.RWMutex
	byKey  map[string]*Account
	byMail map[string]*Account
	pool   *pgxpool.Pool
	poll   time.Duration
	cancel context.CancelFunc
	// #395: optional test seam for DeleteWithError's DELETE; nil in
	// production (execDelete falls through to pool.Exec).
	deleteExec func(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)

	// writeMu serializes every read-modify-write cycle (map read, fn, PG
	// statement) against the other writers and against the poll's map swap.
	// writeSeq counts finished write attempts, so a poll whose rows were read
	// before one of them can recognise its snapshot as stale (see
	// installSnapshot).
	writeMu  sync.Mutex
	writeSeq uint64

	// Optional test seams, nil in production: upsertExec replaces the
	// write-through, queryExec the SELECT, and loadHook runs after the rows
	// are in hand and before the swap - the window of the lost-update race.
	upsertExec func(ctx context.Context, a *Account) error
	queryExec  func(ctx context.Context) (byKey, byMail map[string]*Account, err error)
	loadHook   func()

	// #389: tombstones for accounts deleted locally while a loadAll pass is
	// in flight - the pass's snapshot still contains the deleted row, and
	// swapping it in would resurrect the account until the next poll.
	delMu           sync.Mutex
	recentlyDeleted map[string]time.Time
}

// recentDeleteTTL bounds how long a deletion tombstone suppresses
// loadAll rows. It only needs to outlive the longest in-flight loadAll
// (a single SELECT pass); 60s is generous and cannot mask a same-key
// re-create (keys are random, never reused).
const recentDeleteTTL = 60 * time.Second

func (s *pgAccountStore) tombstone(key string) {
	s.delMu.Lock()
	if s.recentlyDeleted == nil {
		s.recentlyDeleted = map[string]time.Time{}
	}
	s.recentlyDeleted[key] = time.Now()
	s.delMu.Unlock()
}

// untombstone retracts a tombstone (#395): DeleteWithError writes the
// tombstone BEFORE the PG DELETE so an in-flight loadAll cannot resurrect
// the row; if the DELETE itself fails the row is still live in PG and the
// tombstone must not keep hiding it from loadAll for the TTL.
func (s *pgAccountStore) untombstone(key string) {
	s.delMu.Lock()
	delete(s.recentlyDeleted, key)
	s.delMu.Unlock()
}

// sweepTombstones drops resurrected rows from a freshly loaded map set and
// expires stale tombstones.
func (s *pgAccountStore) sweepTombstones(byKey map[string]*Account, byMail map[string]*Account) {
	s.delMu.Lock()
	defer s.delMu.Unlock()
	if len(s.recentlyDeleted) == 0 {
		return
	}
	cutoff := time.Now().Add(-recentDeleteTTL)
	for k, at := range s.recentlyDeleted {
		if at.Before(cutoff) {
			delete(s.recentlyDeleted, k)
			continue
		}
		if a, ok := byKey[k]; ok {
			// row is from a pre-delete snapshot: drop it
			delete(byKey, k)
			delete(byMail, a.Email)
		}
	}
}

func newPgAccountStore(dsn string) (*pgAccountStore, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("etunnel: bad ETUNNEL_PG_DSN: %w", err)
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("etunnel: pg connect: %w", err)
	}
	s := &pgAccountStore{
		byKey:  map[string]*Account{},
		byMail: map[string]*Account{},
		pool:   pool,
	}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if err := s.loadAll(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	poll := 5 * time.Second
	pctx, pcancel := context.WithCancel(context.Background())
	s.cancel = pcancel
	s.poll = poll
	go s.pollLoop(pctx)
	return s, nil
}

func (s *pgAccountStore) migrate(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS accounts (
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
  notifications JSONB NOT NULL DEFAULT '[]',
  paid_short   JSONB,
  short_domains JSONB NOT NULL DEFAULT '[]'
)`)
	if err != nil {
		return err
	}
	// Existing deployments predate the passkeys column and the companion
	// app columns (appstore/devices/notifications), - until the IAP
	// entitlement was found vanishing on the next poll - paid_short (#460),
	// and the short-subdomain record list that replaced it.
	for _, col := range []string{
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS passkeys JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS appstore JSONB`,
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS devices JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS notifications JSONB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS paid_short JSONB`,
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS short_domains JSONB NOT NULL DEFAULT '[]'`,
		// partner.go: the app that created the account. A default of '' keeps
		// every existing row "made in etunnel".
		`ALTER TABLE accounts ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.pool.Exec(ctx, col); err != nil {
			return err
		}
	}
	return nil
}

// loadAll refreshes the in-memory maps from Postgres.
//
// A pass reads rows over the network while writers keep running, so its rows
// can be older than a change that landed after the read. Seen live
// (2026-12-08): Apple's DID_RENEW moved an account to Starter until the next
// day; the poll pass that was in flight during that write came back with the
// ended Pro row and swapped it in, and the next write for the same account
// (the "Subscription active" history entry) wrote that stale whole row back.
// The hourly reaper then saw an expired account and downgraded a paying
// customer to Free. A pass therefore remembers which writers had finished
// when it started, and drops its rows if one finished since.
func (s *pgAccountStore) loadAll(ctx context.Context) error {
	s.writeMu.Lock()
	seq := s.writeSeq
	s.writeMu.Unlock()

	byKey, byMail, err := s.queryAccounts(ctx)
	if err != nil {
		return err
	}
	// #389: drop rows deleted while this pass was in flight.
	s.sweepTombstones(byKey, byMail)
	if s.loadHook != nil {
		s.loadHook()
	}
	return s.installSnapshot(seq, byKey, byMail)
}

// errStaleAccounts reports a loadAll pass whose rows were read before a write
// finished. The rows were dropped; the maps keep the newer state.
var errStaleAccounts = errors.New("etunnel: account rows predate a finished write - dropped")

// installSnapshot swaps the maps in, and only when no write finished since
// seq was read. The writer lock is held for both the check and the swap, so
// a write cannot commit between them.
func (s *pgAccountStore) installSnapshot(seq uint64, byKey, byMail map[string]*Account) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writeSeq != seq {
		return errStaleAccounts
	}
	s.mu.Lock()
	s.byKey, s.byMail = byKey, byMail
	s.mu.Unlock()
	return nil
}

// queryAccounts runs the SELECT and decodes every row into fresh maps.
func (s *pgAccountStore) queryAccounts(ctx context.Context) (map[string]*Account, map[string]*Account, error) {
	if s.queryExec != nil {
		return s.queryExec(ctx)
	}
	rows, err := s.pool.Query(ctx, `SELECT api_key, email, tier, created, provider, subject, name, domains, expires_at, lapsed_at, COALESCE(passkeys, '[]'), COALESCE(appstore, 'null'::jsonb), COALESCE(devices, '[]'), COALESCE(notifications, '[]'), COALESCE(paid_short, 'null'::jsonb), COALESCE(short_domains, '[]'::jsonb), COALESCE(source, '') FROM accounts ORDER BY created`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byKey := map[string]*Account{}
	byMail := map[string]*Account{}
	for rows.Next() {
		a := &Account{Domains: []string{}}
		var exp, lap *time.Time
		var pkJSON, asJSON, devJSON, notifJSON, psJSON, sdJSON []byte
		if err := rows.Scan(&a.APIKey, &a.Email, &a.Tier, &a.Created, &a.Provider, &a.Subject, &a.Name, &a.Domains, &exp, &lap, &pkJSON, &asJSON, &devJSON, &notifJSON, &psJSON, &sdJSON, &a.Source); err != nil {
			return nil, nil, err
		}
		if exp != nil {
			a.ExpiresAt = *exp
		}
		if lap != nil {
			a.LapsedAt = *lap
		}
		if len(pkJSON) > 0 {
			// #265: corrupt passkey JSON must not silently turn into "no
			// passkeys" - the user's login method would vanish without a
			// trace. Keep the empty list (the row stays usable) but log the
			// row key loudly.
			if err := json.Unmarshal(pkJSON, &a.Passkeys); err != nil {
				log.Printf("accounts: pg row %s: corrupt passkeys JSON dropped (%v)", a.Email, err)
			}
		}
		// Companion app columns (same loud-drop rule as passkeys).
		for _, col := range []struct {
			name string
			raw  []byte
			dst  any
		}{
			{"appstore", asJSON, &a.AppStore},
			{"devices", devJSON, &a.Devices},
			{"notifications", notifJSON, &a.Notifications},
			{"short_domains", sdJSON, &a.ShortDomains},
		} {
			if len(col.raw) > 0 && string(col.raw) != "null" {
				if err := json.Unmarshal(col.raw, col.dst); err != nil {
					log.Printf("accounts: pg row %s: corrupt %s JSON dropped (%v)", a.Email, col.name, err)
				}
			}
		}
		// A row not written since the record list replaced the single
		// entitlement still carries it in paid_short.
		if len(psJSON) > 0 && string(psJSON) != "null" {
			var legacy *ShortDomain
			if err := json.Unmarshal(psJSON, &legacy); err != nil {
				log.Printf("accounts: pg row %s: corrupt paid_short JSON dropped (%v)", a.Email, err)
			} else {
				a.adoptLegacyShortDomain(legacy)
			}
		}
		a.normalizeShortDomains()
		byKey[a.APIKey] = a
		byMail[a.Email] = a
	}
	return byKey, byMail, rows.Err()
}

func (s *pgAccountStore) pollLoop(ctx context.Context) {
	t := time.NewTicker(s.poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.pollOnce(ctx)
		}
	}
}

// pollOnce runs one refresh pass. A pass whose rows were dropped because a
// write finished meanwhile retries right away instead of serving the older
// rows for a whole period. A real failure is logged: a PG outage must not be
// invisible - the server would otherwise indefinitely serve stale account
// data with zero signal (#265).
func (s *pgAccountStore) pollOnce(ctx context.Context) {
	for attempt := 1; ; attempt++ {
		err := s.loadAll(ctx)
		switch {
		case err == nil:
			return
		case errors.Is(err, errStaleAccounts):
			if attempt >= 3 {
				return // a writer is active; the next tick refreshes
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		default:
			log.Printf("accounts: pg poll loadAll failed (serving stale data): %v", err)
			return
		}
	}
}

// upsert writes one account row.
func (s *pgAccountStore) upsert(ctx context.Context, a *Account) error {
	if s.upsertExec != nil {
		return s.upsertExec(ctx, a)
	}
	var exp, lap any
	if !a.ExpiresAt.IsZero() {
		exp = a.ExpiresAt
	}
	if !a.LapsedAt.IsZero() {
		lap = a.LapsedAt
	}
	pk, err := json.Marshal(a.Passkeys)
	if err != nil || a.Passkeys == nil {
		pk = []byte("[]")
	}
	dev := jsonOrEmpty(a.Devices, "[]")
	notifs := jsonOrEmpty(a.Notifications, "[]")
	// appstore stays NULL until the account links an App Store purchase.
	var appstore any
	if a.AppStore != nil {
		if b, err := json.Marshal(a.AppStore); err == nil {
			appstore = []byte(b)
		}
	}
	// paid_short is the legacy single-entitlement view of the record list
	// (short_domains). Both must round-trip: the 5s poll replaces the
	// in-memory accounts with the rows, so anything not written here is
	// dropped within seconds of the grant (#460) - and a rollback to a
	// binary that only knows paid_short must still find the purchase.
	var paidShort any
	if ps := a.legacyShortDomain(); ps != nil {
		if b, err := json.Marshal(ps); err == nil {
			paidShort = []byte(b)
		}
	}
	shortDomains := jsonOrEmpty(a.ShortDomains, "[]")
	_, err = s.pool.Exec(ctx, `
INSERT INTO accounts (api_key, email, tier, created, provider, subject, name, domains, expires_at, lapsed_at, passkeys, appstore, devices, notifications, paid_short, short_domains, source)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (api_key) DO UPDATE SET
  email=EXCLUDED.email, tier=EXCLUDED.tier, provider=EXCLUDED.provider,
  subject=EXCLUDED.subject, name=EXCLUDED.name, domains=EXCLUDED.domains,
  expires_at=EXCLUDED.expires_at, lapsed_at=EXCLUDED.lapsed_at,
  passkeys=EXCLUDED.passkeys, appstore=EXCLUDED.appstore,
  devices=EXCLUDED.devices, notifications=EXCLUDED.notifications,
  paid_short=EXCLUDED.paid_short, short_domains=EXCLUDED.short_domains,
  source=EXCLUDED.source`,
		a.APIKey, a.Email, a.Tier, a.Created, a.Provider, a.Subject, a.Name, a.Domains, exp, lap, pk, appstore, dev, notifs, paidShort, shortDomains, a.Source)
	return err
}

// jsonOrEmpty marshals v for a NOT NULL JSONB list column, falling back
// to the column's empty value.
func jsonOrEmpty(v any, empty string) []byte {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return []byte(empty)
	}
	return b
}

// beginWrite takes the writer lock. Every method that changes an account and
// writes it through holds it from before it reads the maps until its PG
// statement has returned, so two writers can never interleave and the poll
// can never swap the maps in the middle of one (a writer handed the
// pre-swap object would write that whole stale row back - see loadAll).
func (s *pgAccountStore) beginWrite() {
	s.writeMu.Lock()
}

// endWrite releases the writer lock and records that a write attempt
// finished, successful or not. A poll that read its rows before this moment
// drops them.
func (s *pgAccountStore) endWrite() {
	s.writeSeq++
	s.writeMu.Unlock()
}

// Create implements the AccountStore surface used by the server.
func (s *pgAccountStore) Create(email, tier string) (*Account, error) {
	s.beginWrite()
	defer s.endWrite()
	s.mu.Lock()
	if _, ok := s.byMail[email]; ok {
		s.mu.Unlock()
		return nil, ErrEmailTaken
	}
	s.mu.Unlock()
	a := &Account{APIKey: newAPIKey(), Email: email, Tier: tier, Created: time.Now().UTC(), Domains: []string{}}
	if err := s.upsert(context.Background(), a); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.byKey[a.APIKey] = a
	s.byMail[a.Email] = a
	s.mu.Unlock()
	return a, nil
}

func (s *pgAccountStore) Lookup(key string) (*Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byKey[key]
	return a, ok
}

func (s *pgAccountStore) LookupEmail(email string) (*Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byMail[email]
	return a, ok
}

func (s *pgAccountStore) FindByProvider(provider, subject string) (*Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.byKey {
		if a.Provider == provider && a.Subject == subject {
			return a, true
		}
	}
	return nil, false
}

func (s *pgAccountStore) Delete(key string) bool {
	return s.DeleteWithError(key) == nil
}

// DeleteWithError deletes and reports the Exec failure (#366): on failure
// the in-memory account is NOT removed, so the 5s loadAll poll cannot
// resurrect a row that was never deleted.
//
// #395: the tombstone is written BEFORE the PG round trip, not after
// unlock. The old order left the whole Exec window (network IO, possibly
// seconds on a slow/overloaded PG) tombstone-free, so a loadAll pass whose
// sweep ran inside that window carried the doomed row into the swap and
// resurrected the deleted account - its revoked key kept authenticating -
// until the next poll. With the tombstone first, any sweep that starts
// after the delete began filters the row; the residual overlap (a sweep
// that started before the tombstone) is bounded by the normal <=1-poll
// staleness. On Exec failure the tombstone is retracted: the row is still
// live in PG and must not be hidden from loadAll for the TTL.
func (s *pgAccountStore) DeleteWithError(key string) error {
	s.beginWrite()
	defer s.endWrite()
	s.mu.Lock()
	a, ok := s.byKey[key]
	if !ok {
		s.mu.Unlock()
		return errAccountNotFound
	}
	s.tombstone(key) // #395: BEFORE Exec - see above; also covers #389 in-flight loads
	if _, err := s.execDelete(context.Background(), `DELETE FROM accounts WHERE api_key=$1`, key); err != nil {
		s.untombstone(key)
		s.mu.Unlock()
		return fmt.Errorf("pg delete %s: %w", key, err)
	}
	delete(s.byKey, key)
	delete(s.byMail, a.Email)
	s.mu.Unlock()
	return nil
}

// execDelete is the seam DeleteWithError runs its DELETE through. In
// production it is pool.Exec; tests substitute a controllable stand-in to
// freeze the delete mid-flight and race a loadAll sweep+swap against it
// (#395). The field is nil in production stores.
func (s *pgAccountStore) execDelete(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if s.deleteExec != nil {
		return s.deleteExec(ctx, sql, args...)
	}
	return s.pool.Exec(ctx, sql, args...)
}

func (s *pgAccountStore) ResetKey(email string) (string, bool) {
	s.beginWrite()
	defer s.endWrite()
	s.mu.Lock()
	a, ok := s.byMail[email]
	if !ok {
		s.mu.Unlock()
		return "", false
	}
	oldKey := a.APIKey
	a.APIKey = newAPIKey()
	delete(s.byKey, oldKey)
	s.byKey[a.APIKey] = a
	s.mu.Unlock()
	_, _ = s.pool.Exec(context.Background(), `UPDATE accounts SET api_key=$1 WHERE email=$2`, a.APIKey, email)
	return a.APIKey, true
}

func (s *pgAccountStore) CancelSubscription(email string) bool {
	return s.Mutate(email, func(a *Account) { a.Tier = "free"; a.ExpiresAt = time.Time{} })
}

// DowngradeToFree keeps the lapsed marker like the JSON store.
func (s *pgAccountStore) DowngradeToFree(email string) bool {
	return s.Mutate(email, func(a *Account) {
		a.Tier = "free"
		a.ExpiresAt = time.Time{}
		if a.LapsedAt.IsZero() {
			a.LapsedAt = time.Now()
		}
	})
}

func (s *pgAccountStore) ExpiredPaid(now time.Time) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, a := range s.byKey {
		if a.Tier != "free" && !a.ExpiresAt.IsZero() && now.After(a.ExpiresAt) {
			out = append(out, a.Email)
		}
	}
	sort.Strings(out)
	return out
}

func (s *pgAccountStore) Snapshot(key string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byKey[key]
	if !ok {
		return Account{}, false
	}
	cp := *a
	if len(a.Domains) > 0 {
		cp.Domains = append([]string(nil), a.Domains...)
	}
	if len(a.ShortDomains) > 0 {
		cp.ShortDomains = append([]ShortDomain(nil), a.ShortDomains...)
	}
	return cp, true
}

// Mutate applies fn under the lock and persists the result.
func (s *pgAccountStore) Mutate(email string, fn func(*Account)) bool {
	found, _ := s.mutate(email, fn)
	return found
}

// mutate mirrors the JSON store: it reports whether the account existed and
// whether the write-through reached Postgres.
//
// #199 logged the swallowed upsert error; #218 showed why logging is not enough
// on the payment path — the caller told the provider 200 while the tier lived
// only in memory, and the next loadAll poll overwrote it.
//
// The whole cycle holds the writer lock (see beginWrite): the old unlock
// before the upsert let a poll swap land between the two and hand the next
// writer for the same account the pre-write object, which it then wrote back
// over the renewal (see loadAll).
func (s *pgAccountStore) mutate(email string, fn func(*Account)) (bool, error) {
	s.beginWrite()
	defer s.endWrite()
	s.mu.Lock()
	a, ok := s.byMail[email]
	if !ok {
		s.mu.Unlock()
		return false, nil
	}
	fn(a)
	s.mu.Unlock()
	if err := s.upsert(context.Background(), a); err != nil {
		log.Printf("accounts: pg upsert %s failed (state may be lost on next poll): %v", a.Email, err)
		return true, err
	}
	return true, nil
}

// TryClaimDomain mirrors the JSON store's atomic claim (#101): uniqueness
// check, gate and append under one lock, then async-ish persist.
func (s *pgAccountStore) TryClaimDomain(email, dom string, mayClaim func(*Account) bool) bool {
	s.beginWrite()
	defer s.endWrite()
	s.mu.Lock()
	a, ok := s.byMail[email]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if containsStr(a.Domains, dom) {
		s.mu.Unlock()
		return true // idempotent re-add
	}
	for _, other := range s.byKey {
		// A name a live short-domain record of another account binds is
		// nobody else's - in use or released (reserved until its expiry).
		if other.Email != email && (containsStr(other.Domains, dom) || other.holdsShortDomain(dom, time.Now())) {
			s.mu.Unlock()
			return false
		}
	}
	if mayClaim != nil && !mayClaim(a) {
		s.mu.Unlock()
		return false
	}
	a.Domains = append(a.Domains, dom)
	s.mu.Unlock()
	// #199: same as Mutate - never swallow the persistence failure.
	if err := s.upsert(context.Background(), a); err != nil {
		log.Printf("accounts: pg upsert %s failed after domain claim (state may be lost on next poll): %v", a.Email, err)
	}
	return true
}

// ShortStock counts the short-domain units taken per length under the lock.
func (s *pgAccountStore) ShortStock(now time.Time) map[int]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return shortStockTaken(s.byKey, now)
}

// MutateShortStock mirrors the JSON store: the stock count and fn run under
// one lock; the write-through to Postgres follows, with its error reported.
func (s *pgAccountStore) MutateShortStock(email string, n int, fn func(a *Account, remaining int) bool) (bool, error) {
	s.beginWrite()
	defer s.endWrite()
	s.mu.Lock()
	a, ok := s.byMail[email]
	if !ok {
		s.mu.Unlock()
		return false, nil
	}
	if !fn(a, shortDomainSupply(n)-shortStockTaken(s.byKey, time.Now())[n]) {
		s.mu.Unlock()
		return true, nil // found; fn refused (sold out or already applied)
	}
	s.mu.Unlock()
	// #199: same as mutate - never swallow the persistence failure.
	if err := s.upsert(context.Background(), a); err != nil {
		log.Printf("accounts: pg upsert %s failed after short-domain grant (state may be lost on next poll): %v", a.Email, err)
		return true, err
	}
	return true, nil
}

// List returns a value snapshot (#356 - see AccountStore.List).
func (s *pgAccountStore) List() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.byKey))
	for _, a := range s.byKey {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

// PruneInactive keeps accounts that ever paid or own domains.
func (s *pgAccountStore) PruneInactive(olderThan time.Duration, now time.Time) int {
	s.mu.RLock()
	var doomed []string
	for _, a := range s.byKey {
		if a.EverPaid() || len(a.Domains) > 0 || a.hasLiveShortDomain(now) {
			continue
		}
		if now.Sub(a.Created) > olderThan {
			doomed = append(doomed, a.APIKey)
		}
	}
	s.mu.RUnlock()
	for _, k := range doomed {
		s.Delete(k)
	}
	return len(doomed)
}

// Reload forces a cache refresh (used after a peer signals a change).
func (s *pgAccountStore) Reload() error {
	return s.loadAll(context.Background())
}

// Close stops the poller and the pool.
func (s *pgAccountStore) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	s.pool.Close()
	return nil
}

// Compile-time interface check against the methods the server actually calls.
var _ interface {
	Create(string, string) (*Account, error)
	Lookup(string) (*Account, bool)
	LookupEmail(string) (*Account, bool)
	FindByProvider(string, string) (*Account, bool)
	Delete(string) bool
	ResetKey(string) (string, bool)
	CancelSubscription(string) bool
	DowngradeToFree(string) bool
	ExpiredPaid(time.Time) []string
	Snapshot(string) (Account, bool)
	Mutate(string, func(*Account)) bool
	List() []Account
	PruneInactive(time.Duration, time.Time) int
	Close() error
} = (*pgAccountStore)(nil)

var _ = pgx.ErrNoRows
