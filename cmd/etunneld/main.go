// Command etunneld runs an etunnel tunnel server.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/topcheer/etunnel/server"
)

func main() {
	var (
		domain       = flag.String("domain", "", "tunnel base domain, e.g. t.example.com (required)")
		addr         = flag.String("addr", ":443", "main HTTPS listen address")
		httpAddr     = flag.String("http-addr", ":80", "plain HTTP listen address (redirect + ACME); empty disables")
		adminAddr    = flag.String("admin-addr", "127.0.0.1:9090", "admin/stats listen address")
		internalAddr = flag.String("internal-addr", os.Getenv("ETUNNEL_INTERNAL_ADDR"), "plain-HTTP listener for cluster peer forwarding only (bind to a private address; empty disables; env ETUNNEL_INTERNAL_ADDR)")
		adminToken   = flag.String("admin-token", os.Getenv("ADMIN_TOKEN"), "token required for admin endpoints (X-Admin-Token; env ADMIN_TOKEN)")
		adminWeb     = flag.Bool("admin-web", envOn("ETUNNEL_ADMIN_WEB"), "serve the web admin console at <domain>/admin (needs -admin-token; source restricted to -admin-allow-ips; env ETUNNEL_ADMIN_WEB)")
		adminAllow   = flag.String("admin-allow-ips", os.Getenv("ETUNNEL_ADMIN_ALLOW_IPS"), "web admin console source allow-list: comma-separated IPs/CIDRs, empty = loopback only (env ETUNNEL_ADMIN_ALLOW_IPS)")
		trustFwd     = flag.Bool("trust-forwarded-for", func() bool { v := os.Getenv("TRUST_FORWARDED_FOR"); return v == "true" || v == "1" }(), "honour forwarded headers (CF-Connecting-IP/X-Real-IP/X-Forwarded-For) for policy allowIPs - only behind a trusted proxy that rewrites them (env TRUST_FORWARDED_FOR)")
		wsPath       = flag.String("ws-path", "/tunnel", "WebSocket endpoint path")
		publicScheme = flag.String("public-scheme", os.Getenv("ETUNNEL_PUBLIC_SCHEME"), "URL scheme advertised in welcome messages (default: https, or http when -tls-mode=http; env ETUNNEL_PUBLIC_SCHEME)")

		tlsMode   = flag.String("tls-mode", "http", "http | static | ondemand | dns")
		certFile  = flag.String("tls-cert", "", "static mode: certificate file")
		keyFile   = flag.String("tls-key", "", "static mode: key file")
		acmeDir   = flag.String("acme-dir", "/var/lib/etunnel/acme", "ACME cache directory")
		acmeEmail = flag.String("acme-email", "", "ACME account email")
		acmeCA    = flag.String("acme-ca", "prod", "prod | staging | ACME directory URL")
		dnsProv   = flag.String("dns-provider", "", "dns mode: cloudflare | alidns | dnspod")

		accountsFile = flag.String("accounts", "/var/lib/etunnel/accounts.json", "accounts store file")
		requireToken = flag.Bool("require-token", false, "reject anonymous tunnels")
		maxPerIP     = flag.Int("max-tunnels-per-ip", 5, "max concurrent anonymous tunnels per IP (0=unlimited)")
		maxPerIP24   = flag.Int("max-tunnels-per-ip24-min", 6, "max NEW anonymous tunnels per network prefix (/24) per minute (0=unlimited)")
		geoIPDB      = flag.String("geoip-db", "", "ip2region IPv4 xdb file: adds visitor region to telegram notifications (empty=off)")
		geoIPDB6     = flag.String("geoip-db6", "", "ip2region IPv6 xdb file (optional, same purpose as -geoip-db)")
		maxStreams   = flag.Int("max-streams", 256, "max concurrent streams per tunnel")
		tiersFile    = flag.String("tiers", "", "custom tiers JSON file")
		defaultTier  = flag.String("free-tier", "free", "tier for anonymous tunnels")
		defaultPaid  = flag.String("paid-tier", "starter", "tier for new registrations")
		ledgerStrict = flag.Bool("ledger-strict", func() bool { v := os.Getenv("ETUNNEL_LEDGER_STRICT"); return v == "true" || v == "1" }(), "fail startup when the PG session ledger (ETUNNEL_PG_DSN) cannot connect/migrate; default degrades to journal-only and retries every 30s (#407) (env ETUNNEL_LEDGER_STRICT)")
		clientLag    = flag.Int("client-version-lag", envInt("ETUNNEL_CLIENT_VERSION_LAG", 10), "hello.version gate: reject SDKs more than this many patches behind the server within the same major.minor (client_outdated); -1 disables. Inactive on dev builds without -X server.Version (env ETUNNEL_CLIENT_VERSION_LAG)")
		clientURL    = flag.String("client-download-url", os.Getenv("ETUNNEL_CLIENT_DOWNLOAD_URL"), "download URL printed in client_outdated errors (default https://etun.uk) (env ETUNNEL_CLIENT_DOWNLOAD_URL)")
		interOn      = flag.Bool("interstitial", envOn("ETUNNEL_INTERSTITIAL"), "show a brief 'connecting' page (links to etunnel and ggcode) before a FREE tunnel's page, at most once per visitor per tunnel; never for paid plans, APIs or crawlers (env ETUNNEL_INTERSTITIAL)")
		interEvery   = flag.Duration("interstitial-every", envDuration("ETUNNEL_INTERSTITIAL_EVERY", 2*time.Hour), "minimum time between two 'connecting' pages for one visitor on one tunnel (env ETUNNEL_INTERSTITIAL_EVERY)")
		interSecs    = flag.Int("interstitial-seconds", envInt("ETUNNEL_INTERSTITIAL_SECONDS", 5), "how long the 'connecting' page stays before it continues to the tunnel on its own, 1-10 (env ETUNNEL_INTERSTITIAL_SECONDS)")
		showVersion  = flag.Bool("version", false, "print etunneld's version (server.Version) and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("etunneld " + server.Version)
		os.Exit(0)
	}

	var adminAllowIPs []netip.Prefix
	if *adminAllow != "" {
		var err error
		adminAllowIPs, err = server.ParseAdminAllowIPs(*adminAllow)
		if err != nil {
			log.Fatalf("admin allow-list: %v", err)
		}
	}

	cfg := server.Config{
		Domain:                  *domain,
		Addr:                    *addr,
		HTTPAddr:                *httpAddr,
		AdminAddr:               *adminAddr,
		InternalAddr:            *internalAddr,
		AdminToken:              *adminToken,
		AdminWeb:                *adminWeb,
		AdminAllowIPs:           adminAllowIPs,
		TrustForwardedFor:       *trustFwd,
		WSPath:                  *wsPath,
		PublicScheme:            *publicScheme,
		TLS:                     server.TLSConfig{Mode: *tlsMode, CertFile: *certFile, KeyFile: *keyFile, CacheDir: *acmeDir, ACMEEmail: *acmeEmail, ACMECA: *acmeCA, DNSProvider: *dnsProv},
		AccountsFile:            *accountsFile,
		RequireToken:            *requireToken,
		MaxTunnelsPerIP:         *maxPerIP,
		MaxTunnelsPerIP24PerMin: *maxPerIP24,
		GeoIPDB:                 *geoIPDB,
		GeoIPDB6:                *geoIPDB6,
		MaxStreamsPerTunnel:     *maxStreams,
		DefaultTier:             *defaultTier,
		DefaultPaidTier:         *defaultPaid,
		LedgerStrict:            *ledgerStrict,
		ClientVersionLag:        *clientLag,
		ClientDownloadURL:       *clientURL,
		Interstitial:            server.InterstitialConfig{Enabled: *interOn, Every: *interEvery, Seconds: *interSecs},
	}

	if *tiersFile != "" {
		b, err := os.ReadFile(*tiersFile)
		if err != nil {
			log.Fatalf("read tiers file: %v", err)
		}
		var tf server.TierFile
		if err := json.Unmarshal(b, &tf); err != nil {
			log.Fatalf("parse tiers file: %v", err)
		}
		tiers := make(map[string]*server.Tier)
		for id, t := range tf {
			t := t
			tiers[id] = &t
		}
		cfg.Tiers = tiers
	} else {
		cfg.Tiers = server.DefaultTiers()
	}

	srv, err := server.New(cfg)
	if err != nil {
		log.Fatalf("init: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := srv.Run(ctx); err != nil {
		log.Fatalf("run: %v", err)
	}
	fmt.Println("etunneld stopped")
}

// envDuration reads a duration environment variable, falling back to def when
// it is unset or not a positive duration.
func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

// envOn reads an on/off environment variable (true, 1, yes).
func envOn(key string) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "true", "1", "yes":
		return true
	}
	return false
}

// envInt reads an integer environment variable, falling back to def when it
// is unset or not a number (a typo must not brick startup).
func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
