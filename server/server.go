package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/topcheer/etunnel/assets"
	"github.com/topcheer/etunnel/protocol"
)

type metrics struct {
	tunnelsTotal  atomic.Int64
	requestsTotal atomic.Int64
	bytesIn       atomic.Int64
	bytesOut      atomic.Int64
	startedAt     time.Time
}

// Server is an etunnel tunnel server.
type Server struct {
	cfg      Config
	reg      *Registry
	accounts accountBackend
	metrics  *metrics
	// regLimiter throttles /api/register per source IP. Per instance rather
	// than process-global: two Servers in one process (tests, embedders) must
	// not share one bucket, which made repeated runs fail with 429.
	regLimiter *registerLimiter
	// appleAuthLimiter throttles rejected native Sign in with Apple attempts
	// (auth_apple_native.go); nil falls back to the package default.
	appleAuthLimiter *registerLimiter
	// kickWG tracks kickSessionsByAccount's async finisher (#396): Run's
	// shutdown gives it a bounded wait so it is not left writing recordClose
	// into a pool that is already closed. The finisher self-bounds at 30s.
	kickWG       sync.WaitGroup
	adminFailsMu sync.Mutex
	adminFails   map[string]*adminFailState
	// Web admin console (admin_web.go): in-memory audit ring of operator
	// actions, newest last, capped at adminAuditCap.
	adminAuditMu sync.Mutex
	adminAudit   []adminAuditEntry
	// passkeyBeginMu/passkeyBegins rate-limit the unauthenticated passkey
	// login-begin endpoint (#321 LOW5).
	passkeyBeginMu sync.Mutex
	passkeyBegins  map[string]*passkeyBeginRate
	adminMux       *http.ServeMux
	handler        http.Handler
	adminHandler   http.Handler
	billing        BillingConfig
	tg             telegramConfig
	geo            geoLookup // offline ip2region lookups for admin pushes (nil = off)
	auth           oauthConfig
	// WebAuthn (passkey) support: lazily-created relying party and the
	// in-flight ceremony sessions shared by its handlers.
	waOnce  sync.Once
	waInst  *webauthn.WebAuthn
	waFlow  *waSessions
	counter Counter        // per-IP / per-account tunnel limits (mem or redis)
	memOnce sync.Once      // guards mem (#232)
	mem     Counter        // local fallback while the shared counter is unavailable
	ledger  *sessionLedger // session audit rows in PG (nil = journal-only, #69)
	// clientVersion is the hello.version gate (see client_version.go); built
	// once in New from Config.ClientVersionLag / Config.ClientDownloadURL.
	clientVersion ClientVersionPolicy
	router        Router // cluster routing (nil = single node)
	draining      atomic.Bool
	// cliUsed rejects replayed CLI authorization codes (auth_cli.go).
	cliUsed cliUsedCodes
	// Companion app (apps/ios): usage stats cache, user notifications +
	// APNs relay (nil = off), App Store billing (disabled when unset).
	usage      *usageLedger
	apns       *apnsSender
	appleIAP   appleIAPConfig
	partner    partnerConfig // docs/partner-burrow.md; zero value = partner API off
	appleAccts *appleAccountIndex
	pushMu     sync.Mutex
	pushLast   map[string]time.Time
	// inter is the free-tunnel "connecting" page (nil = off).
	inter *interstitialState
	// paymentEvents is the durable billing-event claim store (PG when the
	// account store is PG); nil keeps the process-local map.
	paymentEvents PaymentEventStore
}

// logf emits a server log line (stdout + journald under systemd).
// logPrintf is a var so tests can capture the output (#42).
var logPrintf = fmt.Printf

func (s *Server) logf(format string, args ...any) {
	logPrintf("etunneld: "+format+"\n", args...)
}

// New builds a Server from cfg.
func New(cfg Config) (*Server, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	trustForwardedFor = cfg.TrustForwardedFor
	accounts, err := NewAccountStore(cfg.AccountsFile)
	if err != nil {
		return nil, err
	}
	s := &Server{
		waFlow:        newWaSessions(),
		cfg:           cfg,
		reg:           newRegistry(),
		accounts:      accounts,
		metrics:       &metrics{startedAt: time.Now()},
		regLimiter:    &registerLimiter{seen: make(map[string]time.Time)},
		passkeyBegins: map[string]*passkeyBeginRate{},
		adminFails:    make(map[string]*adminFailState),
	}
	// #93: persistence failures must reach the operator log, not vanish.
	accounts.onSaveErr = func(err error) { s.logf("accounts: persist failed: %v", err) }
	// Companion app surfaces (apps/ios): usage stats cache, App Store
	// billing and the APNs relay. All optional; a misconfigured APNs key
	// fails startup loudly instead of silently dropping every push.
	s.usage = newUsageLedger(200)
	s.appleAccts = newAppleAccountIndex()
	s.appleAccts.rebuild(accounts.List())
	s.appleIAP = appleIAPFromEnv()
	s.partner = partnerFromEnv()
	for _, p := range s.partner.Problems {
		s.logf("partner: %s", p)
	}
	if s.partner.enabled() {
		s.logf("partner: %s API enabled (bundle %s, %d products)", s.partner.Name, s.partner.BundleID, len(s.partner.Products))
	}
	for _, p := range s.appleIAP.Problems {
		s.logf("appstore: %s", p)
	}
	if s.appleIAP.enabled() {
		s.logf("appstore: billing enabled (bundle %s, %d products)", s.appleIAP.BundleID, len(s.appleIAP.Products))
	}
	apns, err := newAPNS(apnsFromEnv())
	if err != nil {
		return nil, err
	}
	s.apns = apns
	if s.apns != nil {
		s.logf("apns: push relay enabled (topic %s)", s.apns.cfg.Topic)
	}
	s.clientVersion = newClientVersionPolicy(cfg.ClientVersionLag, cfg.ClientDownloadURL)
	if cfg.Interstitial.Enabled {
		s.inter = newInterstitialState(cfg.Interstitial)
		s.logf("interstitial: enabled for free tunnels (at most once per visitor per tunnel every %s, continues after %ds)", s.inter.every, s.inter.seconds)
	}
	// Offline geolocation for Telegram pushes. A configured but unusable xdb
	// fails startup loudly rather than silently dropping the feature.
	geo, err := newGeoIP(cfg.GeoIPDB, cfg.GeoIPDB6)
	if err != nil {
		return nil, err
	}
	s.geo = geo
	if geo != nil {
		which := ""
		if cfg.GeoIPDB != "" {
			which = "v4"
		}
		if cfg.GeoIPDB6 != "" {
			if which != "" {
				which += "+"
			}
			which += "v6"
		}
		s.logf("geoip: ip2region loaded (%s) - region labels on telegram pushes", which)
	}
	// hello.version gate: say at startup whether it is on, what it admits and
	// where outdated clients are sent (see client_version.go).
	s.logf("client version policy: %s", s.clientVersion)
	// #18: a corrupt accounts file was preserved aside at load - say so,
	// loudly, instead of silently running on an empty store.
	if accounts.recoveryNote != "" {
		s.logf("accounts: RECOVERED: %s", accounts.recoveryNote)
	}

	mux := http.NewServeMux()
	mux.HandleFunc(cfg.WSPath, s.handleTunnelWS)
	mux.HandleFunc("/api/register", s.handleRegister)
	mux.HandleFunc("/api/tiers", s.handleTiers)
	mux.HandleFunc("/healthz", s.HealthzHandler().ServeHTTP)
	mux.HandleFunc("/pricing", s.handlePricing)
	// Crawl surface (SEO/GEO): real files instead of the soft-404 landing.
	mux.HandleFunc("/robots.txt", s.handleRobots)
	mux.HandleFunc("/sitemap.xml", s.handleSitemap)
	mux.HandleFunc("/llms.txt", s.handleLLMs)
	mux.HandleFunc("/favicon.ico", s.handleFavicon)
	mux.HandleFunc("/terms", s.handleTerms)
	mux.HandleFunc("/privacy", s.handlePrivacy)
	mux.HandleFunc("/login", s.handleLogin)
	mux.HandleFunc("/setlang", s.handleSetLang)
	mux.HandleFunc("/logout", s.handleLogout)
	mux.HandleFunc("/me", s.handleMe)
	mux.HandleFunc("/me/domain-check", s.handleDomainCheck) // exact path beats the /me/ prefix below
	mux.HandleFunc("/me/", func(w http.ResponseWriter, r *http.Request) {
		s.handleMeAction(w, r, strings.TrimPrefix(r.URL.Path, "/me/"))
	})
	for _, p := range []string{"google", "gitlab", "github", "apple"} {
		mux.HandleFunc("/auth/"+p+"/login", func(w http.ResponseWriter, r *http.Request) { s.handleOAuthLogin(w, r, p) })
		mux.HandleFunc("/auth/"+p+"/callback", func(w http.ResponseWriter, r *http.Request) { s.handleOAuthCallback(w, r, p) })
	}
	mux.HandleFunc("/auth/cli/start", s.handleCLIStart)
	mux.HandleFunc("/auth/cli/grant", s.handleCLIGrant)
	mux.HandleFunc("/auth/cli/exchange", s.handleCLIExchange)
	// Passkey (WebAuthn): registration is session-guarded, login is
	// discoverable (username-less), list/remove manage credentials from /me.
	mux.HandleFunc("/auth/passkey/register/begin", s.handlePasskeyRegisterBegin)
	mux.HandleFunc("/auth/passkey/register/finish", s.handlePasskeyRegisterFinish)
	mux.HandleFunc("/auth/passkey/login/begin", s.handlePasskeyLoginBegin)
	mux.HandleFunc("/auth/passkey/login/finish", s.handlePasskeyLoginFinish)
	mux.HandleFunc("/auth/passkey/list", s.handlePasskeyList)
	mux.HandleFunc("/auth/passkey/remove", s.handlePasskeyRemove)
	mux.HandleFunc("/api/billing/checkout", s.handleBillingCheckout)
	mux.HandleFunc("/billing/success", s.handleBillingSuccess)
	mux.HandleFunc("/billing/paypal/return", s.handlePayPalReturn)
	mux.HandleFunc("/webhooks/stripe", s.handleStripeWebhook)
	mux.HandleFunc("/webhooks/paypal", s.handlePayPalWebhook)
	mux.HandleFunc("/webhooks/nowpayments", s.handleNowPaymentsIPN)
	// Companion app (apps/ios): API-key JSON surface + App Store channel.
	mux.HandleFunc("/api/me", s.handleAPIMe)
	mux.HandleFunc("/api/me/", s.handleAPIMe)
	mux.HandleFunc("/api/auth/apple", s.handleAppleNativeSignIn) // iOS companion: Sign in with Apple
	mux.HandleFunc("/api/billing/apple/verify", s.handleAppleVerify)
	mux.HandleFunc("/api/partner/v1/", s.handlePartner) // docs/partner-burrow.md (off until PARTNER_BURROW_TOKEN is set)
	mux.HandleFunc("/webhooks/appstore", s.handleAppStoreWebhook)
	mux.HandleFunc("/billing/crypto/success", s.handleCryptoSuccess)
	// Serve the brand assets (hero video, icon, logo, OG card) on the base
	// domain only: a tunnel subdomain's own /assets/* must reach the tunneled
	// service, not this file server (ServeMux prefers /assets/ over the "/"
	// catch-all, which 404'd every tunneled WebUI asset with Go's default
	// page). The files ship inside the binary (assets.Files); a local
	// ./assets or /opt/etunnel/assets directory, when present, still wins so
	// an operator can swap a file without a redeploy. Before the embed the
	// directory was copied by hand and drifted (favicon -> missing icon.svg).
	brand := http.StripPrefix("/assets/", http.FileServer(http.FS(assets.Files)))
	for _, dir := range []string{"assets", "/opt/etunnel/assets"} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			brand = http.StripPrefix("/assets/", http.FileServer(http.Dir(dir)))
			break
		}
	}
	mux.Handle("/assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, isBase, _ := s.hostLabel(r.Host); isBase {
			// #38: concrete files only - never a directory index. The
			// listing disclosed the bundle's file names.
			if strings.HasSuffix(r.URL.Path, "/") {
				http.NotFound(w, r)
				return
			}
			brand.ServeHTTP(w, r)
			return
		}
		s.handleProxy(w, r)
	}))
	mux.HandleFunc("/", s.handleProxy)
	// Web admin console (admin_web.go): /admin on the base domain, off unless
	// -admin-web is set; the gate inside also enforces the source allow-list.
	if cfg.AdminWeb {
		s.registerAdminWeb(mux)
	}
	// accessLog outermost: it logs only base-domain requests and bypasses
	// upgrade requests untouched; routeByHost inside dispatches base hosts to
	// etunneld's own endpoints and everything else straight to the proxy.
	s.handler = s.accessLog(s.routeByHost(mux))
	s.buildAdmin()
	s.billing = billingFromEnv(cfg.Domain)
	s.auth = oauthFromEnv()
	return s, nil
}

// Handler returns the main HTTP handler (useful for tests and embedding).
func (s *Server) Handler() http.Handler { return s.handler }

// accessLog writes one line per request served on the base domain (#42):
// portal, OAuth, billing, webhook and asset traffic. Tunnel-subdomain
// proxying is deliberately quiet - it is the hot path and carries the
// tunnelled service's own traffic, not ours. Admin-auth failures are logged
// unconditionally in adminAuth regardless of host.
//
// Connection-upgrade requests (the SDK's wss://<base>/tunnel handshake in
// production) bypass the wrapper entirely: websocket.Accept needs the
// underlying ResponseWriter's Hijacker, and interface embedding does not
// promote it - wrapping returned 501 and dropped every base-domain SDK
// connection (PR #46 review).
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, isBase, _ := s.hostLabel(r.Host)
		if !isBase || isUpgradeRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.logf("http: %s %s %d %s", r.Method, r.URL.RequestURI(), rec.code, remoteIP(r))
	})
}

// isUpgradeRequest reports whether r asks to switch protocols (RFC 7230
// "Connection" is a comma-separated token list, e.g. "keep-alive, Upgrade").
func isUpgradeRequest(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Upgrade"), "") {
		return false
	}
	for _, tok := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
			return true
		}
	}
	return false
}

// statusRecorder captures the status code for access logging.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// Accounts exposes the account store (for tests/tools).
func (s *Server) Accounts() accountBackend { return s.accounts }

// Run starts all listeners and blocks until ctx is done.
// setupLedger wires the PG session ledger (#69 Tier 2): same DSN knob as the
// account store, independent of cluster mode - a single node with
// ETUNNEL_PG_DSN gets session rows too. No DSN: ledger stays nil
// (nil-method no-ops) and the journal lines are the only record.
//
// #407: a connect/migrate failure no longer takes the process down. Default
// behavior degrades to journal-only, logs a loud warning and starts the
// background reconnect loop; cfg.LedgerStrict (-ledger-strict) restores the
// fail-closed error return.
func (s *Server) setupLedger(ctx context.Context) error {
	dsn := os.Getenv("ETUNNEL_PG_DSN")
	if dsn == "" {
		return nil
	}
	lg, err := newSessionLedger(dsn, s.cfg.LedgerStrict, s.logf)
	if err != nil {
		return err // -ledger-strict: fail closed as before #407
	}
	s.ledger = lg
	lg.startRetry(ctx) // degraded -> background reconnect; no-op when up
	return nil
}

func (s *Server) Run(ctx context.Context) error {
	if cc, closers, err := setupCluster(ctx); err != nil {
		return err
	} else {
		s.applyCluster(ctx, cc, closers)
	}
	// Session ledger (#69 Tier 2) with #407 resilience: a PG outage at
	// startup degrades to journal-only (retrying in the background) unless
	// -ledger-strict is set, in which case setupLedger returns the error and
	// Run aborts exactly as before #407.
	if err := s.setupLedger(ctx); err != nil {
		return err
	}
	if err := s.setupPaymentEvents(ctx); err != nil {
		// Degrade, do not fail: a payment webhook still works with the
		// process-local claim; only cross-node/restart dedupe is lost.
		s.logf("payments: durable event dedupe unavailable, using process-local: %v", err)
	}
	defer s.ledger.Close() // nil-safe; also stops the retry loop
	go func() {
		<-ctx.Done()
		s.Drain() // healthz flips to 503: LB removes us before sessions die
	}()
	var servers []*http.Server
	s.startTelegram(ctx)
	s.startTierReaper(ctx)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		for _, srv := range servers {
			_ = srv.Shutdown(shutdownCtx)
		}
		cancel()
	}()

	// --- TLS provider -------------------------------------------------------
	var tlsConf *tlsConfigBundle
	if s.cfg.TLS.Mode != TLSModeHTTP {
		var err error
		tlsConf, err = s.setupTLS(ctx)
		if err != nil {
			return fmt.Errorf("etunnel: tls setup: %w", err)
		}
	}

	// --- main listener (443) ------------------------------------------------
	mainLn, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("etunnel: listen %s: %w", s.cfg.Addr, err)
	}
	if tlsConf != nil {
		mainLn = newTLSListener(mainLn, tlsConf.tlsConfig)
	}
	mainSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	servers = append(servers, mainSrv)
	go func() {
		if err := mainSrv.Serve(mainLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("http: main listener: %v", err) // #192: Serve errors were silently dropped
		}
	}()

	// --- plain HTTP listener (80) ---------------------------------------------
	if s.cfg.HTTPAddr != "" {
		httpLn, err := net.Listen("tcp", s.cfg.HTTPAddr)
		if err != nil {
			return fmt.Errorf("etunnel: listen %s: %w", s.cfg.HTTPAddr, err)
		}
		var httpHandler http.Handler
		if s.cfg.TLS.Mode == TLSModeHTTP {
			httpHandler = s.handler // dev mode: everything over plain HTTP
		} else {
			httpHandler = s.redirectHandler(tlsConf.httpChallenge)
		}
		httpSrv := &http.Server{
			Handler:           httpHandler,
			ReadHeaderTimeout: 15 * time.Second,
		}
		servers = append(servers, httpSrv)
		go func() {
			if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logf("http: plain listener: %v", err) // #192
			}
		}()
	}

	// --- internal peer-forwarding listener (cluster mesh/sticky) -------------
	if s.cfg.InternalAddr != "" {
		internalLn, err := net.Listen("tcp", s.cfg.InternalAddr)
		if err != nil {
			return fmt.Errorf("etunnel: listen %s: %w", s.cfg.InternalAddr, err)
		}
		internalSrv := &http.Server{
			Handler:           s.internalHandler(),
			ReadHeaderTimeout: 15 * time.Second,
		}
		servers = append(servers, internalSrv)
		go func() {
			if err := internalSrv.Serve(internalLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logf("http: internal listener: %v", err)
			}
		}()
	}

	// --- admin listener -------------------------------------------------------
	if s.cfg.AdminAddr != "" {
		adminLn, err := net.Listen("tcp", s.cfg.AdminAddr)
		if err != nil {
			return fmt.Errorf("etunnel: listen %s: %w", s.cfg.AdminAddr, err)
		}
		adminSrv := &http.Server{Handler: s.adminHandler}
		servers = append(servers, adminSrv)
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logf("http: admin listener: %v", err) // #192
			}
		}()
	}

	<-ctx.Done()
	// Ask live tunnels to hang up politely. #220: close concurrently -
	// serial close multiplies each session's worst-case backend stall
	// (bounded to ~2s by the close path itself) by N sessions.
	var wg sync.WaitGroup
	for _, sess := range s.reg.Snapshot() {
		wg.Add(1)
		go func(sess *Session) {
			defer wg.Done()
			sess.Close(protocol.ErrCodeServerShutdown)
		}(sess)
	}
	wg.Wait()
	// #192: http.Server.Shutdown does not wait for hijacked (upgraded)
	// connections, and Close above only enqueues the bye. Give sessions a
	// bounded grace to flush in-flight streams before Run returns.
	drainDeadline := time.Now().Add(5 * time.Second)
	for s.reg.Count() > 0 {
		if time.Now().After(drainDeadline) {
			s.logf("shutdown: %d session(s) still draining after 5s, cutting over", s.reg.Count())
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	// #396: give any kick finisher a short bounded grace to land its
	// remaining closes before Run returns (it self-bounds at 30s; we only
	// cover the common just-launched case and do not extend shutdown).
	kickDone := make(chan struct{})
	go func() {
		s.kickWG.Wait()
		close(kickDone)
	}()
	select {
	case <-kickDone:
	case <-time.After(2 * time.Second):
		s.logf("shutdown: kick finisher still draining, leaving it to its own 30s budget")
	}
	return nil
}

// routeByHost splits traffic at the host level (#35, #41): etunneld's own
// endpoints (login, portal, API, webhooks, the tunnel websocket) are served
// only on the base domain; every other host - a tunnel subdomain or a host we
// do not recognise at all - goes straight to the proxy. Go's ServeMux matches
// exact patterns before the "/" catch-all, so without this the reserved
// paths shadow the same routes on a user's tunnel, silently breaking user
// WebUIs and rendering our login page on other people's domains.
//
// The /tunnel websocket yields too, by design: SDK clients dial the base
// domain (wss://<domain>/tunnel), so a subdomain's /tunnel belongs to the
// user's own service.
//
// Base-host responses also get the security headers (#41) here - and ONLY
// here, on responses etunneld itself generates; proxied bytes pass through
// untouched.
func (s *Server) routeByHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, isBase, _ := s.hostLabel(r.Host); isBase {
			secureHeaders(w)
			next.ServeHTTP(w, r)
			return
		}
		s.handleProxy(w, r)
	})
}

// secureHeaders is the baseline hardening for pages etunneld renders (#41).
// HSTS deliberately omits includeSubDomains: the wildcard subdomains are
// tenants, and a tenant serving something other than browser HTTPS must not
// inherit our TLS policy. The CSP is frame-ancestors only because the portal
// uses inline styles and scripts; a default-src policy would break it.
func secureHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Strict-Transport-Security", "max-age=31536000")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
}

// redirectHandler moves plain-HTTP traffic to HTTPS (#37). The Location host
// is never taken from the request verbatim: base hosts redirect to the
// canonical domain, tunnel subdomains (which are ours) keep their host, and
// any other Host gets 421 Misdirected Request - previously a spoofed Host was
// reflected into a valid-looking https:// URL. The ACME challenge path stays
// first and answers for any host, as issuance requires.
func (s *Server) redirectHandler(challenge http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if challenge != nil && strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			challenge.ServeHTTP(w, r)
			return
		}
		host := r.Host
		if _, isBase, isSub := s.hostLabel(host); isBase {
			host = s.cfg.Domain
		} else if !isSub {
			http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
			return
		}
		target := "https://" + host + r.URL.RequestURI()
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
}
