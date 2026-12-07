package server

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"
)

// Apple Root CA - G3: the trust anchor for every JWS Apple signs for the
// App Store (StoreKit 2 transactions, App Store Server Notifications V2).
// Exported from the macOS system roots (DER); SHA-256 fingerprint
// 63:34:3A:BF:B8:9A:6A:03:EB:B5:7E:9B:3F:5F:A7:BE:7C:4F:5C:75:6F:30:17:B3:A8:C4:88:C3:65:3E:91:79.
//
//go:embed apple/AppleRootCA-G3.cer
var appleRootCAG3 []byte

// appleIAPConfig configures the App Store billing channel (env:
// APPLE_IAP_BUNDLE_ID, APPLE_IAP_PRODUCTS=product:target;..., and the
// optional App Store Server API cross-check key APPLE_IAP_KEY_ID /
// APPLE_IAP_ISSUER_ID / APPLE_IAP_PRIVATE_KEY - deliberately distinct from
// the Sign in with Apple names APPLE_KEY_ID / APPLE_PRIVATE_KEY, auth.go).
// APPLE_IAP_SANDBOX_EMAILS lists the accounts allowed to redeem sandbox
// purchases; everyone else's sandbox transactions are logged and ignored so
// a test purchase never buys a real tier. The single entry "*" allows every
// account (reported as a startup notice). Only TestFlight, App Review and
// development-signed builds produce sandbox transactions - App Store builds
// always send "Production" - and App Review buys in the sandbox with the
// reviewers' own Apple Accounts, which sign in through Apple and cannot be
// known in advance. Narrowing the list while a build is in review leaves the
// reviewers' purchase locked; keep "*" for as long as the app is submitted.
type appleIAPConfig struct {
	BundleID      string
	Products      map[string]string // product id -> tier or short-domain-N
	SandboxEmails map[string]bool
	Roots         *x509.CertPool // Apple Root CA - G3 (tests substitute their own)
	// Optional App Store Server API cross-check (verify endpoint only).
	KeyID      string
	IssuerID   string
	ServerKey  []byte // PEM
	ServerURL  string // override (tests); default Apple's environment host
	HTTPClient *http.Client
	Problems   []string // startup warnings (bad product mappings, open sandbox list)
}

// sandboxAllowed reports whether an etunnel account may redeem sandbox
// (TestFlight / App Review) purchases.
func (c appleIAPConfig) sandboxAllowed(email string) bool {
	return c.SandboxEmails["*"] || c.SandboxEmails[strings.ToLower(email)]
}

func (c appleIAPConfig) enabled() bool {
	return c.BundleID != "" && len(c.Products) > 0 && c.Roots != nil
}

// serverAPI reports whether the App Store Server API cross-check is on.
func (c appleIAPConfig) serverAPI() bool {
	return c.KeyID != "" && c.IssuerID != "" && len(c.ServerKey) > 0
}

func appleIAPFromEnv() appleIAPConfig {
	c := appleIAPConfig{
		BundleID:      strings.TrimSpace(os.Getenv("APPLE_IAP_BUNDLE_ID")),
		Products:      map[string]string{},
		SandboxEmails: map[string]bool{},
		KeyID:         strings.TrimSpace(os.Getenv("APPLE_IAP_KEY_ID")),
		IssuerID:      strings.TrimSpace(os.Getenv("APPLE_IAP_ISSUER_ID")),
		ServerURL:     strings.TrimRight(strings.TrimSpace(os.Getenv("APPLE_IAP_SERVER_URL")), "/"),
	}
	if k := loadPEMValue(os.Getenv("APPLE_IAP_PRIVATE_KEY")); k != "" {
		c.ServerKey = []byte(k)
	}
	if root, err := x509.ParseCertificate(appleRootCAG3); err == nil {
		roots := x509.NewCertPool()
		roots.AddCert(root)
		c.Roots = roots
	}
	for _, pair := range strings.Split(os.Getenv("APPLE_IAP_PRODUCTS"), ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		id, target, ok := strings.Cut(pair, ":")
		id, target = strings.TrimSpace(id), strings.TrimSpace(target)
		if !ok || id == "" || target == "" {
			c.Problems = append(c.Problems, fmt.Sprintf("APPLE_IAP_PRODUCTS: bad entry %q (want product:target)", pair))
			continue
		}
		c.Products[id] = target
	}
	for _, e := range strings.Split(os.Getenv("APPLE_IAP_SANDBOX_EMAILS"), ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			c.SandboxEmails[e] = true
		}
	}
	if c.SandboxEmails["*"] {
		c.Problems = append(c.Problems, "APPLE_IAP_SANDBOX_EMAILS=*: every account can redeem sandbox (TestFlight / App Review) purchases - keep it while a build is in review; App Store purchases are unaffected")
	}
	return c
}

// verifyAppleJWS verifies an Apple-signed JWS (ES256, x5c chain to the
// Apple Root CA) and returns the payload bytes. now is the validity instant
// for the signing certificate (zero skips the period check).
func verifyAppleJWS(token string, roots *x509.CertPool, now time.Time) ([]byte, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("etunnel: apple: jws: expected 3 parts, got %d", len(parts))
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("etunnel: apple: jws: header: %w", err)
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("etunnel: apple: jws: payload: %w", err)
	}
	sb, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("etunnel: apple: jws: signature: %w", err)
	}
	var hdr struct {
		Alg string   `json:"alg"`
		X5c []string `json:"x5c"`
	}
	if err := json.Unmarshal(hb, &hdr); err != nil {
		return nil, fmt.Errorf("etunnel: apple: jws: header: %w", err)
	}
	if hdr.Alg != "ES256" {
		return nil, fmt.Errorf("etunnel: apple: jws: unsupported alg %q", hdr.Alg)
	}
	if len(hdr.X5c) == 0 {
		return nil, errors.New("etunnel: apple: jws: no x5c chain")
	}
	certs := make([]*x509.Certificate, 0, len(hdr.X5c))
	for i, s := range hdr.X5c {
		der, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("etunnel: apple: jws: x5c[%d]: %w", i, err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("etunnel: apple: jws: x5c[%d]: %w", i, err)
		}
		certs = append(certs, cert)
	}
	leaf := certs[0]
	if !now.IsZero() && (now.Before(leaf.NotBefore) || now.After(leaf.NotAfter)) {
		return nil, errors.New("etunnel: apple: jws: signing certificate outside its validity period")
	}
	inters := x509.NewCertPool()
	for _, c := range certs[1:] {
		inters.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inters, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return nil, fmt.Errorf("etunnel: apple: jws: certificate chain: %w", err)
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("etunnel: apple: jws: leaf key is not ECDSA")
	}
	if len(sb) != 64 {
		return nil, fmt.Errorf("etunnel: apple: jws: signature length %d", len(sb))
	}
	r := new(big.Int).SetBytes(sb[:32])
	s := new(big.Int).SetBytes(sb[32:])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], r, s) {
		return nil, errors.New("etunnel: apple: jws: bad signature")
	}
	return pb, nil
}

// appleTransaction is Apple's JWSTransaction (epoch milliseconds).
type appleTransaction struct {
	TransactionID         string `json:"transactionId"`
	OriginalTransactionID string `json:"originalTransactionId"`
	BundleID              string `json:"bundleId"`
	ProductID             string `json:"productId"`
	ProductType           string `json:"productType"` // Auto-Renewable Subscription | Consumable | ...
	PurchaseDate          int64  `json:"purchaseDate"`
	ExpiresDate           int64  `json:"expiresDate"`
	Quantity              int    `json:"quantity"`
	AppAccountToken       string `json:"appAccountToken"`
	Environment           string `json:"environment"` // Sandbox | Production
	RevocationDate        int64  `json:"revocationDate"`
	RevocationReason      string `json:"revocationReason"`
	SignedDate            int64  `json:"signedDate"`
}

// appleRenewalInfo is Apple's JWSRenewalInfo.
type appleRenewalInfo struct {
	OriginalTransactionID string `json:"originalTransactionId"`
	AutoRenewProductID    string `json:"autoRenewProductId"`
	AutoRenewStatus       int    `json:"autoRenewStatus"` // 1 on, 0 off
	ExpirationIntent      int    `json:"expirationIntent"`
}

// appleNotification is an App Store Server Notification V2 payload.
type appleNotification struct {
	NotificationType string `json:"notificationType"`
	Subtype          string `json:"subtype"`
	NotificationUUID string `json:"notificationUUID"`
	Data             struct {
		AppID                 string `json:"appId"`
		BundleID              string `json:"bundleId"`
		BundleVersion         string `json:"bundleVersion"`
		Environment           string `json:"environment"`
		SignedTransactionInfo string `json:"signedTransactionInfo"`
		SignedRenewalInfo     string `json:"signedRenewalInfo"`
	} `json:"data"`
}
