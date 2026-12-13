package server

import (
	"errors"
	"sort"
	"strings"
	"time"
)

// Lifecycle of the premium short subdomains (1-3 characters).
//
// A short name is sold as a unit that is bound to ONE name until it
// expires. ShortDomain is that unit's record on the account: the name
// registered under it, the expiry, the purchases that paid for it.
//
// A fixed subdomain (4-63 characters, the partner target custom-domain in
// docs/partner-burrow.md) is sold the same way - one purchase, one name, one
// period - except that it has no stock: long names are not scarce. Its
// record is a ShortDomain with Custom set and Len 0.
//
//	purchase -> a record with no name yet (a paid reservation of one name of
//	            that length; the stock counts it as taken)
//	register -> the record takes the name; the name joins Account.Domains
//	remove   -> the name leaves Domains, the record stays until the expiry
//	            (Released): the name is reserved for its owner, who can
//	            restore it or renew it meanwhile. Nobody else can take it.
//	renew    -> in the last shortDomainRenewWindow before the expiry a new
//	            purchase of the same length extends the record by one period,
//	            counted from the old expiry (an early renewal loses no days),
//	            and puts a released name back in use.
//	expire   -> the reaper drops the record and its name; the name is free.
//	refund   -> the record a receipt paid for is dropped at once.
//
// Every change runs under the store lock. List() and Snapshot() hand out
// the record slice's header, so an edit never writes through the shared
// backing array: it clones the list and replaces the account's slice.

const (
	// shortDomainRenewWindow is how long before a record's expiry its owner
	// may start a renewal.
	shortDomainRenewWindow = 5 * 24 * time.Hour
	// maxShortDomainReceipts bounds the purchase references a record keeps.
	maxShortDomainReceipts = 50
	// Renewal-intent lifetimes: the app's purchase sheet closes within
	// minutes, a web checkout may be paid hours later. A purchase that
	// lands after the intent lapsed is a new unit, not a renewal.
	shortDomainRenewIntentApp = 30 * time.Minute
	shortDomainRenewIntentWeb = 48 * time.Hour
)

// Name lengths of the two sold kinds, and the product targets that stand for
// them. A sold subdomain is a unit (short-domain-N or custom-domain), never a
// plan: isDomainTarget is what routes a purchase to the unit path.
const (
	customDomainTarget = "custom-domain"
	customDomainMinLen = 4
	maxSubdomainLen    = 63
)

func isDomainTarget(target string) bool {
	return strings.HasPrefix(target, "short-domain-") || target == customDomainTarget
}

var (
	// errShortDomainUnknown: the account holds no live record for a name.
	errShortDomainUnknown = errors.New("etunnel: short subdomain not found")
	// errShortDomainRenewEarly: the renewal window has not opened yet.
	errShortDomainRenewEarly = errors.New("etunnel: the renewal window is not open yet")
)

// ShortDomain is one purchased premium short-subdomain unit (1-3
// characters): the record that binds a name to the purchase that paid for
// it, until ExpiresAt.
type ShortDomain struct {
	Len int `json:"len"`
	// Custom marks a fixed-subdomain unit (target custom-domain): it covers
	// ONE name of 4-63 characters, any length. Len is 0 on such a record.
	Custom    bool      `json:"custom,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Name is the subdomain registered under this purchase; empty until the
	// buyer picks one. One purchase covers exactly ONE name of Len
	// characters - the supply is finite (short_domain_stock.go) - so a used
	// record does not unlock a second name.
	Name string `json:"name,omitempty"`
	// Receipts lists the purchases that paid for this record (App Store
	// transaction ids, checkout order ids): support reads them and the
	// refund path revokes by them.
	Receipts []string `json:"receipts,omitempty"`
	// Released marks a name its owner removed: out of use, but reserved for
	// the account until ExpiresAt (restore or renew). The reaper drops it.
	Released bool `json:"released,omitempty"`
	// RenewUntil is the deadline of a renewal the owner started and is
	// paying for. While it runs the record outlives ExpiresAt - the reaper
	// leaves it and the purchase still finds its target. Zero = none.
	RenewUntil time.Time `json:"renewUntil,omitzero"`
}

// live reports whether the record still binds what it holds (its name, or
// its unpicked unit): until the expiry, and past it while a renewal the
// owner started is still being paid.
func (r *ShortDomain) live(now time.Time) bool {
	return now.Before(r.ExpiresAt) || r.RenewUntil.After(now)
}

// renewalOpen reports whether the owner may start a renewal now.
func (r *ShortDomain) renewalOpen(now time.Time) bool {
	return !now.Before(r.ExpiresAt.Add(-shortDomainRenewWindow))
}

// cloneShortDomains returns a private copy of the record list for an edit.
func (a *Account) cloneShortDomains() []ShortDomain {
	return append([]ShortDomain(nil), a.ShortDomains...)
}

// shortDomainSlot is the record a registration of dom may use now: the
// released record that keeps this very name for its owner (a restore), or
// an unpicked record that covers the name - one of that length for a short
// name, any of 4-63 characters for a fixed one. -1 when there is none.
func (a *Account) shortDomainSlot(dom string, now time.Time) int {
	n := len(dom)
	if n < 1 || n > maxSubdomainLen {
		return -1
	}
	// covers: which records may take this name. A short record is for one
	// length; a fixed one (Len 0) for any name that is not short.
	covers := func(r *ShortDomain) bool { return r.Len == n }
	if n >= customDomainMinLen {
		covers = func(r *ShortDomain) bool { return r.Custom }
	}
	for i := range a.ShortDomains {
		r := &a.ShortDomains[i]
		if covers(r) && r.Name == dom && r.Released && now.Before(r.ExpiresAt) {
			return i
		}
	}
	for i := range a.ShortDomains {
		r := &a.ShortDomains[i]
		if covers(r) && r.Name == "" && !r.Released && now.Before(r.ExpiresAt) {
			return i
		}
	}
	return -1
}

// claimShortDomain registers dom on the record shortDomainSlot picked: an
// unpicked record takes the name, a released one is restored.
func (a *Account) claimShortDomain(dom string, idx int) {
	recs := a.cloneShortDomains()
	recs[idx].Name = dom
	recs[idx].Released = false
	a.ShortDomains = recs
}

// planDomainCount is how many of the account's names the plan quota pays
// for. A name a live purchase holds - a premium short one or a fixed one,
// in use or removed and kept for its owner - is paid for by its own unit
// and leaves the plan's count.
func (a *Account) planDomainCount(now time.Time) int {
	n := 0
	for _, d := range a.Domains {
		if !a.holdsShortDomain(d, now) {
			n++
		}
	}
	return n
}

// mayUseShortDomain reports whether the account may register the premium
// short subdomain dom without a new purchase: it already holds the name, or
// a live record covers it (shortDomainSlot).
func (a *Account) mayUseShortDomain(dom string, now time.Time) bool {
	if containsStr(a.Domains, dom) {
		return true
	}
	return a.shortDomainSlot(dom, now) >= 0
}

// holdsShortDomain reports whether a live record of the account binds the
// name - in use or released. Such a name is nobody else's to register.
func (a *Account) holdsShortDomain(dom string, now time.Time) bool {
	for i := range a.ShortDomains {
		r := &a.ShortDomains[i]
		if r.Name == dom && r.live(now) {
			return true
		}
	}
	return false
}

// releaseShortDomain marks the record behind a removed short name as
// released: the record, and with it the reservation of the name for its
// owner, stays until the expiry. It reports that expiry; false when no live
// record holds the name (a plan-quota name: nothing to keep).
func (a *Account) releaseShortDomain(dom string, now time.Time) (time.Time, bool) {
	for i := range a.ShortDomains {
		if r := &a.ShortDomains[i]; r.Name == dom && !r.Released && r.live(now) {
			recs := a.cloneShortDomains()
			recs[i].Released = true
			a.ShortDomains = recs
			return r.ExpiresAt, true
		}
	}
	return time.Time{}, false
}

// shortDomainRenewable is the record named name when the account holds it
// live. opensAt is when its renewal window opens (past = open now).
func (a *Account) shortDomainRenewable(name string, now time.Time) (idx int, opensAt time.Time) {
	for i := range a.ShortDomains {
		if r := &a.ShortDomains[i]; r.Name != "" && r.Name == name && r.live(now) {
			return i, r.ExpiresAt.Add(-shortDomainRenewWindow)
		}
	}
	return -1, time.Time{}
}

// markShortDomainRenew arms a renewal of the record named name: the next
// purchase of its length, before ttl, extends this record instead of adding
// a unit. The window must be open.
func (a *Account) markShortDomainRenew(name string, now time.Time, ttl time.Duration) error {
	idx, opensAt := a.shortDomainRenewable(name, now)
	if idx < 0 {
		return errShortDomainUnknown
	}
	if now.Before(opensAt) {
		return errShortDomainRenewEarly
	}
	recs := a.cloneShortDomains()
	if until := now.Add(ttl); recs[idx].RenewUntil.Before(until) {
		recs[idx].RenewUntil = until
	}
	a.ShortDomains = recs
	return nil
}

// clearShortDomainRenew drops the renewal intent of the record named name
// (the owner backed out of the purchase).
func (a *Account) clearShortDomainRenew(name string) {
	for i := range a.ShortDomains {
		if r := &a.ShortDomains[i]; r.Name == name && !r.RenewUntil.IsZero() {
			recs := a.cloneShortDomains()
			recs[i].RenewUntil = time.Time{}
			a.ShortDomains = recs
			return
		}
	}
}

// clearShortDomainRenewals drops every renewal intent of length n: a plain
// checkout of that length is a new purchase, not the renewal of a stale one.
func (a *Account) clearShortDomainRenewals(n int) {
	recs := a.cloneShortDomains()
	changed := false
	for i := range recs {
		if r := &recs[i]; r.Len == n && !r.RenewUntil.IsZero() {
			r.RenewUntil = time.Time{}
			changed = true
		}
	}
	if changed {
		a.ShortDomains = recs
	}
}

// shortGrant is what a paid short-domain purchase did to the account.
type shortGrant int

const (
	shortGrantNone    shortGrant = iota
	shortGrantUnit               // a new record (name to pick)
	shortGrantRenewal            // an existing record extended by a period
	shortGrantSoldOut            // refused: every name of the length is taken
)

// grantShortDomain applies a paid purchase of length n. A record whose
// renewal the owner started is extended; otherwise the purchase is a new
// unit, which needs a free name of that length (remaining).
func (a *Account) grantShortDomain(n int, receipt string, now time.Time, remaining int) (shortGrant, time.Time) {
	for i := range a.ShortDomains {
		if r := &a.ShortDomains[i]; r.Len == n && !r.Custom && r.RenewUntil.After(now) {
			return shortGrantRenewal, a.extendShortDomain(i, receipt, now)
		}
	}
	if remaining <= 0 {
		return shortGrantSoldOut, time.Time{}
	}
	expires := now.Add(subscriptionPeriod)
	a.ShortDomains = append(a.cloneShortDomains(), ShortDomain{
		Len: n, ExpiresAt: expires, Receipts: receiptList(receipt),
	})
	return shortGrantUnit, expires
}

// grantCustomDomain applies a paid purchase of a fixed subdomain (target
// custom-domain). The rule of grantShortDomain without the stock: names of
// 4-63 characters are never sold out.
func (a *Account) grantCustomDomain(receipt string, now time.Time) (shortGrant, time.Time) {
	for i := range a.ShortDomains {
		if r := &a.ShortDomains[i]; r.Custom && r.RenewUntil.After(now) {
			return shortGrantRenewal, a.extendShortDomain(i, receipt, now)
		}
	}
	expires := now.Add(subscriptionPeriod)
	a.ShortDomains = append(a.cloneShortDomains(), ShortDomain{
		Custom: true, ExpiresAt: expires, Receipts: receiptList(receipt),
	})
	return shortGrantUnit, expires
}

// receiptList is the receipt list of a new record: none for a record that
// was not paid through a receipt the server knows.
func receiptList(receipt string) []string {
	if receipt == "" {
		return nil
	}
	return []string{receipt}
}

// extendShortDomain renews the record at i by one period, counted from the
// old expiry: renewing early in the window loses no days, and a record that
// expired while the payment was on its way starts its period now. A
// released record goes back in use: its name returns to the account.
func (a *Account) extendShortDomain(i int, receipt string, now time.Time) time.Time {
	recs := a.cloneShortDomains()
	dst := &recs[i]
	base := dst.ExpiresAt
	if !base.After(now) {
		base = now
	}
	dst.ExpiresAt = base.Add(subscriptionPeriod)
	dst.RenewUntil = time.Time{}
	if receipt != "" {
		dst.Receipts = append(dst.Receipts, receipt)
		if len(dst.Receipts) > maxShortDomainReceipts {
			dst.Receipts = dst.Receipts[len(dst.Receipts)-maxShortDomainReceipts:]
		}
	}
	if dst.Released {
		dst.Released = false
		if dst.Name != "" && !containsStr(a.Domains, dst.Name) {
			a.Domains = append(a.Domains, dst.Name)
		}
	}
	a.ShortDomains = recs
	return dst.ExpiresAt
}

// hasLiveShortDomain reports whether any record still binds a name or unit.
func (a *Account) hasLiveShortDomain(now time.Time) bool {
	for i := range a.ShortDomains {
		if a.ShortDomains[i].live(now) {
			return true
		}
	}
	return false
}

// normalizeShortDomains repairs the list after a load: a picked name that
// is not among the account's domains counts as released (the owner removed
// it, or an older binary dropped it), so it can be restored; a picked name
// that is in use is not released.
func (a *Account) normalizeShortDomains() {
	for i := range a.ShortDomains {
		r := &a.ShortDomains[i]
		if r.Name != "" {
			r.Released = !containsStr(a.Domains, r.Name)
		}
	}
}

// adoptLegacyShortDomain seeds the list from the single-entitlement shape
// of earlier versions (`paidShort` in the JSON store, the paid_short column
// in Postgres) when a row was not written yet by this version.
func (a *Account) adoptLegacyShortDomain(legacy *ShortDomain) {
	if legacy == nil || len(a.ShortDomains) > 0 || legacy.Len < 1 || legacy.Len > 3 {
		return
	}
	a.ShortDomains = []ShortDomain{{
		Len: legacy.Len, ExpiresAt: legacy.ExpiresAt, Name: legacy.Name,
		Receipts: legacy.Receipts, Released: legacy.Released, RenewUntil: legacy.RenewUntil,
	}}
}

// legacyShortDomain is the single-entitlement view earlier versions read:
// the first live, unreleased record (an unpicked one first). It is written
// next to the list so a rollback to such a binary still sees a purchase.
func (a *Account) legacyShortDomain() *ShortDomain {
	now := time.Now()
	var picked *ShortDomain
	for i := range a.ShortDomains {
		r := &a.ShortDomains[i]
		// The legacy field is 1-3 characters long; a fixed-subdomain record
		// would not survive a rollback through it.
		if r.Custom || r.Released || !now.Before(r.ExpiresAt) {
			continue
		}
		if r.Name == "" {
			return &ShortDomain{Len: r.Len, ExpiresAt: r.ExpiresAt}
		}
		if picked == nil {
			picked = r
		}
	}
	if picked == nil {
		return nil
	}
	return &ShortDomain{Len: picked.Len, ExpiresAt: picked.ExpiresAt, Name: picked.Name}
}

// shortDomainView is one record as /api/me shows it to the app and the
// portal: no receipts, plus the renewal state the UI needs.
type shortDomainView struct {
	Len       int       `json:"len"`
	Name      string    `json:"name,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Released: the owner removed the name; it stays reserved until the
	// expiry and can be restored.
	Released bool `json:"released,omitempty"`
	// Renewable: the renewal window is open (the last five days).
	Renewable bool `json:"renewable,omitempty"`
	// RenewalOpensAt: when the window opens (only while it is still shut).
	RenewalOpensAt time.Time `json:"renewalOpensAt,omitzero"`
	// Renewing: a renewal is being paid for.
	Renewing bool `json:"renewing,omitempty"`
}

// shortDomainViews lists the account's live short records (1-3 characters),
// soonest expiry first. Fixed-subdomain records are customDomainViews: the
// etunnel app and the portal only know the short kind.
func shortDomainViews(acct Account, now time.Time) []shortDomainView {
	return recordViews(acct, now, false)
}

// customDomainView is one fixed-subdomain record for /api/me's
// `customDomains`: the state of shortDomainView without the length (an
// unpicked unit has no length, a picked one is just its name).
type customDomainView struct {
	Name           string    `json:"name,omitempty"`
	ExpiresAt      time.Time `json:"expiresAt"`
	Released       bool      `json:"released,omitempty"`
	Renewable      bool      `json:"renewable,omitempty"`
	RenewalOpensAt time.Time `json:"renewalOpensAt,omitzero"`
	Renewing       bool      `json:"renewing,omitempty"`
}

func customDomainViews(acct Account, now time.Time) []customDomainView {
	in := recordViews(acct, now, true)
	out := make([]customDomainView, 0, len(in))
	for _, v := range in {
		out = append(out, customDomainView{
			Name: v.Name, ExpiresAt: v.ExpiresAt, Released: v.Released,
			Renewable: v.Renewable, RenewalOpensAt: v.RenewalOpensAt, Renewing: v.Renewing,
		})
	}
	return out
}

// recordViews lists the account's live records of one kind, soonest expiry
// first: the fixed-subdomain ones when custom is set, the short ones else.
func recordViews(acct Account, now time.Time, custom bool) []shortDomainView {
	out := make([]shortDomainView, 0, len(acct.ShortDomains))
	for _, r := range acct.ShortDomains {
		if r.Custom != custom || !r.live(now) {
			continue
		}
		v := shortDomainView{Len: r.Len, Name: r.Name, ExpiresAt: r.ExpiresAt, Released: r.Released, Renewing: r.RenewUntil.After(now)}
		if opensAt := r.ExpiresAt.Add(-shortDomainRenewWindow); now.Before(opensAt) {
			v.RenewalOpensAt = opensAt
		} else {
			v.Renewable = r.Name != ""
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	return out
}

// reapExpiredShortDomains drops the records past their expiry (and past a
// renewal that was never paid) together with the names they covered. Only
// a record's own name goes - short or fixed: both are held by the record.
// A 4-63 character name the plan quota covers stays: it has no record and
// no expiry to enforce.
func (s *Server) reapExpiredShortDomains(now time.Time) {
	for _, a := range s.accounts.List() {
		if !a.hasLiveShortDomain(now) && len(a.ShortDomains) == 0 {
			continue
		}
		email, key := a.Email, a.APIKey
		var dropped []string
		s.accounts.Mutate(email, func(a *Account) {
			kept := make([]ShortDomain, 0, len(a.ShortDomains))
			for _, r := range a.ShortDomains {
				if r.live(now) {
					kept = append(kept, r)
					continue
				}
				if r.Name != "" {
					dropped = append(dropped, r.Name)
				}
			}
			if len(dropped) > 0 {
				// #203: build a fresh slice, never compact a.Domains in
				// place - Lookup hands out the live *Account, and an
				// in-place rewrite lets concurrent readers observe a torn,
				// shifted domain list.
				keptDomains := make([]string, 0, len(a.Domains))
				for _, d := range a.Domains {
					if !sliceContains(dropped, d) {
						keptDomains = append(keptDomains, d)
					}
				}
				a.Domains = keptDomains
			}
			a.ShortDomains = kept
			// The buyer was a paying customer: keep the account from the
			// free-tier retention sweep once the purchase ran out.
			if !a.hasLiveShortDomain(now) && a.LapsedAt.IsZero() && a.Tier == "free" {
				a.LapsedAt = now
			}
		})
		for _, name := range dropped {
			s.logf("billing: short subdomain %s expired for %s (name released)", name, email)
		}
		// On sale again from this moment: a tunnel still on such a name
		// would keep it registered and keep answering on it.
		s.kickReleasedNames(key, dropped, byeNameExpired)
	}
}

// revokeShortDomainEntitlement drops the record a refunded purchase paid
// for, with its name. An empty receipt matches every record of the account
// (a refund whose order the caller does not know). Only names a record holds
// go: a name the plan quota covers has no record and is not refunded.
func (s *Server) revokeShortDomainEntitlement(email, receipt string) {
	var dropped []string
	found, _ := s.accounts.mutate(email, func(a *Account) {
		kept := make([]ShortDomain, 0, len(a.ShortDomains))
		for _, r := range a.ShortDomains {
			if receipt == "" || sliceContains(r.Receipts, receipt) {
				if r.Name != "" {
					dropped = append(dropped, r.Name)
				}
				continue
			}
			kept = append(kept, r)
		}
		if len(kept) == len(a.ShortDomains) {
			return
		}
		if len(dropped) > 0 {
			keptDomains := make([]string, 0, len(a.Domains))
			for _, d := range a.Domains {
				if !sliceContains(dropped, d) {
					keptDomains = append(keptDomains, d)
				}
			}
			a.Domains = keptDomains
		}
		a.ShortDomains = kept
	})
	if !found {
		return
	}
	s.logf("billing: short-domain entitlement revoked for %s (names released)", email)
	// The names are on sale again from this moment: their tunnels go with
	// the records.
	if a, ok := s.accounts.LookupEmail(email); ok {
		s.kickReleasedNames(a.APIKey, dropped, byeNameRefunded)
	}
}

// What a tunnel reads when the purchased name it serves leaves its owner.
const (
	byeNameRefunded = "purchased subdomain refunded"
	byeNameExpired  = "purchased subdomain expired"
)

// kickReleasedNames closes the account's tunnels on names a purchase no
// longer pays for, after the records are gone. Nothing to do when no name
// was released (an unpicked unit, or a refund that matched no record).
func (s *Server) kickReleasedNames(key string, names []string, reason string) {
	if n := s.kickSessionsByNames(key, names, reason); n > 0 {
		s.logf("billing: closed %d tunnel(s) on a released purchased name (%s)", n, reason)
	}
}
