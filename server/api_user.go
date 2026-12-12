package server

import (
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The companion app's account API: /api/me*, authenticated with the
// account's API key (the same credential the SDK handshakes with). The
// browser portal (/me) is cookie + same-origin bound and HTML-rendering,
// so the app gets a JSON surface instead. No tunnel is ever opened here:
// the app only manages what the account owns (apps/ios/README.md).

// requireAPIKey authenticates with "Authorization: Bearer <key>" (or
// X-API-Key) and returns a snapshot copy, never the live pointer (#4).
func (s *Server) requireAPIKey(w http.ResponseWriter, r *http.Request) (Account, bool) {
	key := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if key == "" {
		key = strings.TrimSpace(r.Header.Get("X-API-Key"))
	}
	if key == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing API key (Authorization: Bearer <key>)"})
		return Account{}, false
	}
	if _, ok := s.accounts.Lookup(key); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
		return Account{}, false
	}
	cp, ok := s.accounts.Snapshot(key)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid API key"})
		return Account{}, false
	}
	return cp, true
}

// handleAPIMe routes /api/me and /api/me/<resource>.
func (s *Server) handleAPIMe(w http.ResponseWriter, r *http.Request) {
	acct, ok := s.requireAPIKey(w, r)
	if !ok {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/me"), "/")
	switch {
	case rest == "":
		s.apiMe(w, r, acct)
	case rest == "tunnels":
		s.apiTunnels(w, r, acct)
	case strings.HasPrefix(rest, "tunnels/") && strings.HasSuffix(rest, "/stats"):
		s.apiTunnelStats(w, r, acct, strings.TrimSuffix(strings.TrimPrefix(rest, "tunnels/"), "/stats"))
	case rest == "stats":
		s.apiStats(w, r, acct)
	case rest == "notifications":
		s.apiNotifications(w, r, acct)
	case rest == "devices":
		s.apiDeviceRegister(w, r, acct)
	case strings.HasPrefix(rest, "devices/"):
		s.apiDeviceRemove(w, r, acct, strings.TrimPrefix(rest, "devices/"))
	case rest == "appstore-token":
		s.apiAppStoreToken(w, r, acct)
	case rest == "key/reset":
		s.apiKeyReset(w, r, acct)
	case rest == "close":
		s.apiCloseTunnels(w, r, acct)
	case rest == "domain/renew":
		s.apiDomainRenew(w, r, acct)
	case rest == "domain":
		s.apiDomain(w, r, acct, "")
	case strings.HasPrefix(rest, "domain/"):
		s.apiDomain(w, r, acct, strings.TrimPrefix(rest, "domain/"))
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown resource"})
	}
}

func (s *Server) requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, method+" only", http.StatusMethodNotAllowed)
	return false
}

// subdomainURL is the public URL of a tunnel subdomain.
func (s *Server) subdomainURL(sub string) string {
	return "https://" + sub + "." + s.cfg.Domain
}

type domainView struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type meLimits struct {
	CustomDomains int   `json:"customDomains"`
	MaxTunnels    int   `json:"maxTunnels"`
	BandwidthMbps int   `json:"bandwidthMbps"`
	TTLSeconds    int64 `json:"ttlSeconds"`
	Paid          bool  `json:"paid"`
}

type meSubscription struct {
	Source      string    `json:"source"` // apple | web | none
	ProductID   string    `json:"productId,omitempty"`
	AutoRenew   bool      `json:"autoRenew"`
	ExpiresAt   time.Time `json:"expiresAt,omitempty"`
	Environment string    `json:"environment,omitempty"`
}

// apiMe is GET /api/me: the account, its plan, limits and domains.
func (s *Server) apiMe(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	tier := s.cfg.Tiers[acct.Tier]
	sub := meSubscription{Source: "none"}
	switch {
	case acct.AppStore != nil && acct.AppStore.OriginalTransactionID != "":
		sub = meSubscription{Source: "apple", ProductID: acct.AppStore.ProductID, AutoRenew: acct.AppStore.AutoRenew, ExpiresAt: acct.ExpiresAt, Environment: acct.AppStore.Environment}
	case acct.Tier != "" && acct.Tier != "free" && acct.ExpiresAt.After(time.Now()):
		sub = meSubscription{Source: "web", ExpiresAt: acct.ExpiresAt}
	}
	resp := map[string]any{
		"email":     acct.Email,
		"name":      acct.Name,
		"provider":  acct.Provider,
		"tier":      acct.Tier,
		"created":   acct.Created,
		"expiresAt": acct.ExpiresAt,
		"lapsedAt":  acct.LapsedAt,
		"domains":   s.domainViews(acct.Domains),
		// The record list is what the app and the portal show (expiry,
		// released names, renewal window); paidShort is the single-record
		// shape that app builds predating the list still read.
		"shortDomains":  shortDomainViews(acct, time.Now()),
		"customDomains": customDomainViews(acct, time.Now()),
		"paidShort":     acct.legacyShortDomain(),
		// Inventory of the 1-3 character names: the Store page shows what is
		// left and stops selling a length at zero (short_domain_stock.go).
		"shortDomainStock": s.shortDomainStockViews(),
		"subscription":     sub,
		"serverVersion":    Version,
	}
	if tier != nil {
		resp["tierName"] = tier.Name
		resp["limits"] = meLimits{
			CustomDomains: tier.CustomDomains, MaxTunnels: tier.MaxTunnels,
			BandwidthMbps: tier.Bandwidth / 1_000_000, TTLSeconds: int64(tier.TTL.Seconds()),
			Paid: acct.Tier != "free",
		}
	} else {
		resp["tierName"] = acct.Tier
	}
	resp["tunnels"] = map[string]int{"active": s.liveTunnels(acct.APIKey), "max": maxTunnels(tier)}
	writeJSON(w, http.StatusOK, resp)
}

// maxTunnels reports the plan's concurrent-tunnel limit (0 = unlimited).
func maxTunnels(tier *Tier) int {
	if tier == nil {
		return 0
	}
	return tier.MaxTunnels
}

func (s *Server) domainViews(domains []string) []domainView {
	out := make([]domainView, 0, len(domains))
	for _, d := range domains {
		out = append(out, domainView{Name: d, URL: s.subdomainURL(d)})
	}
	return out
}

// liveTunnels counts the account's running sessions (same ownership
// match as kickSessionsByAccount: the handshake copy of the key).
func (s *Server) liveTunnels(apiKey string) int {
	n := 0
	for _, sess := range s.reg.Snapshot() {
		if sess.account != nil && sess.account.APIKey == apiKey {
			n++
		}
	}
	return n
}

// tunnelView is one tunnel as the app renders it (live or historical).
type tunnelView struct {
	Subdomain       string           `json:"subdomain"`
	URL             string           `json:"url"`
	Custom          bool             `json:"custom"`
	Live            bool             `json:"live"`
	Started         time.Time        `json:"started"`
	Ended           time.Time        `json:"ended,omitempty"`
	ExpiresAt       time.Time        `json:"expiresAt,omitempty"`
	Reason          string           `json:"reason,omitempty"`
	DurationSeconds int64            `json:"durationSeconds"`
	Requests        int64            `json:"requests"`
	BytesIn         int64            `json:"bytesIn"`
	BytesOut        int64            `json:"bytesOut"`
	Visitors        int              `json:"visitors"`
	Countries       map[string]int64 `json:"countries,omitempty"`
}

func (s *Server) liveView(sess *Session) tunnelView {
	u := sess.usageSnapshot(time.Time{}, "")
	return tunnelView{
		Subdomain: u.Subdomain, URL: u.URL, Custom: u.Custom, Live: true,
		Started: u.Started, ExpiresAt: sess.expires,
		DurationSeconds: int64(time.Since(u.Started).Seconds()),
		Requests:        u.Requests, BytesIn: u.BytesIn, BytesOut: u.BytesOut, Visitors: u.Visitors, Countries: u.Countries,
	}
}

func (s *Server) recordView(u tunnelRecord) tunnelView {
	return tunnelView{
		Subdomain: u.Subdomain, URL: u.URL, Custom: u.Custom,
		Started: u.Started, Ended: u.Ended, Reason: u.Reason,
		DurationSeconds: int64(u.Ended.Sub(u.Started).Seconds()),
		Requests:        u.Requests, BytesIn: u.BytesIn, BytesOut: u.BytesOut, Visitors: u.Visitors, Countries: u.Countries,
	}
}

// apiTunnels is GET /api/me/tunnels: the account's running tunnels with
// live usage counters.
func (s *Server) apiTunnels(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	out := []tunnelView{}
	for _, sess := range s.reg.Snapshot() {
		if sess.account != nil && sess.account.APIKey == acct.APIKey {
			out = append(out, s.liveView(sess))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	writeJSON(w, http.StatusOK, out)
}

// apiTunnelStats is GET /api/me/tunnels/{sub}/stats: the live tunnel (if
// running) plus its recent history and totals.
func (s *Server) apiTunnelStats(w http.ResponseWriter, r *http.Request, acct Account, sub string) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	var live *tunnelView
	if sess := s.reg.Lookup(sub); sess != nil && sess.account != nil && sess.account.APIKey == acct.APIKey {
		v := s.liveView(sess)
		live = &v
	}
	var history []tunnelRecord
	var totals usageTotals
	for _, rec := range s.usage.recent(acct.Email, time.Time{}, 0) {
		if strings.EqualFold(rec.Subdomain, sub) {
			history = append(history, rec)
			totals.add(rec)
		}
	}
	if live != nil {
		totals.Requests += live.Requests
		totals.BytesIn += live.BytesIn
		totals.BytesOut += live.BytesOut
		totals.Visitors += live.Visitors
		totals.Sessions++
	}
	views := make([]tunnelView, 0, len(history))
	for _, h := range history {
		views = append(views, s.recordView(h))
	}
	writeJSON(w, http.StatusOK, map[string]any{"subdomain": sub, "url": s.subdomainURL(sub), "live": live, "history": views, "totals": totals})
}

type tunnelSummary struct {
	Subdomain string `json:"subdomain"`
	Requests  int64  `json:"requests"`
	BytesIn   int64  `json:"bytesIn"`
	BytesOut  int64  `json:"bytesOut"`
	Visitors  int    `json:"visitors"`
	Sessions  int    `json:"sessions"`
	Live      bool   `json:"live"`
}

// apiStats is GET /api/me/stats?days=30: totals over the window (closed
// tunnels from the usage ledger + live counters) and the top subdomains.
func (s *Server) apiStats(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	days := 30
	if v, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && v >= 1 && v <= 90 {
		days = v
	}
	since := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	var totals, liveTotals usageTotals
	bySub := map[string]*tunnelSummary{}
	summary := func(sub string, live bool) *tunnelSummary {
		if b, ok := bySub[sub]; ok {
			return b
		}
		b := &tunnelSummary{Subdomain: sub, Live: live}
		bySub[sub] = b
		return b
	}
	for _, sess := range s.reg.Snapshot() {
		if sess.account == nil || sess.account.APIKey != acct.APIKey {
			continue
		}
		u := sess.usageSnapshot(time.Time{}, "")
		liveTotals.Requests += u.Requests
		liveTotals.BytesIn += u.BytesIn
		liveTotals.BytesOut += u.BytesOut
		liveTotals.Visitors += u.Visitors
		liveTotals.Sessions++
		b := summary(u.Subdomain, true)
		b.Requests, b.BytesIn, b.BytesOut, b.Visitors, b.Sessions = u.Requests, u.BytesIn, u.BytesOut, u.Visitors, 1
	}
	for _, rec := range s.usage.recent(acct.Email, since, 0) {
		totals.add(rec)
		b := summary(rec.Subdomain, false)
		b.Requests += rec.Requests
		b.BytesIn += rec.BytesIn
		b.BytesOut += rec.BytesOut
		b.Visitors += rec.Visitors
		b.Sessions++
	}
	if liveTotals.Sessions > 0 {
		totals.Requests += liveTotals.Requests
		totals.BytesIn += liveTotals.BytesIn
		totals.BytesOut += liveTotals.BytesOut
		totals.Visitors += liveTotals.Visitors
		totals.Sessions += liveTotals.Sessions
	}
	list := make([]tunnelSummary, 0, len(bySub))
	for _, b := range bySub {
		list = append(list, *b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].BytesIn+list[i].BytesOut > list[j].BytesIn+list[j].BytesOut })
	if len(list) > 20 {
		list = list[:20]
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "totals": totals, "live": liveTotals, "tunnels": list})
}

// apiNotifications is GET /api/me/notifications: the in-app history,
// newest first (capped at maxAccountNotifications).
func (s *Server) apiNotifications(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	out := acct.Notifications
	if out == nil {
		out = []UserNotification{}
	}
	writeJSON(w, http.StatusOK, out)
}

// apiDeviceRegister is POST /api/me/devices {token, environment, locale,
// name}: upserts the APNs device token for push notifications.
func (s *Server) apiDeviceRegister(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodPost) {
		return
	}
	var req struct {
		Token       string `json:"token"`
		Environment string `json:"environment"`
		Locale      string `json:"locale"`
		Name        string `json:"name"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.Token = strings.ToLower(strings.TrimSpace(req.Token))
	if raw, err := hex.DecodeString(req.Token); err != nil || len(raw) < 32 || len(raw) > 128 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "device token must be 32-128 bytes of hex"})
		return
	}
	env := strings.ToLower(strings.TrimSpace(req.Environment))
	if env != "sandbox" && env != "production" {
		env = "production"
	}
	req.Locale, req.Name = strings.TrimSpace(req.Locale), strings.TrimSpace(req.Name)
	if len(req.Name) > 80 {
		req.Name = req.Name[:80]
	}
	s.accounts.Mutate(acct.Email, func(a *Account) {
		for i := range a.Devices {
			if a.Devices[i].Token == req.Token {
				a.Devices[i].Environment, a.Devices[i].Locale, a.Devices[i].Name = env, req.Locale, req.Name
				return
			}
		}
		a.Devices = append(a.Devices, Device{Token: req.Token, Environment: env, Locale: req.Locale, Name: req.Name, Registered: time.Now().UTC()})
		if len(a.Devices) > maxAccountDevices {
			a.Devices = a.Devices[len(a.Devices)-maxAccountDevices:]
		}
	})
	s.logf("push: device registered for %s (%s)", acct.Email, env)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// apiDeviceRemove is DELETE /api/me/devices/{token}.
func (s *Server) apiDeviceRemove(w http.ResponseWriter, r *http.Request, acct Account, token string) {
	if !s.requireMethod(w, r, http.MethodDelete) {
		return
	}
	token = strings.ToLower(strings.TrimSpace(token))
	if token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "device token required"})
		return
	}
	s.accounts.Mutate(acct.Email, func(a *Account) {
		kept := a.Devices[:0]
		for _, d := range a.Devices {
			if d.Token != token {
				kept = append(kept, d)
			}
		}
		a.Devices = kept
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// apiAppStoreToken is GET /api/me/appstore-token: the stable UUID the app
// passes as appAccountToken on every StoreKit purchase.
func (s *Server) apiAppStoreToken(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodGet) {
		return
	}
	var token string
	s.accounts.Mutate(acct.Email, func(a *Account) {
		l := appleLink(a)
		if l.AppAccountToken == "" {
			l.AppAccountToken = newAppAccountToken()
		}
		token = l.AppAccountToken
	})
	s.appleAccts.link(acct.Email, token, "")
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// apiKeyReset is POST /api/me/key/reset: rotate the API key, revoke
// browser sessions and kick tunnels authenticated by the old key (same
// semantics as the portal's reset, portal.go).
func (s *Server) apiKeyReset(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodPost) {
		return
	}
	oldKey := acct.APIKey
	key, ok := s.accounts.ResetKey(acct.Email)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "reset failed"})
		return
	}
	s.accounts.Mutate(acct.Email, func(a *Account) { a.SessionEpoch++ })
	s.kickSessionsByAccount(oldKey, "API key reset")
	writeJSON(w, http.StatusOK, map[string]string{"apiKey": key, "message": "API key reset (old key revoked)"})
}

// apiCloseTunnels is POST /api/me/close: close the account's running
// tunnels.
func (s *Server) apiCloseTunnels(w http.ResponseWriter, r *http.Request, acct Account) {
	if !s.requireMethod(w, r, http.MethodPost) {
		return
	}
	n := s.kickSessionsByAccount(acct.APIKey, "closed from the mobile app")
	writeJSON(w, http.StatusOK, map[string]int{"closed": n})
}

// apiDomainRenew is POST /api/me/domain/renew {domain} and its DELETE.
// POST starts the renewal of a short subdomain the account holds: the
// purchase that follows (the StoreKit product of its length) then extends
// the record by a period instead of adding a unit. The window opens
// shortDomainRenewWindow before the expiry - earlier answers 409 with the
// date - and DELETE takes the intent back when the purchase is cancelled.
func (s *Server) apiDomainRenew(w http.ResponseWriter, r *http.Request, acct Account) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "POST or DELETE only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Domain string `json:"domain"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	dom := normalizeSubdomainInput(req.Domain, s.cfg.Domain)
	if dom == "" || !validSubdomain(dom) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a subdomain is required (1-63 characters)"})
		return
	}
	now := time.Now()
	snap, ok := s.accounts.Snapshot(acct.APIKey)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no account"})
		return
	}
	idx, opensAt := snap.shortDomainRenewable(dom, now)
	if idx < 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "short subdomain not found"})
		return
	}
	if r.Method == http.MethodDelete {
		s.accounts.Mutate(acct.Email, func(a *Account) { a.clearShortDomainRenew(dom) })
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "domain": dom})
		return
	}
	if now.Before(opensAt) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":          "the renewal window is not open yet",
			"code":           "short_domain_renew_early",
			"renewalOpensAt": opensAt.UTC().Format(time.RFC3339),
		})
		return
	}
	found, perr := s.accounts.mutate(acct.Email, func(a *Account) {
		// Re-checked under the lock: the record may have changed since the
		// snapshot (renewed, refunded, reaped).
		if i, _ := a.shortDomainRenewable(dom, now); i >= 0 {
			_ = a.markShortDomainRenew(dom, now, shortDomainRenewIntentApp)
		}
	})
	if !found || perr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "renewal could not be started"})
		return
	}
	// The product that renews this record: its own target, which for a
	// fixed subdomain is not derived from the name.
	product := shortDomainProductID(dom)
	if snap.ShortDomains[idx].Custom {
		product = customDomainTarget
	}
	s.logf("billing: %s started a renewal of the short subdomain %s", acct.Email, dom)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"domain":  dom,
		"product": product,
		"message": "renewal started for " + dom,
	})
}

// apiDomain manages custom subdomains: POST /api/me/domain {domain}
// claims one, DELETE /api/me/domain/{domain} releases it. The rules
// (tier quota, short-domain entitlement, collisions) are domainAction's,
// shared with the portal.
func (s *Server) apiDomain(w http.ResponseWriter, r *http.Request, acct Account, path string) {
	switch r.Method {
	case http.MethodPost:
		if path != "" {
			s.domainAction(w, &acct, path, false)
			return
		}
		var req struct {
			Domain string `json:"domain"`
		}
		if err := jsonDecodeBody(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		s.domainAction(w, &acct, req.Domain, false)
	case http.MethodDelete:
		if path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "domain required"})
			return
		}
		s.domainAction(w, &acct, path, true)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "POST or DELETE only", http.StatusMethodNotAllowed)
	}
}
