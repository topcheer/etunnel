package server

import (
	"errors"
	"strconv"
	"time"
)

// Inventory of the premium short subdomains (1-3 characters).
//
// The supply is finite by construction - there are only so many names of a
// given length - so a length has to stop selling before its last name is
// taken: a sold-out length answers "sold out" at checkout and at redemption
// instead of taking money for a name that can never be registered.
//
//	sellable(len)  = supply(len) - the names the service keeps
//	                 (reserved_names.go)
//	taken(len)     = sellable names of that length registered on any account
//	                 + sellable names a live short-domain record still
//	                   binds after its owner removed them (kept for the
//	                   owner until the expiry)
//	                 + live records of that length whose name is not
//	                   picked yet (a paid reservation: whoever paid must
//	                   always find a free name)
//	remaining(len) = sellable(len) - taken(len)
////
// One purchase is one unit: the entitlement registers exactly ONE name
// (ShortDomain.Name), so stock cannot be drained by a single buyer.

// shortDomainSupply is the number of valid subdomains of length n. A name
// is [a-z0-9-] with no leading or trailing hyphen (validSubdomain), so the
// first and last character have 36 choices and every middle one 37:
// 36 one-character, 1296 two-character, 47952 three-character names.
func shortDomainSupply(n int) int {
	supply := 1
	for i := 0; i < n; i++ {
		if i == 0 || i == n-1 {
			supply *= 36
		} else {
			supply *= 37
		}
	}
	return supply
}

// shortDomainSellable is how many names of length n can ever be sold: every
// valid name minus the ones the service keeps (reserved_names.go).
func shortDomainSellable(n int) int {
	if n >= 1 && n <= 3 {
		return shortDomainSupply(n) - len(reservedShortNamesOf[n])
	}
	return shortDomainSupply(n)
}

// shortStockTaken counts the short-domain units taken per length over the
// store's accounts - sellable names only, since a kept one was never part
// of the pool. The caller holds the store lock.
func shortStockTaken(accounts map[string]*Account, now time.Time) map[int]int {
	taken := map[int]int{}
	for _, a := range accounts {
		// Names the account holds, in use or reserved: counted once each.
		names := map[string]struct{}{}
		for _, d := range a.Domains {
			if n := len(d); n >= 1 && n <= 3 {
				names[d] = struct{}{}
			}
		}
		unpicked := map[int]int{}
		for i := range a.ShortDomains {
			r := &a.ShortDomains[i]
			// A fixed-subdomain unit (4-63 characters) is not short stock.
			if r.Custom || !r.live(now) {
				continue // expired: back in the pool
			}
			if r.Name != "" {
				names[r.Name] = struct{}{}
			} else if !r.Released {
				unpicked[r.Len]++ // bought, name not picked yet
			}
		}
		for name := range names {
			if reservedSubdomain(name) {
				continue // kept by the service: never part of the sellable pool
			}
			taken[len(name)]++
		}
		for n, c := range unpicked {
			taken[n] += c
		}
	}
	return taken
}

// shortStockRemaining is how many units of length n are still free among
// these accounts: the sellable names minus the taken ones. The caller holds
// the store lock (both stores' sold-out gates run on it).
func shortStockRemaining(accounts map[string]*Account, n int, now time.Time) int {
	return shortDomainSellable(n) - shortStockTaken(accounts, now)[n]
}

// shortStockFits reports whether a new unit of length n fits in the
// remaining units of that length.
func shortStockFits(a *Account, n, remaining int, now time.Time) bool {
	return remaining > 0
}

// shortDomainStockView is one length's inventory as /api/me reports it to
// the app (the Store page shows what is left and stops selling at zero).
type shortDomainStockView struct {
	Total     int `json:"total"`
	Remaining int `json:"remaining"`
}

// shortDomainStockViews is the current inventory of all three lengths.
func (s *Server) shortDomainStockViews() map[string]shortDomainStockView {
	taken := s.accounts.ShortStock(time.Now())
	out := make(map[string]shortDomainStockView, 3)
	for n := 1; n <= 3; n++ {
		// total is every name of the length (what the Store page calls the
		// supply); remaining is what can still be bought - a kept name was
		// never for sale.
		out[strconv.Itoa(n)] = shortDomainStockView{Total: shortDomainSupply(n), Remaining: max(0, shortDomainSellable(n)-taken[n])}
	}
	return out
}

// shortDomainRemaining is the number of names of length n not taken yet.
func (s *Server) shortDomainRemaining(n int) int {
	return max(0, shortDomainSellable(n)-s.accounts.ShortStock(time.Now())[n])
}

// logShortDomainStock prints the inventory at startup (operations: the
// 1-character tier has only a few dozen units, so its level is worth a
// glance).
func (s *Server) logShortDomainStock() {
	stock := s.shortDomainStockViews()
	s.logf("billing: short-domain stock: 1-char %d/%d left, 2-char %d/%d left, 3-char %d/%d left",
		stock["1"].Remaining, stock["1"].Total, stock["2"].Remaining, stock["2"].Total, stock["3"].Remaining, stock["3"].Total)
}

// errShortDomainSoldOut is returned when every name of a length is taken:
// the purchase is NOT consumed, so the provider retries (Apple re-sends the
// notification and the app re-sends the unfinished transaction) and it is
// applied as soon as a name is released.
var errShortDomainSoldOut = errors.New("etunnel: short subdomain length sold out")
