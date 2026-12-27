package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// registerLimiter is a tiny per-IP limiter for the public register endpoint.
type registerLimiter struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

var regLimiter = &registerLimiter{seen: make(map[string]time.Time)}

// regLimiterFor returns this server's throttle bucket, falling back to the
// package default for hand-built Servers (tests) so the endpoint never runs
// unthrottled.
func (s *Server) regLimiterFor() *registerLimiter {
	if s.regLimiter != nil {
		return s.regLimiter
	}
	return regLimiter
}

func (l *registerLimiter) allow(ip string, every time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if t, ok := l.seen[ip]; ok && now.Sub(t) < every {
		return false
	}
	l.seen[ip] = now
	if len(l.seen) > 10000 {
		l.seen = make(map[string]time.Time)
	}
	return true
}

func (s *Server) buildAdmin() {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/stats", s.adminAuthOptional(s.handleStats))
	mux.HandleFunc("/admin/accounts", s.adminAuth(s.handleAdminAccounts))
	mux.HandleFunc("/admin/accounts/", s.adminAuth(s.handleAdminAccountDelete))
	s.adminHandler = mux
}

// #295: admin-token brute-force cooldown. Tunables are vars so tests can
// shrink the window.
var (
	adminMaxFails     = 5
	adminFailCooldown = time.Minute
)

type adminFailState struct {
	fails        int
	blockedUntil time.Time
}

func (s *Server) adminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Fail closed: an unconfigured AdminToken disables the admin API
		// entirely (previously any caller passed when the token was unset).
		if s.cfg.AdminToken == "" {
			http.Error(w, "admin API disabled: set -admin-token", http.StatusServiceUnavailable)
			return
		}
		// #295: brute-force cooldown - after adminMaxFails bad tokens from
		// one IP, every attempt (right or wrong) waits out the cooldown.
		ip := remoteIP(r)
		if s.adminBlocked(ip) {
			http.Error(w, "too many failures; try later", http.StatusTooManyRequests)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Token")), []byte(s.cfg.AdminToken)) != 1 {
			s.adminRecordFail(ip)
			s.logf("admin: auth FAILED %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		s.adminClearFails(ip)
		next(w, r)
	}
}

// adminBlocked reports whether ip is serving an admin-token cooldown (#295).
// Shared by the JSON admin API and the web console login.
func (s *Server) adminBlocked(ip string) bool {
	s.adminFailsMu.Lock()
	defer s.adminFailsMu.Unlock()
	st := s.adminFails[ip]
	return st != nil && time.Now().Before(st.blockedUntil)
}

// adminRecordFail counts one bad admin token for ip and starts the cooldown
// once adminMaxFails is reached. #321 LOW6: the table is bounded - its keys
// are attacker-controlled, so stale entries are pruned past a floor.
func (s *Server) adminRecordFail(ip string) {
	now := time.Now()
	s.adminFailsMu.Lock()
	defer s.adminFailsMu.Unlock()
	if len(s.adminFails) > 4096 {
		for k2, st2 := range s.adminFails {
			if now.After(st2.blockedUntil) {
				delete(s.adminFails, k2)
			}
		}
	}
	if s.adminFails[ip] == nil {
		s.adminFails[ip] = &adminFailState{}
	}
	st := s.adminFails[ip]
	if now.After(st.blockedUntil) && st.blockedUntil != (time.Time{}) {
		st.fails = 0 // cooldown served, start a fresh window
	}
	st.fails++
	if st.fails >= adminMaxFails {
		st.blockedUntil = now.Add(adminFailCooldown)
	}
}

// adminClearFails resets ip's failure counter after a good token.
func (s *Server) adminClearFails(ip string) {
	s.adminFailsMu.Lock()
	delete(s.adminFails, ip)
	s.adminFailsMu.Unlock()
}

// adminAuthOptional guards read-only ops routes (/stats): it enforces the
// token when one is configured, and when AdminToken is unset it only serves
// loopback callers, so `curl 127.0.0.1:9090/stats` keeps working. Mutating
// admin routes use adminAuth, which fails closed.
//
// #228: /stats answers with every tunnel's subdomain, account email and client
// IP. Leaving it open to any peer whenever a token was unset turned the shipped
// docker-compose (which binds -admin-addr=:9090 and publishes 20381-20383 on
// the host) into an unauthenticated census endpoint, so the no-token case is
// now loopback-only rather than open.
func (s *Server) adminAuthOptional(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminToken == "" {
			if isLoopbackRemoteAddr(r.RemoteAddr) {
				next(w, r)
				return
			}
			http.Error(w, "stats disabled for remote callers: set -admin-token", http.StatusServiceUnavailable)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Admin-Token")), []byte(s.cfg.AdminToken)) != 1 {
			s.logf("admin: auth FAILED %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// isLoopbackRemoteAddr reports whether the peer address (host:port) is on the
// loopback interface. Anything unparsable is treated as remote: fail closed.
func isLoopbackRemoteAddr(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type tunnelStat struct {
	Subdomain string `json:"subdomain"`
	Hostname  string `json:"hostname"`
	URL       string `json:"url"`
	Plan      string `json:"plan"`
	Custom    bool   `json:"custom"`
	Account   string `json:"account,omitempty"`
	RemoteIP  string `json:"remoteIp"`
	Streams   int    `json:"streams"`
	ExpiresAt int64  `json:"expiresAt,omitempty"`
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.statsJSON())
}

// statsJSON builds the /stats payload; the web admin overview reads the same
// numbers instead of keeping a second source of truth.
func (s *Server) statsJSON() map[string]any {
	sessions := s.reg.Snapshot()
	tunnels := make([]tunnelStat, 0, len(sessions))
	for _, sess := range sessions {
		acct := ""
		if sess.account != nil {
			acct = sess.account.Email
		}
		tunnels = append(tunnels, tunnelStat{
			Subdomain: sess.sub,
			Hostname:  sess.hostname,
			URL:       sess.url,
			Plan:      sess.tier.Name,
			Custom:    sess.custom,
			Account:   acct,
			RemoteIP:  sess.ip,
			Streams:   sess.streamCount(),
			ExpiresAt: expiresUnix(sess.expires),
		})
	}
	return map[string]any{
		"cluster": func() map[string]any {
			m := map[string]any{"mode": "single"}
			if s.router != nil {
				owned := 0
				if mr, ok := s.router.(*meshRouter); ok {
					mr.mu.RLock()
					owned = len(mr.ours)
					known := len(mr.owner)
					mr.mu.RUnlock()
					m["mode"] = "mesh"
					m["owned"] = owned
					m["remoteKnown"] = known
					m["peers"] = len(mr.ml.Members())
				}
				if sr, ok := s.router.(*stickyRouter); ok {
					sr.mu.RLock()
					owned = len(sr.ours)
					sr.mu.RUnlock()
					m["mode"] = "sticky"
					m["owned"] = owned
				}
			}
			if _, isMem := s.counter.(*memCounter); !isMem {
				m["counter"] = "redis"
			}
			if _, isJSON := s.accounts.(*AccountStore); !isJSON {
				m["store"] = "postgres"
			}
			return m
		}(),
		"billing": map[string]any{
			"stripe":    s.billing.StripeSecretKey != "",
			"paypal":    s.billing.PayPalClientID != "",
			"paypalEnv": s.billing.PayPalEnv,
		}, "uptime": time.Since(s.metrics.startedAt).Round(time.Second).String(),
		"activeTunnels": s.reg.Count(),
		"tunnelsTotal":  s.metrics.tunnelsTotal.Load(),
		"requestsTotal": s.metrics.requestsTotal.Load(),
		"bytesIn":       s.metrics.bytesIn.Load(),
		"bytesOut":      s.metrics.bytesOut.Load(),
		// Session ledger (#407): mode + counters. Always present ("off" when
		// no DSN) so dashboards never see a missing series.
		"ledger_mode":         s.ledger.mode(),
		"ledger_failed_total": s.ledger.failedTotal(),
		"ledger_reconnects":   s.ledger.reconnectsTotal(),
		// Build identity + hello.version gate (Config.ClientVersionLag; -1 = off).
		"server_version":     Version,
		"client_version_lag": s.cfg.ClientVersionLag,
		"tunnels":            tunnels,
	}
}

// validAccountEmail applies the handleRegister email rules (#368):
// exactly one @, a local part and domain, no control characters or
// whitespace, and the RFC 5321 254-byte total limit.
func validAccountEmail(email string) bool {
	if email == "" || len(email) > 254 {
		return false
	}
	if strings.Count(email, "@") != 1 {
		return false
	}
	local, domain, _ := strings.Cut(email, "@")
	if local == "" || domain == "" || !strings.Contains(domain, ".") {
		return false
	}
	for i := 0; i < len(email); i++ {
		c := email[i]
		if c <= ' ' || c == 0x7f {
			return false // control characters and whitespace
		}
	}
	return true
}

// createAccountChecked mints an account only for emails that pass the ONE
// shared validator (#386): the public register endpoint, the admin API and
// the OAuth claim path all funnel through here, so no path can mint an
// email another path would reject.
func (s *Server) createAccountChecked(email, tier string) (*Account, error) {
	if !validAccountEmail(email) {
		return nil, fmt.Errorf("invalid account email %q", email)
	}
	return s.accounts.Create(email, tier)
}

func (s *Server) handleAdminAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		type acct struct {
			Email   string    `json:"email"`
			Tier    string    `json:"tier"`
			Created time.Time `json:"created"`
		}
		out := make([]acct, 0)
		for _, a := range s.accounts.List() {
			out = append(out, acct{Email: a.Email, Tier: a.Tier, Created: a.Created})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	case http.MethodPost:
		var req struct {
			Email string `json:"email"`
			Tier  string `json:"tier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Tier == "" {
			req.Tier = s.cfg.DefaultPaidTier
		}
		if _, ok := s.cfg.Tiers[req.Tier]; !ok {
			http.Error(w, "unknown tier", http.StatusBadRequest)
			return
		}
		// #353/#368: normalize + validate the address the same way
		// handleRegister does - lowercase/trim, refuse control characters
		// and multi-@ junk, and cap at 254 (an un-reachable or spoofed
		// account email can never receive a key).
		req.Email = strings.ToLower(strings.TrimSpace(req.Email))
		if !validAccountEmail(req.Email) {
			http.Error(w, "valid email required", http.StatusBadRequest)
			return
		}
		a, err := s.createAccountChecked(req.Email, req.Tier)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"apiKey": a.APIKey, "tier": a.Tier})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAdminAccountDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/admin/accounts/")
	// #350: cascade-close the account's live tunnels (reason readable).
	s.kickSessionsByAccount(key, "account deleted")
	if err := s.accounts.DeleteWithError(key); err != nil {
		if errors.Is(err, errAccountNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
		} else {
			// #366: the account would resurrect after restart.
			http.Error(w, "delete failed; may reappear after restart", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- public registration API ---------------------------------------------------

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ip := remoteIP(r)
	if !s.regLimiterFor().allow(ip, time.Minute) {
		http.Error(w, "too many registrations, retry later", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Email string `json:"email"`
		Tier  string `json:"tier"`
	}
	// #193: every other public endpoint bounds its body; register is
	// unauthenticated, so an unbounded read here is a cheap memory-exhaustion
	// vector. 8 KiB is far beyond any legitimate {email, tier} payload.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email)) // match the OAuth paths: Bob@x.com == bob@x.com
	// #386: the register path and the admin path MUST share one validator -
	// the previous inline check (contains @ + <=254) let the public endpoint
	// mint multi-@ / control-char / dotless-domain accounts the admin API
	// rejects, and the dirty emails surfaced on tap buttons.
	if !validAccountEmail(req.Email) {
		http.Error(w, "invalid email", http.StatusBadRequest)
		return
	}
	// SECURITY: /api/register is public and unauthenticated. It may only mint
	// free-tier accounts - paid tiers must go through the billing checkout
	// (/api/billing/checkout), which verifies payment before activation.
	if req.Tier != "" && req.Tier != "free" {
		http.Error(w, `{"error":"paid tiers require checkout","hint":"subscribe at /pricing"}`, http.StatusPaymentRequired)
		return
	}
	req.Tier = "free"
	tier, ok := s.cfg.Tiers[req.Tier]
	if !ok {
		http.Error(w, "unknown tier", http.StatusBadRequest)
		return
	}
	a, err := s.accounts.Create(req.Email, req.Tier)
	if err != nil {
		if errors.Is(err, ErrEmailTaken) {
			http.Error(w, "email already registered", http.StatusConflict)
			return
		}
		s.logf("register: create account: %v", err)
		http.Error(w, "registration failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"apiKey": a.APIKey,
		"email":  a.Email,
		"tier":   a.Tier,
		"plan": map[string]any{
			"name":          tier.Name,
			"ttlHours":      tier.TTL.Hours(), // a fraction for the free tier (2.5)
			"ttlMinutes":    int(tier.TTL.Minutes()),
			"customDomains": tier.CustomDomains,
			"bandwidthMbps": tier.Bandwidth / 1_000_000,
		},
	})
}

func (s *Server) handleTiers(w http.ResponseWriter, _ *http.Request) {
	out := make([]map[string]any, 0, len(s.cfg.Tiers))
	for id, t := range s.cfg.Tiers {
		out = append(out, map[string]any{
			"id":            id,
			"name":          t.Name,
			"ttlHours":      t.TTL.Hours(), // a fraction for the free tier (2.5)
			"ttlMinutes":    int(t.TTL.Minutes()),
			"customDomains": t.CustomDomains,
			"bandwidthMbps": t.Bandwidth / 1_000_000,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
