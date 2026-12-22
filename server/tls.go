package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"crypto/x509"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/topcheer/etunnel/protocol"
)

const (
	letsEncryptProdURL    = "https://acme-v02.api.letsencrypt.org/directory"
	letsEncryptStagingURL = "https://acme-staging-v02.api.letsencrypt.org/directory"
)

type tlsConfigBundle struct {
	tlsConfig     *tls.Config
	httpChallenge http.Handler // serves /.well-known/acme-challenge on :80
}

func newTLSListener(ln net.Listener, cfg *tls.Config) net.Listener {
	return tls.NewListener(ln, cfg)
}

func (s *Server) setupTLS(ctx context.Context) (*tlsConfigBundle, error) {
	switch s.cfg.TLS.Mode {
	case TLSModeStatic:
		return s.setupStaticTLS()
	case TLSModeOnDemand:
		return s.setupOnDemandTLS()
	case TLSModeDNS:
		return s.setupDNSTLS(ctx)
	default:
		return nil, fmt.Errorf("unknown tls mode %q", s.cfg.TLS.Mode)
	}
}

// --- static -----------------------------------------------------------------

func (s *Server) setupStaticTLS() (*tlsConfigBundle, error) {
	loader := &fileCertLoader{certFile: s.cfg.TLS.CertFile, keyFile: s.cfg.TLS.KeyFile, logf: s.logf}
	if err := loader.load(); err != nil {
		return nil, err
	}
	go loader.watch()
	return &tlsConfigBundle{
		tlsConfig: &tls.Config{
			GetCertificate: loader.get,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"http/1.1"},
		},
	}, nil
}

type fileCertLoader struct {
	certFile, keyFile string
	cert              atomic.Pointer[tls.Certificate]
	// logf reports chain completion at load/reload time; optional.
	logf func(string, ...any)
	// roots verifies a completed chain; nil means the platform CA roots.
	roots *x509.CertPool
}

func (l *fileCertLoader) load() error {
	// A missing system pool only disables completion (soft): the pair is
	// then served exactly as written, as before.
	roots := l.roots
	if roots == nil {
		roots, _ = systemRoots()
	}
	cert, from, err := loadCertChain(l.certFile, l.keyFile, roots)
	if err != nil {
		return err
	}
	if from != "" && l.logf != nil {
		l.logf("tls: %s: leaf-only certificate, chain completed from %s", l.certFile, from)
	}
	l.cert.Store(&cert)
	return nil
}

func (l *fileCertLoader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if c := l.cert.Load(); c != nil {
		return c, nil
	}
	return nil, errors.New("no certificate loaded")
}

func (l *fileCertLoader) watch() {
	stat := func() (int64, int64) {
		var cm, km int64
		if c, err := os.Stat(l.certFile); err == nil {
			cm = c.ModTime().UnixNano()
		}
		if k, err := os.Stat(l.keyFile); err == nil {
			km = k.ModTime().UnixNano()
		}
		return cm, km
	}
	lastCert, lastKey := stat()
	for range time.Tick(time.Minute) {
		c, k := stat()
		if c != lastCert || k != lastKey {
			if err := l.load(); err == nil {
				lastCert, lastKey = c, k
			}
		}
	}
}

// --- on-demand (ACME HTTP-01) -------------------------------------------------

func (s *Server) setupOnDemandTLS() (*tlsConfigBundle, error) {
	if err := os.MkdirAll(s.cfg.TLS.CacheDir, 0o700); err != nil {
		return nil, err
	}
	m := &autocert.Manager{
		Cache:      autocert.DirCache(s.cfg.TLS.CacheDir),
		Prompt:     autocert.AcceptTOS,
		Email:      s.cfg.TLS.ACMEEmail,
		HostPolicy: s.hostPolicy,
	}
	switch s.cfg.TLS.ACMECA {
	case "", "prod":
	case "staging":
		m.Client = &acme.Client{DirectoryURL: letsEncryptStagingURL}
	default:
		m.Client = &acme.Client{DirectoryURL: s.cfg.TLS.ACMECA}
	}
	return &tlsConfigBundle{
		tlsConfig: &tls.Config{
			GetCertificate: m.GetCertificate,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"http/1.1"},
		},
		httpChallenge: m.HTTPHandler(nil),
	}, nil
}

// hostPolicy allows the base domain and one extra label below it, but only
// for a name this deployment can actually serve: a live tunnel (anonymous
// random names land in the registry before their welcome) or a name an account
// has registered. Without the second gate, every TLS handshake for an
// arbitrary "<random>.domain" SNI makes autocert request a certificate and
// burns the ACME rate limit (on-demand mode only; DNS mode uses a wildcard).
func (s *Server) hostPolicy(_ context.Context, host string) error {
	sub, isBase, isSub := s.hostLabel(host)
	if isBase {
		return nil
	}
	if !isSub || protocol.ValidateSubdomain(sub) != nil {
		return fmt.Errorf("host %q not allowed", host)
	}
	if s.reg.Lookup(sub) != nil || s.domainRegistered(sub) {
		return nil
	}
	return fmt.Errorf("host %q is not a live tunnel or a registered domain", host)
}

// domainRegistered reports whether any account owns dom as a custom domain or
// holds a live short/fixed-domain record for it.
func (s *Server) domainRegistered(dom string) bool {
	now := time.Now()
	for _, a := range s.accounts.List() {
		if containsStr(a.Domains, dom) || a.holdsShortDomain(dom, now) {
			return true
		}
	}
	return false
}

// --- wildcard via DNS-01 (lego) -----------------------------------------------

func (s *Server) setupDNSTLS(ctx context.Context) (*tlsConfigBundle, error) {
	if err := os.MkdirAll(s.cfg.TLS.CacheDir, 0o700); err != nil {
		return nil, err
	}
	bundle, err := setupWildcardCert(ctx, s.cfg.TLS, s.cfg.Domain)
	if err != nil {
		return nil, err
	}
	return bundle, nil
}
