package server

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// loadCertChain loads a PEM certificate/key pair for serving. When the cert
// file holds a bare leaf, it completes the chain from a sibling bundle in the
// same directory and returns that bundle's name, so the caller can log where
// the intermediates came from ("" = nothing was completed). A nil roots pool
// skips completion and returns the pair as loaded.
//
// Clients with strict CA stores (Go, node/undici, openssl, JVM, Python) reject
// a leaf-only server with "certificate signed by unknown authority"; macOS
// curl and browsers mask it by fetching the issuer over AIA. The alias
// wildcard on prod shipped leaf-only for weeks that way.
func loadCertChain(certFile, keyFile string, roots *x509.CertPool) (tls.Certificate, string, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if len(cert.Certificate) >= 2 {
		return cert, "", nil // already a fullchain
	}
	from, ok := completeChainFromDir(&cert, filepath.Dir(certFile), roots)
	if !ok {
		return cert, "", nil
	}
	return cert, from, nil
}

// completeChainFromDir appends the intermediates of a sibling PEM bundle in
// dir to a leaf-only certificate. The ACME cache stores every issued name as
// a fullchain file, so a leaf signed by the same intermediate finds its
// issuers next to it. Only pure CERTIFICATE bundles are considered (key files
// are skipped by name and by content), the sibling's first issuer must have
// signed our leaf, and the completed chain must verify against roots before
// it is accepted; otherwise the leaf is left untouched.
func completeChainFromDir(cert *tls.Certificate, dir string, roots *x509.CertPool) (string, bool) {
	if len(cert.Certificate) != 1 || dir == "" || roots == nil {
		return "", false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return "", false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), "+key") || strings.HasSuffix(e.Name(), ".key") {
			continue
		}
		chain := parseCertBundle(filepath.Join(dir, e.Name()))
		if len(chain) < 2 || leaf.CheckSignatureFrom(chain[1]) != nil {
			continue
		}
		issuers := chain[1:]
		intermediates := x509.NewCertPool()
		for _, c := range issuers {
			intermediates.AddCert(c)
		}
		// No DNSName: the name check is the TLS handshake's job; here we only
		// ask whether the completed chain chains to a trusted root.
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates}); err != nil {
			continue
		}
		completed := make([][]byte, 0, 1+len(issuers))
		completed = append(completed, cert.Certificate[0])
		for _, c := range issuers {
			completed = append(completed, c.Raw)
		}
		cert.Certificate = completed
		return e.Name(), true
	}
	return "", false
}

// parseCertBundle returns the DER certificates of a PEM file that contains
// nothing but CERTIFICATE blocks, or nil for anything else (a key, a mixed
// file, unparsable data). Keys never get past this function.
func parseCertBundle(path string) []*x509.Certificate {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		return nil
	}
	var chain []*x509.Certificate
	for rest := data; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil
		}
		chain = append(chain, c)
	}
	return chain
}

// systemRoots returns the platform CA roots for chain completion, or an error
// on platforms without one (completion is then skipped and the pair is served
// as loaded).
func systemRoots() (*x509.CertPool, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if roots == nil {
		return nil, errors.New("etunnel: system cert pool unavailable")
	}
	return roots, nil
}
