package server

import (
	"maps"
	"strings"
	"sync"
	"time"
)

// tunnelRecord is one tunnel's usage as the companion app shows it
// (api_user.go). While the tunnel runs the same counters live on Session
// (atomics, see noteVisitor/addBytes); on close the final values are
// copied into a record and kept in the usage ledger.
type tunnelRecord struct {
	Subdomain string           `json:"subdomain"`
	URL       string           `json:"url"`
	Custom    bool             `json:"custom"`
	Started   time.Time        `json:"started"`
	Ended     time.Time        `json:"ended,omitempty"`
	Reason    string           `json:"reason,omitempty"`
	Requests  int64            `json:"requests"`
	BytesIn   int64            `json:"bytesIn"`  // visitor -> tunnel (request bodies)
	BytesOut  int64            `json:"bytesOut"` // tunnel -> visitor (response bodies)
	Visitors  int              `json:"visitors"`
	Countries map[string]int64 `json:"countries,omitempty"`
}

// maxSessionVisitors bounds the distinct-visitor set one tunnel tracks.
const maxSessionVisitors = 5000

// noteVisitor records one served request for the usage stats: a request
// count plus the visitor IP (deduplicated, bounded) and its country. The
// country lookup is the offline ip2region search and is skipped when geo
// is not configured.
func (s *Session) noteVisitor(ip string) {
	s.reqs.Add(1)
	if s.srv == nil || ip == "" {
		return
	}
	s.visMu.Lock()
	defer s.visMu.Unlock()
	if s.visitors == nil {
		s.visitors = map[string]struct{}{}
	}
	if _, seen := s.visitors[ip]; seen || len(s.visitors) >= maxSessionVisitors {
		return
	}
	s.visitors[ip] = struct{}{}
	if s.srv.geo == nil {
		return
	}
	if c := s.srv.geo.lookup(ip); c != "" {
		if country, _, _ := strings.Cut(c, "|"); country != "" {
			if s.countries == nil {
				s.countries = map[string]int64{}
			}
			s.countries[country]++
		}
	}
}

// addBytes meters body bytes forwarded through the tunnel (in = visitor
// to tunnel, out = tunnel to visitor) for the usage stats.
func (s *Session) addBytes(in, out int) {
	if in > 0 {
		s.bytesIn.Add(int64(in))
	}
	if out > 0 {
		s.bytesOut.Add(int64(out))
	}
}

// usageSnapshot copies the session's usage counters into a tunnelRecord.
func (s *Session) usageSnapshot(ended time.Time, reason string) tunnelRecord {
	rec := tunnelRecord{
		Subdomain: s.sub, URL: s.url, Custom: s.custom, Started: s.started,
		Ended: ended, Reason: reason,
		Requests: s.reqs.Load(), BytesIn: s.bytesIn.Load(), BytesOut: s.bytesOut.Load(),
	}
	s.visMu.Lock()
	rec.Visitors = len(s.visitors)
	if len(s.countries) > 0 {
		rec.Countries = maps.Clone(s.countries)
	}
	s.visMu.Unlock()
	return rec
}

// usageTotals sums tunnelRecords for the stats endpoints.
type usageTotals struct {
	Requests int64 `json:"requests"`
	BytesIn  int64 `json:"bytesIn"`
	BytesOut int64 `json:"bytesOut"`
	Visitors int   `json:"visitors"`
	Sessions int   `json:"sessions"`
}

func (t *usageTotals) add(r tunnelRecord) {
	t.Requests += r.Requests
	t.BytesIn += r.BytesIn
	t.BytesOut += r.BytesOut
	t.Visitors += r.Visitors
	t.Sessions++
}

// usageLedger keeps the last maxPer closed-tunnel records per account in
// memory so /api/me/stats can total over recent history. It is a cache,
// not a system of record: the session ledger (PG) remains the audit trail
// and a restart starts the window empty.
type usageLedger struct {
	mu     sync.Mutex
	byUser map[string][]tunnelRecord
	maxPer int
}

func newUsageLedger(maxPer int) *usageLedger {
	if maxPer <= 0 {
		maxPer = 100
	}
	return &usageLedger{byUser: map[string][]tunnelRecord{}, maxPer: maxPer}
}

// record adds rec under email (newest first), trimmed to maxPer.
func (l *usageLedger) record(email string, rec tunnelRecord) {
	if l == nil || email == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	list := append([]tunnelRecord{rec}, l.byUser[email]...)
	if len(list) > l.maxPer {
		list = list[:l.maxPer]
	}
	l.byUser[email] = list
}

// recent returns the records for email that ended at or after since (zero
// = all), newest first, at most max (<= 0 = no limit).
func (l *usageLedger) recent(email string, since time.Time, max int) []tunnelRecord {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []tunnelRecord{}
	for _, r := range l.byUser[email] {
		if !since.IsZero() && r.Ended.Before(since) {
			continue
		}
		out = append(out, r)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}
