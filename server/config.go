// Package server implements the etunnel tunnel server: WebSocket control
// sessions from SDK clients, HTTP(S) reverse proxying by hostname, plan-based
// limits (TTL / custom subdomains / bandwidth), accounts and TLS.
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TLS modes.
const (
	// TLSModeHTTP serves plain HTTP (development / behind your own TLS LB).
	TLSModeHTTP = "http"
	// TLSModeStatic loads a certificate/key pair from files and hot-reloads them.
	TLSModeStatic = "static"
	// TLSModeOnDemand issues per-hostname certificates via ACME HTTP-01 on
	// first request (requires port 80 to be reachable).
	TLSModeOnDemand = "ondemand"
	// TLSModeDNS issues a wildcard certificate via ACME DNS-01 at startup and
	// renews it (requires DNS provider credentials).
	TLSModeDNS = "dns"
)

// Tier describes the limits applied to a tunnel.
type Tier struct {
	// Name is a human-readable plan name shown in welcome messages.
	Name string `json:"name"`
	// TTL is the maximum tunnel lifetime. Zero means unlimited.
	TTL time.Duration `json:"ttl"`
	// CustomDomains is how many custom subdomains an account on this tier may
	// hold simultaneously. Zero means random subdomains only.
	CustomDomains int `json:"customDomains"`
	// Bandwidth is the tunnel bandwidth cap in bits per second (applied to the
	// combined tunnel traffic). Zero means unlimited.
	Bandwidth int `json:"bandwidth"`
	// MaxTunnels is how many concurrent tunnels one account may hold. Zero
	// means unlimited. Per-IP limits cover anonymous tunnels; without this a
	// single key could hold every subdomain (issue #10).
	MaxTunnels int `json:"maxTunnels,omitempty"`
	// Rank orders plans against each other: a higher rank is a better plan.
	// It decides whether a purchase may replace the plan an account runs
	// right now - a lower one waits until the current period ends (see
	// applyAppleSubscription). Zero is Free or an unranked custom tier, which
	// never counts as the better plan.
	Rank int `json:"rank,omitempty"`
}

// TierFile is the on-disk format for custom tier definitions.
type TierFile map[string]Tier

// ParseTiers decodes a tiers file strictly (#196): unknown keys are errors,
// so a misspelled field (the README used to suggest ttlHours/bandwidthMbps
// while the Tier JSON tags are ttl/bandwidth) cannot silently zero a tier's
// limits - an accepted-but-ignored typo used to yield "unlimited TTL and
// bandwidth" with no error at all.

// validateTierPriceEnv logs any TIER_*_PRICE_CENTS / TIER_*_CRYPTO_PRICE_CENTS
// override that would be silently ignored by the price lookups (#370: one
// startup line instead of per-request logging).
func validateTierPriceEnv() {
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(k, "TIER_") ||
			(!strings.HasSuffix(k, "_PRICE_CENTS") && !strings.HasSuffix(k, "_CRYPTO_PRICE_CENTS")) {
			continue
		}
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n <= 0 {
			log.Printf("billing: %s=%q is not a positive integer - override ignored, builtin price applies", k, v)
		}
	}
}

func ParseTiers(b []byte) (map[string]*Tier, error) {
	var tf TierFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tf); err != nil {
		return nil, fmt.Errorf("etunnel: parse tiers file: %w", err)
	}
	tiers := make(map[string]*Tier, len(tf))
	for id, t := range tf {
		t := t
		tiers[id] = &t
	}
	return tiers, nil
}

// InterstitialConfig configures the "connecting" page etunnel answers before
// a free tunnel's page (see interstitial.go): shown at most once per visitor
// per tunnel in Every, continuing to the tunnel on its own after Seconds. The
// zero value is off.
type InterstitialConfig struct {
	Enabled bool
	// Every is the minimum time between two shows for one visitor on one
	// tunnel. Zero means two hours; one minute is the minimum.
	Every time.Duration
	// Seconds is how long the page stays before it continues to the tunnel.
	// Zero means five seconds; the range is 1 to 10.
	Seconds int
}

// Config configures a Server.
type Config struct {
	// Domain is the tunnel base domain, e.g. "t.example.com". Tunnels live at
	// "<sub>.Domain".
	Domain string

	// Addr is the main HTTPS listen address (":443"). When TLSMode is "http"
	// this serves plain HTTP.
	Addr string
	// HTTPAddr is the plain-HTTP listen address (":80"): HTTP->HTTPS redirect
	// and ACME HTTP-01 challenges. Empty disables it.
	HTTPAddr string
	// InternalAddr is a plain-HTTP listener for cluster peer forwarding only
	// (mesh/sticky). Empty disables it. Bind it to a private address: peer
	// forwards on this listener carry X-Etunnel-Forward and are served by the
	// proxy directly - never the portal/admin surface.
	InternalAddr string
	// AdminAddr is the local admin/stats listen address.
	AdminAddr string
	// AdminToken, when set, is required as X-Admin-Token for admin endpoints.
	AdminToken string
	// AdminWeb enables the browser admin console on the base domain (/admin).
	// It needs AdminToken set and only answers loopback callers plus
	// AdminAllowIPs sources; every other source gets a 404. Off by default.
	AdminWeb bool
	// AdminAllowIPs are the source networks allowed into the web admin
	// console (bare IP or CIDR). Empty means loopback only. The socket peer
	// address is the only source of truth; forwarded headers are ignored.
	AdminAllowIPs []netip.Prefix
	// TrustForwardedFor honours CF-Connecting-IP / X-Real-IP /
	// X-Forwarded-For when resolving the visitor IP for tunnel policy
	// allowIPs. Only for deployments behind a trusted reverse proxy that
	// overwrites those headers; default false keeps the socket address as
	// the only source of truth (#140).
	TrustForwardedFor bool

	// WSPath is the WebSocket endpoint path (default "/tunnel").
	WSPath string
	// PublicScheme overrides the URL scheme advertised in welcome messages
	// ("https" normally, "http" when TLSMode is http).
	PublicScheme string

	TLS TLSConfig

	// Tiers maps tier ID -> limits. Must contain the DefaultTier.
	Tiers map[string]*Tier
	// DefaultTier is the tier for anonymous (no API key) tunnels.
	DefaultTier string
	// DefaultPaidTier is the tier assigned to newly registered accounts.
	DefaultPaidTier string

	// AccountsFile persists registered accounts (API keys). Empty disables
	// persistence (memory only).
	AccountsFile string

	// RequireToken rejects anonymous tunnels when true.
	RequireToken bool
	// MaxTunnelsPerIP limits concurrent anonymous tunnels per source IP. 0 = unlimited.
	MaxTunnelsPerIP int
	// ClientVersionLag is the hello.version gate: how many patches behind the
	// server an SDK may be within the same major.minor. 0 = default (5),
	// -1 = disabled. Older/version-less SDKs get client_outdated.
	ClientVersionLag int
	// ClientDownloadURL is printed in client_outdated errors (default: https://etun.uk,
	// the product site).
	ClientDownloadURL string

	// Interstitial enables the "connecting" page before free tunnels (never
	// paid plans, APIs or crawlers). Off by default.
	Interstitial InterstitialConfig
	// MaxTunnelsPerIP24PerMin limits NEW anonymous tunnels per network prefix
	// (/24 IPv4, /64 IPv6) per minute. Catches burst scans that rotate inside
	// one NAT pool, which the per-IP limit never sees. 0 = unlimited.
	MaxTunnelsPerIP24PerMin int
	// GeoIPDB / GeoIPDB6 are optional ip2region xdb files (IPv4 / IPv6) used
	// to add the visitor's region to Telegram notifications. Lookups happen
	// only in the async push paths, never on the handshake path. Empty = off.
	GeoIPDB  string
	GeoIPDB6 string
	// MaxStreamsPerTunnel limits concurrent HTTP streams per tunnel. 0 = default 256.
	MaxStreamsPerTunnel int

	// LedgerStrict restores the pre-#407 fail-closed behavior for the PG
	// session ledger (ETUNNEL_PG_DSN): a startup connect/migrate failure
	// aborts etunneld. Default false degrades to journal-only, logs a loud
	// warning, and retries in the background every 30s. CLI: -ledger-strict.
	LedgerStrict bool

	HeaderWaitTimeout time.Duration // wait for client response headers (default 30s)
	StreamIdleTimeout time.Duration // per-write deadline when proxying bodies (default 10m)
	// StreamStallTimeout bounds how long one stream may block the shared
	// WebSocket reader waiting for its pump to drain. A stream that cannot
	// drain in this window is reset on its own; without it one slow external
	// consumer freezes every stream plus ping/pong handling and the session is
	// killed at PingTimeout (issue #8). Default 30s, 0 disables the bound.
	StreamStallTimeout time.Duration
	PingInterval       time.Duration // app-level ping interval (default 30s)
	PingTimeout        time.Duration // liveness threshold (default 150s)
}

// TLSConfig configures certificate management.
type TLSConfig struct {
	Mode     string // http | static | ondemand | dns
	CertFile string // static mode
	KeyFile  string // static mode
	// CacheDir stores ACME certificates and account keys.
	CacheDir string
	// ACMEEmail is the registration email for ACME CAs.
	ACMEEmail string
	// ACMECA selects the ACME directory: "prod" (default), "staging", or a URL.
	ACMECA string
	// DNSProvider selects the DNS-01 provider (dns mode): cloudflare | alidns | dnspod.
	DNSProvider string
}

// DefaultTiers returns the built-in tier set.
//
//	free    : anonymous, random subdomain, 150m TTL (2h30m), 1 Mbps
//	starter : 72h TTL, 1 custom subdomain, 10 Mbps
//	pro     : 30d TTL, 5 custom subdomains, 10 Mbps
func DefaultTiers() map[string]*Tier {
	return map[string]*Tier{
		"free": {
			Name: "Free",
			// 2h30m (owner's decision of 2026-12-25; 3h from v1.7.56 until
			// then). Every statement of the lifetime moves with this value:
			// the i18n catalogs, README, PROTOCOL.md, llms.txt, SDK READMEs.
			TTL: 150 * time.Minute,
			// One static subdomain on the free tier (feature-gap #2, the
			// ngrok-2023 acquisition play): a registered key can keep the
			// same public URL across restarts; anonymous tunnels stay random.
			CustomDomains: 1,
			Bandwidth:     1 * 1000 * 1000, // 1 Mbps
			MaxTunnels:    2,
		},
		"starter": {
			Name:          "Starter",
			Rank:          1,
			TTL:           72 * time.Hour,
			CustomDomains: 1,
			Bandwidth:     10 * 1000 * 1000, // 10 Mbps
			MaxTunnels:    5,
		},
		"pro": {
			Name:          "Pro",
			Rank:          2,
			TTL:           30 * 24 * time.Hour,
			CustomDomains: 5,
			Bandwidth:     10 * 1000 * 1000,
			MaxTunnels:    20,
		},
	}
}

// normalize fills defaults and validates.
// hostnamePattern accepts ordinary dot-separated hostnames (letters,
// digits, hyphen); an optional :port is split off before the match (#304 C-1).
var hostnamePattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`)

func (c *Config) normalize() error {
	if c.Domain == "" {
		return errors.New("etunnel: Domain is required")
	}
	// #304 C-1: Domain is interpolated into portal script blocks and the
	// Origin check - restrict it to hostname characters (an optional :port
	// is allowed for non-default deployments) so an operator config typo
	// cannot smuggle markup into the page or break the Origin match.
	host := c.Domain
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if !hostnamePattern.MatchString(host) {
		return fmt.Errorf("etunnel: Domain %q is not a valid hostname", c.Domain)
	}
	if c.ClientVersionLag == 0 {
		c.ClientVersionLag = defaultClientVersionLag
	}
	if c.ClientDownloadURL == "" {
		c.ClientDownloadURL = defaultClientDownloadURL
	}
	if c.WSPath == "" {
		c.WSPath = "/tunnel"
	}
	if c.Addr == "" {
		c.Addr = ":443"
	}
	if c.AdminAddr == "" {
		c.AdminAddr = "127.0.0.1:9090"
	}
	if c.AdminWeb && c.AdminToken == "" {
		return errors.New("etunnel: -admin-web requires -admin-token")
	}
	if c.TLS.Mode == "" {
		c.TLS.Mode = TLSModeHTTP
	}
	if c.PublicScheme == "" {
		if c.TLS.Mode == TLSModeHTTP {
			c.PublicScheme = "http"
		} else {
			c.PublicScheme = "https"
		}
	}
	if c.Tiers == nil {
		c.Tiers = DefaultTiers()
	}
	if c.DefaultTier == "" {
		c.DefaultTier = "free"
	}
	// #370: validate price overrides once at startup - failures are logged
	// here (once) and the per-request price lookups fall back quietly, so
	// operators see the misconfiguration without log spam.
	validateTierPriceEnv()
	if c.DefaultPaidTier == "" {
		c.DefaultPaidTier = "starter"
	}
	if _, ok := c.Tiers[c.DefaultTier]; !ok {
		return fmt.Errorf("etunnel: default tier %q not defined", c.DefaultTier)
	}
	if _, ok := c.Tiers[c.DefaultPaidTier]; !ok {
		return fmt.Errorf("etunnel: default paid tier %q not defined", c.DefaultPaidTier)
	}
	if c.HeaderWaitTimeout == 0 {
		c.HeaderWaitTimeout = 30 * time.Second
	}
	if c.StreamIdleTimeout == 0 {
		c.StreamIdleTimeout = 10 * time.Minute
	}
	if c.StreamStallTimeout == 0 {
		c.StreamStallTimeout = 30 * time.Second
	}
	if c.PingInterval == 0 {
		c.PingInterval = 30 * time.Second
	}
	if c.PingTimeout == 0 {
		c.PingTimeout = 150 * time.Second
	}
	if c.MaxStreamsPerTunnel == 0 {
		c.MaxStreamsPerTunnel = 256
	}
	switch c.TLS.Mode {
	case TLSModeHTTP, TLSModeStatic, TLSModeOnDemand, TLSModeDNS:
	default:
		return fmt.Errorf("etunnel: unknown TLS mode %q", c.TLS.Mode)
	}
	if c.TLS.Mode == TLSModeStatic && (c.TLS.CertFile == "" || c.TLS.KeyFile == "") {
		return errors.New("etunnel: static TLS mode requires CertFile and KeyFile")
	}
	if c.TLS.Mode == TLSModeOnDemand && c.TLS.CacheDir == "" {
		return errors.New("etunnel: ondemand TLS mode requires CacheDir")
	}
	if c.TLS.Mode == TLSModeDNS && c.TLS.CacheDir == "" {
		return errors.New("etunnel: dns TLS mode requires CacheDir")
	}
	// Fail fast on settings that would otherwise only break at first renewal
	// or first handshake, hours after startup (issue #16).
	if c.TLS.Mode == TLSModeDNS {
		switch c.TLS.DNSProvider {
		case "cloudflare", "alidns", "dnspod":
		case "":
			return errors.New("etunnel: dns TLS mode requires DNSProvider (cloudflare|alidns|dnspod)")
		default:
			return fmt.Errorf("etunnel: unknown DNS provider %q (cloudflare|alidns|dnspod)", c.TLS.DNSProvider)
		}
	}
	if c.TLS.Mode == TLSModeStatic {
		for _, f := range []struct{ name, path string }{
			{"CertFile", c.TLS.CertFile},
			{"KeyFile", c.TLS.KeyFile},
		} {
			if _, err := os.Stat(f.path); err != nil {
				return fmt.Errorf("etunnel: static TLS %s %q is unreadable: %w", f.name, f.path, err)
			}
		}
	}
	// Listen addresses: catch malformed host:port pairs and collisions before
	// the first bind, where the error would be opaque ("address already in use").
	seen := make(map[string]string, 3)
	for _, a := range []struct{ name, addr string }{
		{"Addr", c.Addr},
		{"HTTPAddr", c.HTTPAddr},
		{"AdminAddr", c.AdminAddr},
		{"InternalAddr", c.InternalAddr},
	} {
		if a.addr == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(a.addr); err != nil {
			return fmt.Errorf("etunnel: %s %q is not a host:port address: %w", a.name, a.addr, err)
		}
		if prev, dup := seen[a.addr]; dup {
			return fmt.Errorf("etunnel: %s and %s both listen on %q", prev, a.name, a.addr)
		}
		seen[a.addr] = a.name
	}
	return nil
}
