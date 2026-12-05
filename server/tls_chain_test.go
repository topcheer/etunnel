package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// chainTestPKI is a throw-away three-level PKI: one root, two intermediates
// under it, and leaves below them. It reproduces the prod layout - a static
// wildcard file holding only its leaf, next to ACME-cache style fullchain
// bundles for other names issued by the same intermediate.
type chainTestPKI struct {
	roots         *x509.CertPool
	aliasKey      []byte // PEM private key of the wildcard leaf
	aliasLeafOnly []byte // PEM: the wildcard leaf, nothing else (as shipped)
	aliasFull     []byte // PEM: the same leaf + intermediate A
	bundleSameCA  []byte // PEM: another name's leaf + intermediate A
	bundleOtherCA []byte // PEM: a leaf + intermediate B (never signed our leaf)
}

func newChainTestPKI(t *testing.T) *chainTestPKI {
	t.Helper()
	now := time.Now()
	serial := func() *big.Int {
		n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	newKey := func() (*ecdsa.PrivateKey, *ecdsa.PublicKey) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k, &k.PublicKey
	}
	caTmpl := func(cn string) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: cn},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
	}
	serverTmpl := func(dns ...string) *x509.Certificate {
		return &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: dns[0]},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			DNSNames: dns,
		}
	}
	// issue signs tmpl with parent and returns the DER plus a parsed copy.
	issue := func(parent *x509.Certificate, parentKey *ecdsa.PrivateKey, tmpl *x509.Certificate, pub any) ([]byte, *x509.Certificate) {
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, parentKey)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return der, c
	}
	toPEM := func(der ...[]byte) []byte {
		var out []byte
		for _, d := range der {
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})...)
		}
		return out
	}

	rootKey, rootPub := newKey()
	rootTmpl := caTmpl("etunnel test root")
	_, root := issue(rootTmpl, rootKey, rootTmpl, rootPub) // self-signed: the template is its own parent
	intAKey, intAPub := newKey()
	_, intA := issue(root, rootKey, caTmpl("etunnel test intermediate A"), intAPub)
	intBKey, intBPub := newKey()
	_, intB := issue(root, rootKey, caTmpl("etunnel test intermediate B"), intBPub)

	aliasKey, aliasPub := newKey()
	aliasDER, _ := issue(intA, intAKey, serverTmpl("*.t.test", "t.test"), aliasPub)
	_, sameCAPub := newKey() // another name under the same intermediate
	sameCADER, _ := issue(intA, intAKey, serverTmpl("t.test"), sameCAPub)
	_, otherCAPub := newKey() // a name under the unrelated intermediate
	otherCADER, _ := issue(intB, intBKey, serverTmpl("other.test"), otherCAPub)

	keyDER, err := x509.MarshalECPrivateKey(aliasKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return &chainTestPKI{
		roots:         roots,
		aliasKey:      pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		aliasLeafOnly: toPEM(aliasDER),
		aliasFull:     toPEM(aliasDER, intA.Raw),
		bundleSameCA:  toPEM(sameCADER, intA.Raw),
		bundleOtherCA: toPEM(otherCADER, intB.Raw),
	}
}

// writeAliasLayout writes the prod-like directory: the leaf-only wildcard
// pair plus the named sibling files ("same" = same-CA bundle, "other" =
// other-CA bundle, "acme_account+key" = a private key that must be skipped).
func (p *chainTestPKI) writeAliasLayout(t *testing.T, siblings ...string) (certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certFile = filepath.Join(dir, "wildcard-t.test.crt")
	keyFile = filepath.Join(dir, "wildcard-t.test.key")
	if err := os.WriteFile(certFile, p.aliasLeafOnly, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, p.aliasKey, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"same":             p.bundleSameCA,
		"other":            p.bundleOtherCA,
		"acme_account+key": p.aliasKey, // any private key: must be skipped, never parsed as a cert
	} {
		if strings.Contains(" "+strings.Join(siblings, " ")+" ", " "+name+" ") {
			if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return certFile, keyFile
}

func TestLoadCertChainCompletesLeafOnlyFromSiblingBundle(t *testing.T) {
	p := newChainTestPKI(t)
	certFile, keyFile := p.writeAliasLayout(t, "same", "acme_account+key")

	cert, from, err := loadCertChain(certFile, keyFile, p.roots)
	if err != nil {
		t.Fatal(err)
	}
	if len(cert.Certificate) != 2 {
		t.Fatalf("chain = %d certs, want 2 (leaf + intermediate)", len(cert.Certificate))
	}
	if from != "same" {
		t.Errorf("completed from %q, want the sibling bundle %q", from, "same")
	}
	leaf, _ := x509.ParseCertificate(cert.Certificate[0])
	if len(leaf.DNSNames) != 2 || leaf.DNSNames[0] != "*.t.test" {
		t.Errorf("leaf changed: %v", leaf.DNSNames)
	}
}

func TestLoadCertChainLeavesOtherCasesAlone(t *testing.T) {
	p := newChainTestPKI(t)
	cases := []struct {
		name     string
		siblings []string
		roots    *x509.CertPool
	}{
		{"no sibling at all", nil, p.roots},
		{"only a key file next to it", []string{"acme_account+key"}, p.roots},
		{"only an unrelated CA's bundle", []string{"other"}, p.roots},
		{"nil roots disables completion", []string{"same"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			certFile, keyFile := p.writeAliasLayout(t, tc.siblings...)
			cert, from, err := loadCertChain(certFile, keyFile, tc.roots)
			if err != nil || from != "" || len(cert.Certificate) != 1 {
				t.Fatalf("err=%v from=%q certs=%d, want the leaf untouched", err, from, len(cert.Certificate))
			}
		})
	}

	// A file that already carries its chain is served exactly as written,
	// even with a sibling bundle present, and the loader never rewrites it.
	t.Run("a fullchain file is never rewritten", func(t *testing.T) {
		dir := t.TempDir()
		certFile, keyFile := filepath.Join(dir, "wildcard-t.test.crt"), filepath.Join(dir, "wildcard-t.test.key")
		os.WriteFile(certFile, p.aliasFull, 0o600)
		os.WriteFile(keyFile, p.aliasKey, 0o600)
		os.WriteFile(filepath.Join(dir, "same"), p.bundleSameCA, 0o600)
		before, _ := os.ReadFile(certFile)
		cert, from, err := loadCertChain(certFile, keyFile, p.roots)
		if err != nil || from != "" || len(cert.Certificate) != 2 {
			t.Fatalf("err=%v from=%q certs=%d, want the complete file left alone", err, from, len(cert.Certificate))
		}
		if after, _ := os.ReadFile(certFile); string(after) != string(before) {
			t.Error("loader must never write to the cert file")
		}
	})
}

// The real serving path: the static loader, a tls listener, and a strict
// client (RootCAs = our test root, InsecureSkipVerify=false) - no AIA
// fetching, like Go/Python/openssl clients in the wild.
func TestStaticCertStrictClientHandshake(t *testing.T) {
	p := newChainTestPKI(t)
	certFile, keyFile := p.writeAliasLayout(t, "same", "acme_account+key")

	serve := func(t *testing.T, cert *tls.Certificate) net.Addr {
		t.Helper()
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) { defer c.Close(); c.Read(make([]byte, 1)) }(c)
			}
		}()
		return ln.Addr()
	}
	dialStrict := func(t *testing.T, addr net.Addr, serverName string) error {
		t.Helper()
		conn, err := tls.Dial("tcp", addr.String(), &tls.Config{RootCAs: p.roots, ServerName: serverName, MinVersion: tls.VersionTLS12})
		if err == nil {
			state := conn.ConnectionState()
			if len(state.PeerCertificates) != 2 {
				t.Errorf("peer presented %d certs, want 2", len(state.PeerCertificates))
			}
			if state.VerifiedChains == nil {
				t.Error("VerifiedChains empty on a successful handshake")
			}
			conn.Close()
		}
		return err
	}

	// Negative control - the bug as shipped: leaf-only fails a strict client.
	leafOnly, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := dialStrict(t, serve(t, &leafOnly), "x.t.test"); err == nil || !strings.Contains(err.Error(), "unknown authority") {
		t.Fatalf("leaf-only must fail a strict client with unknown authority, got %v", err)
	}

	// The loader completes the chain and the same strict client passes.
	var logged string
	loader := &fileCertLoader{certFile: certFile, keyFile: keyFile, roots: p.roots, logf: func(f string, a ...any) { logged = fmt.Sprintf(f, a...) }}
	if err := loader.load(); err != nil {
		t.Fatal(err)
	}
	cert, err := loader.get(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"x.t.test", "t.test"} {
		if err := dialStrict(t, serve(t, cert), name); err != nil {
			t.Errorf("completed chain, strict client %s: %v", name, err)
		}
	}
	if !strings.Contains(logged, "chain completed from same") {
		t.Errorf("completion not logged: %q", logged)
	}
	// Completion must not widen trust: outside the wildcard still fails.
	if err := dialStrict(t, serve(t, cert), "t.other.test"); err == nil {
		t.Error("wildcard must not match t.other.test")
	}
}
