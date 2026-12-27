package server

// Web admin console: the browser counterpart of the Telegram admin bot and
// the loopback JSON admin API (admin.go).
//
// It is served on the base domain under /admin and is OFF by default:
//   - enabled with -admin-web (ETUNNEL_ADMIN_WEB=1) and needs -admin-token;
//   - reachable only from loopback and the -admin-allow-ips networks. The
//     socket address is the ONLY source of truth (forwarded headers are
//     ignored) and every non-allowed source gets a plain 404, never a hint
//     that the console exists.
//
// Sessions are stateless HMAC cookies keyed off the admin token: rotating
// the token logs every browser out. Every state-changing post is guarded by
// the SameSite=Strict cookie plus a same-origin Origin/Referer check
// (requireSameOrigin, the same rule the portal uses). Every action lands in
// an in-memory audit ring shown on /admin/audit.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	adminCookieName   = "et_admin"
	adminSessionTTL   = 12 * time.Hour
	adminAuditCap     = 500
	adminFlashMaxLen  = 300
	adminFormMaxBytes = 16 << 10
)

// ParseAdminAllowIPs parses the -admin-allow-ips value: a comma (or space,
// semicolon, newline) separated list of bare IPs and CIDR prefixes. Bare
// addresses become /32 (IPv4) or /128 (IPv6). An empty string yields an empty
// list (loopback only).
func ParseAdminAllowIPs(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == ';' || r == '\n' || r == '\r'
	})
	for _, f := range fields {
		if strings.Contains(f, "/") {
			p, err := netip.ParsePrefix(f)
			if err != nil {
				return nil, fmt.Errorf("admin allow-list: %q: %w", f, err)
			}
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("admin allow-list: %q: %w", f, err)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// --- audit ring ---------------------------------------------------------------

type adminAuditEntry struct {
	Time   time.Time
	IP     string
	Action string
	Target string
	Detail string
	OK     bool
}

func (s *Server) adminAuditAdd(ip, action, target, detail string, ok bool) {
	if len(detail) > adminFlashMaxLen {
		detail = detail[:adminFlashMaxLen] + "..."
	}
	// Journal line first: the ring is in-memory, the journal is the durable
	// trace of what an operator did and from where.
	s.logf("admin web: %s from %s ok=%v target=%q detail=%q", action, ip, ok, target, detail)
	s.adminAuditMu.Lock()
	defer s.adminAuditMu.Unlock()
	s.adminAudit = append(s.adminAudit, adminAuditEntry{
		Time: time.Now().UTC(), IP: ip, Action: action, Target: target, Detail: detail, OK: ok,
	})
	if n := len(s.adminAudit); n > adminAuditCap {
		s.adminAudit = append(s.adminAudit[:0], s.adminAudit[n-adminAuditCap:]...)
	}
}

// adminAuditList returns the newest entries first, at most limit.
func (s *Server) adminAuditList(limit int) []adminAuditEntry {
	s.adminAuditMu.Lock()
	defer s.adminAuditMu.Unlock()
	if limit <= 0 || limit > len(s.adminAudit) {
		limit = len(s.adminAudit)
	}
	out := make([]adminAuditEntry, 0, limit)
	for i := len(s.adminAudit) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.adminAudit[i])
	}
	return out
}

// --- source IP gate -------------------------------------------------------------

// adminClientIP is the socket peer of r; forwarded headers are deliberately
// ignored so the allow-list cannot be spoofed with X-Forwarded-For.
func adminClientIP(r *http.Request) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

func (s *Server) adminIPAllowed(ip netip.Addr) bool {
	if ip.IsLoopback() {
		return true
	}
	for _, p := range s.cfg.AdminAllowIPs {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// adminWebGate wraps every /admin route: disabled or non-allowed source gets
// a plain 404, and nothing under /admin is ever cached.
func (s *Server) adminWebGate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !s.cfg.AdminWeb {
			http.NotFound(w, r)
			return
		}
		ip, ok := adminClientIP(r)
		if !ok || !s.adminIPAllowed(ip) {
			http.NotFound(w, r)
			return
		}
		next(w, r)
	}
}

// adminAllowListStrings is the configured allow-list for display.
func (s *Server) adminAllowListStrings() []string {
	out := make([]string, 0, len(s.cfg.AdminAllowIPs))
	for _, p := range s.cfg.AdminAllowIPs {
		out = append(out, p.String())
	}
	return out
}

// --- sessions -------------------------------------------------------------------

// adminSessionKey derives the cookie-signing key from the admin token, so
// rotating the token invalidates every outstanding console session.
func (s *Server) adminSessionKey() []byte {
	sum := sha256.Sum256([]byte("etunnel-admin-session-v1|" + s.cfg.AdminToken))
	return sum[:]
}

func (s *Server) adminSessionValue(exp int64) string {
	mac := hmacStr(s.adminSessionKey(), fmt.Sprintf("admin-session-v1|%d", exp))
	return fmt.Sprintf("%d|%s", exp, mac)
}

func (s *Server) adminAuthed(r *http.Request) bool {
	if s.cfg.AdminToken == "" {
		return false
	}
	c, err := r.Cookie(adminCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	expStr, mac, ok := strings.Cut(c.Value, "|")
	if !ok {
		return false
	}
	exp, err := parseInt64(expStr)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	return hmacEqual(hmacStr(s.adminSessionKey(), fmt.Sprintf("admin-session-v1|%d", exp)), mac)
}

func (s *Server) adminSetSession(w http.ResponseWriter) {
	exp := time.Now().Add(adminSessionTTL).Unix()
	http.SetCookie(w, &http.Cookie{
		Name: adminCookieName, Value: s.adminSessionValue(exp), Path: "/admin",
		HttpOnly: true, Secure: s.cfg.TLS.Mode != TLSModeHTTP,
		SameSite: http.SameSiteStrictMode, MaxAge: int(adminSessionTTL.Seconds()),
	})
}

func (s *Server) adminClearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: adminCookieName, Value: "", Path: "/admin",
		HttpOnly: true, Secure: s.cfg.TLS.Mode != TLSModeHTTP,
		SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
}

// --- routing ----------------------------------------------------------------------

// registerAdminWeb mounts the console on the main mux (base domain only: the
// mux is only reached through routeByHost for the base host, so tunnel
// subdomains keep their own /admin).
func (s *Server) registerAdminWeb(mux *http.ServeMux) {
	allow := "loopback only"
	if l := s.adminAllowListStrings(); len(l) > 0 {
		allow = "loopback + " + strings.Join(l, ", ")
	}
	s.logf("admin: web console enabled at /admin (%s)", allow)
	reg := func(path string, h http.HandlerFunc) { mux.HandleFunc(path, s.adminWebGate(h)) }
	reg("/admin", s.adminPageOverview)
	reg("/admin/login", s.adminPageLogin)
	reg("/admin/logout", s.adminActionLogout)
	reg("/admin/tunnels", s.adminPageTunnels)
	reg("/admin/kick", s.adminActionKick)
	reg("/admin/accounts", s.adminPageAccounts)
	reg("/admin/account", s.adminPageAccount)
	reg("/admin/account/create", s.adminActionAccountCreate)
	reg("/admin/account/tier", s.adminActionAccountTier)
	reg("/admin/account/delete", s.adminActionAccountDelete)
	reg("/admin/account/reveal", s.adminActionAccountReveal)
	reg("/admin/bursts", s.adminPageBursts)
	reg("/admin/unthrottle", s.adminActionUnthrottle)
	reg("/admin/history", s.adminPageHistory)
	reg("/admin/billing", s.adminPageBilling)
	reg("/admin/tiers", s.adminPageTiers)
	reg("/admin/audit", s.adminPageAudit)
	reg("/admin/system", s.adminPageSystem)
}

// --- rendering helpers -------------------------------------------------------------

func (s *Server) adminData(r *http.Request, title, active string, extra map[string]any) map[string]any {
	m := map[string]any{
		"Title": title, "Active": active, "Version": Version, "Domain": s.cfg.Domain,
		"Now": time.Now().UTC().Format("2006-01-02 15:04:05 UTC"), "Authed": s.adminAuthed(r),
		"Logo": template.HTML(logoMark),
	}
	if f := r.URL.Query().Get("m"); f != "" {
		if len(f) > adminFlashMaxLen {
			f = f[:adminFlashMaxLen] + "..."
		}
		m["Flash"] = f
		m["FlashErr"] = r.URL.Query().Get("e") == "1"
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func (s *Server) adminRenderCode(w http.ResponseWriter, code int, page string, data map[string]any) {
	t := adminPageTemplates[page]
	if t == nil {
		http.Error(w, "no such page", http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		s.logf("admin web: render %s: %v", page, err)
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) adminRender(w http.ResponseWriter, page string, data map[string]any) {
	s.adminRenderCode(w, http.StatusOK, page, data)
}

func (s *Server) adminToLogin(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// adminRedirect is the POST-redirect-GET helper: the message rides in ?m=
// (and ?e=1 for errors) so a refresh never resubmits the form.
func (s *Server) adminRedirect(w http.ResponseWriter, r *http.Request, path, msg string, isErr bool) {
	if msg != "" {
		q := url.Values{}
		q.Set("m", msg)
		if isErr {
			q.Set("e", "1")
		}
		path += "?" + q.Encode()
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// adminPageGuard enforces GET/HEAD + session for read pages.
func (s *Server) adminPageGuard(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !s.adminAuthed(r) {
		s.adminToLogin(w, r)
		return false
	}
	return true
}

// adminActionGuard enforces POST + session + same-origin for actions.
func (s *Server) adminActionGuard(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !s.adminAuthed(r) {
		s.adminToLogin(w, r)
		return false
	}
	if !s.requireSameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, adminFormMaxBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) adminIPString(r *http.Request) string {
	if ip, ok := adminClientIP(r); ok {
		return ip.String()
	}
	return ""
}

// --- login / logout ------------------------------------------------------------------

func (s *Server) adminPageLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if s.adminAuthed(r) {
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
		s.adminRender(w, "login", s.adminData(r, "Sign in", "login", nil))
	case http.MethodPost:
		s.adminLoginPost(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) adminLoginPost(w http.ResponseWriter, r *http.Request) {
	if !s.requireSameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, adminFormMaxBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	ip := s.adminIPString(r)
	if s.adminBlocked(ip) {
		s.adminAuditAdd(ip, "login", "", "throttled", false)
		s.adminRenderCode(w, http.StatusTooManyRequests, "login",
			s.adminData(r, "Sign in", "login", map[string]any{"Error": "Too many failed attempts. Wait a minute and try again."}))
		return
	}
	tok := r.PostForm.Get("token")
	if subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.AdminToken)) != 1 {
		s.adminRecordFail(ip)
		s.adminAuditAdd(ip, "login", "", "bad token", false)
		s.adminRenderCode(w, http.StatusUnauthorized, "login",
			s.adminData(r, "Sign in", "login", map[string]any{"Error": "Invalid admin token."}))
		return
	}
	s.adminClearFails(ip)
	s.adminSetSession(w)
	s.adminAuditAdd(ip, "login", "", "ok", true)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminActionLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireSameOrigin(r) {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if s.adminAuthed(r) {
		s.adminAuditAdd(s.adminIPString(r), "logout", "", "", true)
	}
	s.adminClearSession(w)
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// --- data view types -----------------------------------------------------------------

type adminTunnelRow struct {
	Subdomain string
	Hostname  string
	URL       string
	Plan      string
	Custom    bool
	Account   string
	RemoteIP  string
	Geo       string
	Streams   int
	ExpiresAt int64
}

type adminAccountRow struct {
	Email   string
	Tier    string
	Created string
	Expires string
	Live    int
	Short   int
}

type adminBurstRow struct {
	Prefix string
	Count  int
	LastIP string
	Last   time.Time
}

type adminTierRow struct {
	ID            string
	Name          string
	TTL           string
	Bandwidth     string
	CustomDomains int
	MaxTunnels    int
	Rank          int
}

type adminAccountDetail struct {
	Email       string
	Tier        string
	Created     string
	Expires     string
	Provider    string
	Source      string
	APIKey      string `json:"-"` // never marshaled; rendered only after an audited reveal
	Revealed    bool
	LiveTunnels []adminTunnelRow
	Domains     []string
	ShortCount  int
	Passkeys    int
	AppStore    string
}

type adminHistoryIP struct {
	IP    string
	Count int
}

type adminOverview struct {
	Uptime           string
	ServerVersion    string
	ActiveTunnels    int
	TunnelsTotal     int64
	RequestsTotal    int64
	BytesIn          int64
	BytesOut         int64
	Accounts         int
	ClientLag        int
	ClusterMode      string
	ClusterOwned     string
	ClusterRemote    string
	ClusterPeers     string
	Counter          string
	Store            string
	LedgerMode       string
	LedgerReconnects int64
	LedgerFailed     int64
	StripeOn         bool
	PayPalOn         bool
	PayPalEnv        string
	AppStoreOn       bool
	PartnerOn        bool
	GeoOn            bool
	InterstitialOn   bool
}

func adminAnyInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}

func adminAnyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func adminAnyBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func (s *Server) adminTunnelRows() []adminTunnelRow {
	sessions := s.reg.Snapshot()
	rows := make([]adminTunnelRow, 0, len(sessions))
	for _, sess := range sessions {
		row := adminTunnelRow{
			Subdomain: sess.sub, Hostname: sess.hostname, URL: sess.url,
			Plan: sess.tier.Name, Custom: sess.custom,
			RemoteIP: sess.ip, Streams: sess.streamCount(),
		}
		if sess.account != nil {
			row.Account = sess.account.Email
		}
		if !sess.expires.IsZero() {
			row.ExpiresAt = sess.expires.Unix()
		}
		if sess.ip != "" {
			row.Geo = strings.TrimSpace(s.geoSuffix(sess.ip))
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Subdomain < rows[j].Subdomain })
	return rows
}

func (s *Server) adminLiveByEmail() map[string]int {
	m := map[string]int{}
	for _, sess := range s.reg.Snapshot() {
		if sess.account != nil {
			m[sess.account.Email]++
		}
	}
	return m
}

// adminTierIDs lists tier IDs best-first by rank (paid tiers before free,
// ties alphabetical). includeFree controls whether "free" is offered.
func (s *Server) adminTierIDs(includeFree bool) []string {
	ids := make([]string, 0, len(s.cfg.Tiers))
	for id := range s.cfg.Tiers {
		if id == "free" && !includeFree {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ri, rj := 0, 0
		if t := s.cfg.Tiers[ids[i]]; t != nil {
			ri = t.Rank
		}
		if t := s.cfg.Tiers[ids[j]]; t != nil {
			rj = t.Rank
		}
		if ri != rj {
			return ri > rj
		}
		return ids[i] < ids[j]
	})
	return ids
}

// --- overview -------------------------------------------------------------------------

func (s *Server) adminPageOverview(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	st := s.statsJSON()
	ov := adminOverview{
		Uptime:           adminAnyStr(st["uptime"]),
		ServerVersion:    adminAnyStr(st["server_version"]),
		ActiveTunnels:    int(adminAnyInt64(st["activeTunnels"])),
		TunnelsTotal:     adminAnyInt64(st["tunnelsTotal"]),
		RequestsTotal:    adminAnyInt64(st["requestsTotal"]),
		BytesIn:          adminAnyInt64(st["bytesIn"]),
		BytesOut:         adminAnyInt64(st["bytesOut"]),
		Accounts:         len(s.accounts.List()),
		ClientLag:        int(adminAnyInt64(st["client_version_lag"])),
		LedgerMode:       adminAnyStr(st["ledger_mode"]),
		LedgerReconnects: adminAnyInt64(st["ledger_reconnects"]),
		LedgerFailed:     adminAnyInt64(st["ledger_failed_total"]),
		AppStoreOn:       s.appleIAP.enabled(),
		PartnerOn:        s.partner.enabled(),
		GeoOn:            s.geo != nil,
		InterstitialOn:   s.cfg.Interstitial.Enabled,
	}
	if cl, ok := st["cluster"].(map[string]any); ok {
		ov.ClusterMode = adminAnyStr(cl["mode"])
		ov.ClusterOwned = strconv.FormatInt(adminAnyInt64(cl["owned"]), 10)
		ov.ClusterRemote = strconv.FormatInt(adminAnyInt64(cl["remoteKnown"]), 10)
		ov.ClusterPeers = strconv.FormatInt(adminAnyInt64(cl["peers"]), 10)
		ov.Counter = adminAnyStr(cl["counter"])
		ov.Store = adminAnyStr(cl["store"])
	}
	if ov.Counter == "" {
		ov.Counter = "memory"
	}
	if ov.Store == "" {
		ov.Store = "json"
	}
	if bl, ok := st["billing"].(map[string]any); ok {
		ov.StripeOn = adminAnyBool(bl["stripe"])
		ov.PayPalOn = adminAnyBool(bl["paypal"])
		ov.PayPalEnv = adminAnyStr(bl["paypalEnv"])
	}
	s.adminRender(w, "overview", s.adminData(r, "Overview", "overview", map[string]any{
		"Ov":    ov,
		"Audit": s.adminAuditList(8),
	}))
}

// --- tunnels ---------------------------------------------------------------------------

func (s *Server) adminPageTunnels(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	s.adminRender(w, "tunnels", s.adminData(r, "Tunnels", "tunnels", map[string]any{
		"Tunnels": s.adminTunnelRows(),
	}))
}

func (s *Server) adminActionKick(w http.ResponseWriter, r *http.Request) {
	if !s.adminActionGuard(w, r) {
		return
	}
	sub := strings.TrimSpace(r.PostForm.Get("sub"))
	ip := s.adminIPString(r)
	sess := s.reg.Lookup(sub)
	if sess == nil {
		s.adminAuditAdd(ip, "kick", sub, "no such tunnel", false)
		s.adminRedirect(w, r, "/admin/tunnels", "No such tunnel: "+sub, true)
		return
	}
	sess.Close("kicked by admin")
	s.adminAuditAdd(ip, "kick", sub, "", true)
	s.adminRedirect(w, r, "/admin/tunnels", "Kicked "+sub, false)
}

// --- accounts ---------------------------------------------------------------------------

func (s *Server) adminAccountRows() []adminAccountRow {
	live := s.adminLiveByEmail()
	accts := s.accounts.List()
	rows := make([]adminAccountRow, 0, len(accts))
	for _, a := range accts {
		row := adminAccountRow{
			Email: a.Email, Tier: a.Tier, Created: a.Created.UTC().Format("2006-01-02"),
			Live: live[a.Email], Short: len(a.ShortDomains),
		}
		if !a.ExpiresAt.IsZero() {
			row.Expires = a.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Email < rows[j].Email })
	return rows
}

func (s *Server) adminPageAccounts(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	s.adminRender(w, "accounts", s.adminData(r, "Accounts", "accounts", map[string]any{
		"Accounts": s.adminAccountRows(),
		"Tiers":    s.adminTierIDs(true),
	}))
}

func (s *Server) adminAccountDetailFor(acct *Account, revealed bool) adminAccountDetail {
	d := adminAccountDetail{
		Email: acct.Email, Tier: acct.Tier,
		Created:  acct.Created.UTC().Format("2006-01-02 15:04 UTC"),
		Provider: acct.Provider, Source: acct.Source,
		Revealed: revealed, Domains: acct.Domains,
		ShortCount: len(acct.ShortDomains), Passkeys: len(acct.Passkeys),
	}
	if revealed {
		d.APIKey = acct.APIKey
	}
	if !acct.ExpiresAt.IsZero() {
		d.Expires = acct.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	if acct.AppStore != nil {
		d.AppStore = fmt.Sprintf("%s (%s, auto-renew %v)", acct.AppStore.ProductID, acct.AppStore.Environment, acct.AppStore.AutoRenew)
	}
	for _, row := range s.adminTunnelRows() {
		if row.Account == acct.Email {
			d.LiveTunnels = append(d.LiveTunnels, row)
		}
	}
	return d
}

func (s *Server) adminPageAccount(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("email")))
	if email == "" {
		s.adminRedirect(w, r, "/admin/accounts", "Pick an account to open.", true)
		return
	}
	acct, ok := s.accounts.LookupEmail(email)
	if !ok {
		s.adminRedirect(w, r, "/admin/accounts", "No such account: "+email, true)
		return
	}
	extra := map[string]any{
		"Acct":  s.adminAccountDetailFor(acct, false),
		"Tiers": s.adminTierIDs(false),
	}
	// The API key only ever appears through the audited reveal POST, never
	// via a GET query parameter.
	s.adminRender(w, "account", s.adminData(r, "Account "+email, "accounts", extra))
}

func (s *Server) adminActionAccountCreate(w http.ResponseWriter, r *http.Request) {
	if !s.adminActionGuard(w, r) {
		return
	}
	ip := s.adminIPString(r)
	email := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	tier := strings.TrimSpace(r.PostForm.Get("tier"))
	if tier == "" {
		tier = s.cfg.DefaultPaidTier
	}
	if _, ok := s.cfg.Tiers[tier]; !ok {
		s.adminAuditAdd(ip, "account.create", email, "unknown tier "+tier, false)
		s.adminRedirect(w, r, "/admin/accounts", "Unknown tier: "+tier, true)
		return
	}
	acct, err := s.createAccountChecked(email, tier)
	if err != nil {
		s.adminAuditAdd(ip, "account.create", email, err.Error(), false)
		s.adminRedirect(w, r, "/admin/accounts", "Create failed: "+err.Error(), true)
		return
	}
	s.adminAuditAdd(ip, "account.create", acct.Email, "tier "+acct.Tier, true)
	s.adminRedirect(w, r, "/admin/account?email="+url.QueryEscape(acct.Email), "Account created for "+acct.Email+" ("+acct.Tier+").", false)
}

func (s *Server) adminActionAccountTier(w http.ResponseWriter, r *http.Request) {
	if !s.adminActionGuard(w, r) {
		return
	}
	ip := s.adminIPString(r)
	email := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	tier := strings.TrimSpace(r.PostForm.Get("tier"))
	back := "/admin/account?email=" + url.QueryEscape(email)
	if _, ok := s.accounts.LookupEmail(email); !ok {
		s.adminAuditAdd(ip, "account.tier", email, "no such account", false)
		s.adminRedirect(w, r, "/admin/accounts", "No such account: "+email, true)
		return
	}
	if _, ok := s.cfg.Tiers[tier]; !ok || tier == "free" {
		s.adminAuditAdd(ip, "account.tier", email, "refused tier "+tier, false)
		s.adminRedirect(w, r, back, "Tier must be a paid tier (free is a downgrade, not an admin edit).", true)
		return
	}
	if _, err := s.activate(email, tier); err != nil {
		s.adminAuditAdd(ip, "account.tier", email, err.Error(), false)
		s.adminRedirect(w, r, back, "Tier change failed: "+err.Error(), true)
		return
	}
	s.adminAuditAdd(ip, "account.tier", email, email+" -> "+tier, true)
	s.adminRedirect(w, r, back, email+" -> "+tier, false)
}

func (s *Server) adminActionAccountDelete(w http.ResponseWriter, r *http.Request) {
	if !s.adminActionGuard(w, r) {
		return
	}
	ip := s.adminIPString(r)
	email := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	acct, ok := s.accounts.LookupEmail(email)
	if !ok {
		s.adminAuditAdd(ip, "account.delete", email, "no such account", false)
		s.adminRedirect(w, r, "/admin/accounts", "No such account: "+email, true)
		return
	}
	s.kickSessionsByAccount(acct.APIKey, "account deleted by admin")
	if err := s.accounts.DeleteWithError(acct.APIKey); err != nil {
		// #366: a failed delete can resurrect on restart - say so.
		s.adminAuditAdd(ip, "account.delete", email, err.Error(), false)
		s.adminRedirect(w, r, "/admin/account?email="+url.QueryEscape(email), "Delete failed: "+err.Error(), true)
		return
	}
	s.adminAuditAdd(ip, "account.delete", email, "tunnels closed", true)
	s.adminRedirect(w, r, "/admin/accounts", "Deleted "+acct.Email+" and closed its tunnels.", false)
}

// adminActionAccountReveal shows the account's API key once on the detail
// page. The key is never placed in a URL or a flash message.
func (s *Server) adminActionAccountReveal(w http.ResponseWriter, r *http.Request) {
	if !s.adminActionGuard(w, r) {
		return
	}
	ip := s.adminIPString(r)
	email := strings.ToLower(strings.TrimSpace(r.PostForm.Get("email")))
	acct, ok := s.accounts.LookupEmail(email)
	if !ok {
		s.adminAuditAdd(ip, "account.reveal", email, "no such account", false)
		s.adminRedirect(w, r, "/admin/accounts", "No such account: "+email, true)
		return
	}
	s.adminAuditAdd(ip, "account.reveal", email, "", true)
	s.adminRender(w, "account", s.adminData(r, "Account "+email, "accounts", map[string]any{
		"Acct":  s.adminAccountDetailFor(acct, true),
		"Tiers": s.adminTierIDs(false),
	}))
}

// --- bursts -------------------------------------------------------------------------

func (s *Server) adminPageBursts(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	bursts := listBursts()
	rows := make([]adminBurstRow, 0, len(bursts))
	for _, b := range bursts {
		rows = append(rows, adminBurstRow{Prefix: b.Prefix, Count: b.Count, LastIP: b.LastIP, Last: b.Last})
	}
	s.adminRender(w, "bursts", s.adminData(r, "Bursts", "bursts", map[string]any{
		"Bursts": rows,
		"Limit":  s.cfg.MaxTunnelsPerIP24PerMin,
	}))
}

func (s *Server) adminActionUnthrottle(w http.ResponseWriter, r *http.Request) {
	if !s.adminActionGuard(w, r) {
		return
	}
	ip := s.adminIPString(r)
	pfx := strings.TrimSpace(r.PostForm.Get("prefix"))
	if !validIP24Prefix(pfx) {
		s.adminAuditAdd(ip, "burst.unthrottle", pfx, "invalid prefix", false)
		s.adminRedirect(w, r, "/admin/bursts", "Not a burst-guard network (e.g. 94.192.76).", true)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	cleared, err := s.resetIP24(ctx, pfx)
	if err != nil {
		s.adminAuditAdd(ip, "burst.unthrottle", pfx, err.Error(), false)
		s.adminRedirect(w, r, "/admin/bursts", fmt.Sprintf("Unthrottle %s failed: %v", pfx, err), true)
		return
	}
	s.adminAuditAdd(ip, "burst.unthrottle", pfx, fmt.Sprintf("cleared %d", cleared), true)
	s.adminRedirect(w, r, "/admin/bursts", fmt.Sprintf("Unthrottled %s (cleared %d counted handshakes).", pfx, cleared), false)
}

// --- history ---------------------------------------------------------------------------

func (s *Server) adminPageHistory(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	mins := 10
	switch r.URL.Query().Get("mins") {
	case "5", "10", "30":
		mins, _ = strconv.Atoi(r.URL.Query().Get("mins"))
	}
	extra := map[string]any{"Mins": mins, "Choices": []int{5, 10, 30}}
	if s.ledger == nil || s.ledger.mode() == "off" {
		extra["Off"] = true
		s.adminRender(w, "history", s.adminData(r, "History", "history", extra))
		return
	}
	total, byIP, newest, err := s.ledger.recentOpens(time.Duration(mins) * time.Minute)
	if err != nil {
		extra["Error"] = err.Error()
		s.adminRender(w, "history", s.adminData(r, "History", "history", extra))
		return
	}
	ips := make([]adminHistoryIP, 0, len(byIP))
	for ip, c := range byIP {
		ips = append(ips, adminHistoryIP{IP: ip, Count: c})
	}
	sort.Slice(ips, func(i, j int) bool {
		if ips[i].Count != ips[j].Count {
			return ips[i].Count > ips[j].Count
		}
		return ips[i].IP < ips[j].IP
	})
	extra["Total"] = total
	extra["ByIP"] = ips
	extra["Newest"] = newest
	s.adminRender(w, "history", s.adminData(r, "History", "history", extra))
}

// --- billing ---------------------------------------------------------------------------

func (s *Server) adminPageBilling(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	byTier := map[string]int{}
	for _, a := range s.accounts.List() {
		byTier[a.Tier]++
	}
	ids := make([]string, 0, len(byTier))
	for id := range byTier {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if byTier[ids[i]] != byTier[ids[j]] {
			return byTier[ids[i]] > byTier[ids[j]]
		}
		return ids[i] < ids[j]
	})
	type tierCount struct {
		Tier  string
		Count int
	}
	counts := make([]tierCount, 0, len(ids))
	for _, id := range ids {
		counts = append(counts, tierCount{Tier: id, Count: byTier[id]})
	}
	stock := s.accounts.ShortStock(time.Now())
	stockRows := []tierCount{}
	for _, n := range []int{1, 2, 3} {
		stockRows = append(stockRows, tierCount{Tier: strconv.Itoa(n) + "-char", Count: stock[n]})
	}
	s.adminRender(w, "billing", s.adminData(r, "Billing", "billing", map[string]any{
		"StripeOn":   s.billing.StripeSecretKey != "",
		"PayPalOn":   s.billing.PayPalClientID != "",
		"PayPalEnv":  s.billing.PayPalEnv,
		"AppStoreOn": s.appleIAP.enabled(),
		"LedgerMode": s.ledger.mode(), "LedgerReconnects": s.ledger.reconnectsTotal(), "LedgerFailed": s.ledger.failedTotal(),
		"ByTier": counts, "Stock": stockRows,
	}))
}

// --- tiers -------------------------------------------------------------------------------

func (s *Server) adminPageTiers(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	rows := make([]adminTierRow, 0, len(s.cfg.Tiers))
	for id := range s.cfg.Tiers {
		rows = append(rows, adminTierRow{ID: id})
	}
	sort.Slice(rows, func(i, j int) bool {
		ri, rj := s.cfg.Tiers[rows[i].ID].Rank, s.cfg.Tiers[rows[j].ID].Rank
		if ri != rj {
			return ri > rj
		}
		return rows[i].ID < rows[j].ID
	})
	for i := range rows {
		t := s.cfg.Tiers[rows[i].ID]
		if t == nil {
			continue
		}
		rows[i].Name = t.Name
		rows[i].TTL = adminDur(t.TTL)
		rows[i].Bandwidth = adminBandwidth(t.Bandwidth)
		rows[i].CustomDomains = t.CustomDomains
		rows[i].MaxTunnels = t.MaxTunnels
		rows[i].Rank = t.Rank
	}
	s.adminRender(w, "tiers", s.adminData(r, "Tiers", "tiers", map[string]any{"Tiers": rows}))
}

// --- audit ---------------------------------------------------------------------------------

func (s *Server) adminPageAudit(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	s.adminRender(w, "audit", s.adminData(r, "Audit", "audit", map[string]any{
		"Entries": s.adminAuditList(200),
	}))
}

// --- system ---------------------------------------------------------------------------------

func (s *Server) adminPageSystem(w http.ResponseWriter, r *http.Request) {
	if !s.adminPageGuard(w, r) {
		return
	}
	geo := "off"
	if s.geo != nil {
		geo = "on (v4"
		if s.geo != nil && s.cfg.GeoIPDB6 != "" {
			geo += "+v6"
		}
		geo += ")"
	}
	inter := "off"
	if s.cfg.Interstitial.Enabled {
		inter = fmt.Sprintf("on (show at most every %s, %ds page)", adminDur(s.cfg.Interstitial.Every), s.cfg.Interstitial.Seconds)
	}
	store := "json (file)"
	if _, isJSON := s.accounts.(*AccountStore); !isJSON {
		store = "postgres"
	}
	rows := [][2]string{
		{"Domain", s.cfg.Domain},
		{"Server version", Version},
		{"TLS mode", s.cfg.TLS.Mode},
		{"WebSocket path", s.cfg.WSPath},
		{"Public scheme", s.cfg.PublicScheme},
		{"Require token", fmt.Sprintf("%v", s.cfg.RequireToken)},
		{"Trust forwarded-for", fmt.Sprintf("%v", s.cfg.TrustForwardedFor)},
		{"Max tunnels per IP", strconv.Itoa(s.cfg.MaxTunnelsPerIP)},
		{"Max new tunnels per /24 per minute", strconv.Itoa(s.cfg.MaxTunnelsPerIP24PerMin)},
		{"Max streams per tunnel", strconv.Itoa(s.cfg.MaxStreamsPerTunnel)},
		{"Client version lag", strconv.Itoa(s.cfg.ClientVersionLag)},
		{"Client download URL", s.cfg.ClientDownloadURL},
		{"GeoIP", geo},
		{"Interstitial", inter},
		{"Admin web console", "on (this page)"},
		{"Admin allow-list", strings.Join(s.adminAllowListStrings(), ", ")},
		{"Admin token set", fmt.Sprintf("%v", s.cfg.AdminToken != "")},
		{"Admin API address", s.cfg.AdminAddr},
		{"Accounts store", store},
	}
	s.adminRender(w, "system", s.adminData(r, "System", "system", map[string]any{"Rows": rows}))
}

// --- template funcs ---------------------------------------------------------------------------

// adminDur renders a duration compactly: 2h30m, 3h, 45m, 12s. Zero means
// "unlimited" (the tier convention).
func adminDur(d time.Duration) string {
	if d == 0 {
		return "unlimited"
	}
	neg := d < 0
	if neg {
		d = -d
	}
	d = d.Round(time.Second)
	h := int64(d / time.Hour)
	d -= time.Duration(h) * time.Hour
	m := int64(d / time.Minute)
	d -= time.Duration(m) * time.Minute
	sec := int64(d / time.Second)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	if h > 0 {
		fmt.Fprintf(&b, "%dh", h)
	}
	if m > 0 {
		fmt.Fprintf(&b, "%dm", m)
	}
	if sec > 0 || (h == 0 && m == 0) {
		fmt.Fprintf(&b, "%ds", sec)
	}
	return b.String()
}

func adminBandwidth(bps int) string {
	if bps == 0 {
		return "unlimited"
	}
	if bps%1_000_000 == 0 {
		return strconv.Itoa(bps/1_000_000) + " Mbps"
	}
	if bps%1_000 == 0 {
		return strconv.Itoa(bps/1_000) + " kbps"
	}
	return strconv.Itoa(bps) + " bps"
}

func adminRemaining(expUnix int64) string {
	if expUnix == 0 {
		return "no expiry"
	}
	rem := time.Until(time.Unix(expUnix, 0)).Round(time.Second)
	if rem <= 0 {
		return "expired"
	}
	return adminDur(rem)
}

func adminAgo(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return adminDur(time.Since(t).Round(time.Second)) + " ago"
}

func adminTimeUTC(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

var adminFuncs = template.FuncMap{
	"hb":   humanBytes,
	"dur":  adminDur,
	"rem":  adminRemaining,
	"ago":  adminAgo,
	"tfmt": adminTimeUTC,
	"bw":   adminBandwidth,
	"join": strings.Join,
}
