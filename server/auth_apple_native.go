package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Native Sign in with Apple for the iOS companion app (apps/ios): the ONLY
// login the app offers. Unlike the web code flow (auth.go) nothing exchanges a
// code with Apple to vouch for the token - the app obtains the identity token
// with ASAuthorizationAppleIDProvider and posts it here - so the token itself
// is verified: signature against Apple's rotating JWKS, then issuer, audience,
// expiry and a per-request nonce (Apple embeds SHA-256(nonce) in the token, so
// a captured token cannot be replayed by another client).
//
// POST /api/auth/apple {identityToken, nonce, name} -> {apiKey, email, tier}

const (
	appleJWKSURL    = "https://appleid.apple.com/auth/keys"
	appleJWKSMaxAge = 6 * time.Hour
	// appleAuthFailureWindow throttles rejected attempts per IP (successful
	// sign-ins are never throttled).
	appleAuthFailureWindow = time.Second
)

// appleAuthLimiter is the package-default bucket for hand-built Servers.
var appleAuthLimiter = &registerLimiter{seen: make(map[string]time.Time)}

func (s *Server) appleAuthLimiterFor() *registerLimiter {
	if s.appleAuthLimiter != nil {
		return s.appleAuthLimiter
	}
	return appleAuthLimiter
}

// appleSignKey is one entry of Apple's JWKS. Apple signs identity tokens with
// RSA (RS256); the EC form is accepted so a rotation to P-256 needs no release.
type appleSignKey struct {
	alg string
	rsa *rsa.PublicKey
	ec  *ecdsa.PublicKey
}

func (k *appleSignKey) verify(signing string, sig []byte) bool {
	sum := sha256.Sum256([]byte(signing))
	switch {
	case k.alg == "RS256" && k.rsa != nil:
		return rsa.VerifyPKCS1v15(k.rsa, crypto.SHA256, sum[:], sig) == nil
	case k.alg == "ES256" && k.ec != nil:
		if len(sig) != 64 {
			return false
		}
		return ecdsa.Verify(k.ec, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	}
	return false
}

// appleJWKS caches Apple's public signing keys (kid -> key).
type appleJWKS struct {
	mu      sync.Mutex
	url     string
	keys    map[string]*appleSignKey
	fetched time.Time
}

var appleKeys = &appleJWKS{url: appleJWKSURL}

// key resolves kid/alg, refetching on a miss or once the cache ages out. When
// Apple is unreachable a cached key still answers: stale beats locking every
// iPhone user out during an Apple blip.
func (j *appleJWKS) key(kid, alg string, now time.Time) (*appleSignKey, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if k, ok := j.keys[kid]; ok && k.alg == alg && now.Sub(j.fetched) < appleJWKSMaxAge {
		return k, nil
	}
	keys, err := j.fetch()
	if err != nil {
		if k, ok := j.keys[kid]; ok && k.alg == alg {
			return k, nil
		}
		return nil, err
	}
	j.keys, j.fetched = keys, now
	k, ok := keys[kid]
	if !ok || k.alg != alg {
		return nil, fmt.Errorf("no %s key for kid %q", alg, kid)
	}
	return k, nil
}

func (j *appleJWKS) fetch() (map[string]*appleSignKey, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, j.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := oauthHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Keys []struct {
			Kty, Crv, X, Y, N, E, Kid, Alg string
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	keys := make(map[string]*appleSignKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kid == "" {
			continue
		}
		switch {
		case k.Kty == "RSA" && (k.Alg == "" || k.Alg == "RS256"):
			if n, err := base64.RawURLEncoding.DecodeString(k.N); err == nil {
				if e, err := base64.RawURLEncoding.DecodeString(k.E); err == nil {
					keys[k.Kid] = &appleSignKey{alg: "RS256", rsa: &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}}
				}
			}
		case k.Kty == "EC" && k.Crv == "P-256" && (k.Alg == "" || k.Alg == "ES256"):
			xb, errX := base64.RawURLEncoding.DecodeString(k.X)
			yb, errY := base64.RawURLEncoding.DecodeString(k.Y)
			if errX == nil && errY == nil {
				keys[k.Kid] = &appleSignKey{alg: "ES256", ec: &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}}
			}
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("jwks: no usable keys")
	}
	return keys, nil
}

// appleIdentity is the verified subset of an Apple identity token.
type appleIdentity struct {
	subject, email string
	emailVerified  bool
	nonce          string
}

// verifyAppleIdentityToken checks the signature and the registered claims.
// Audiences are the clients this server answers for: the web Services ID and
// the iOS bundle ID (a native token's aud is the bundle id).
func verifyAppleIdentityToken(token string, now time.Time, audiences map[string]bool) (*appleIdentity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	var hdr struct{ Alg, Kid string }
	if err := decodeJWTPart(parts[0], &hdr); err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	if hdr.Alg != "RS256" && hdr.Alg != "ES256" {
		return nil, fmt.Errorf("alg %q", hdr.Alg)
	}
	if hdr.Kid == "" {
		return nil, errors.New("no kid")
	}
	// The key must be of the algorithm the header names: an RS256 key can
	// never be talked into verifying an EC signature or the other way round.
	key, err := appleKeys.key(hdr.Kid, hdr.Alg, now)
	if err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("bad signature encoding")
	}
	if !key.verify(parts[0]+"."+parts[1], sig) {
		return nil, errors.New("bad signature")
	}
	var claims struct {
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"`
		Nonce         string `json:"nonce"`
		Iss           string `json:"iss"`
		Aud           string `json:"aud"`
		Exp           int64  `json:"exp"`
	}
	if err := decodeJWTPart(parts[1], &claims); err != nil {
		return nil, fmt.Errorf("claims: %w", err)
	}
	if claims.Iss != "https://appleid.apple.com" {
		return nil, fmt.Errorf("issuer %q", claims.Iss)
	}
	if claims.Aud == "" || !audiences[claims.Aud] {
		return nil, fmt.Errorf("audience %q not allowed", claims.Aud)
	}
	// 60 s of leeway for clock drift between this host and Apple.
	if claims.Exp == 0 || now.Unix() > claims.Exp+60 {
		return nil, errors.New("token expired")
	}
	if claims.Sub == "" || len(claims.Sub) > 255 {
		return nil, errors.New("bad subject")
	}
	id := &appleIdentity{
		subject: claims.Sub,
		email:   strings.ToLower(strings.TrimSpace(claims.Email)),
		nonce:   claims.Nonce,
	}
	// email_verified is a bool in newer tokens, "true"/"false" in older ones.
	switch v := claims.EmailVerified.(type) {
	case bool:
		id.emailVerified = v
	case string:
		id.emailVerified = v == "true"
	}
	return id, nil
}

func decodeJWTPart(part string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// cleanDisplayName bounds the name the app forwards from the first
// authorization (Apple delivers it exactly once).
func cleanDisplayName(name string) string {
	// Cap by characters, never splitting a multi-byte rune.
	if r := []rune(strings.TrimSpace(name)); len(r) > 80 {
		name = string(r[:80])
	}
	// Control characters never belong in a display name; whitespace runs
	// (tabs, newlines included) collapse to single spaces.
	name = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case r < ' ' || r == 0x7f:
			return -1
		}
		return r
	}, name)
	return strings.Join(strings.Fields(name), " ")
}

// appleAudiences lists the client ids whose identity tokens this server takes.
func (s *Server) appleAudiences() map[string]bool {
	out := map[string]bool{}
	for _, id := range []string{s.auth.appleID, s.appleIAP.BundleID} {
		if id != "" {
			out[id] = true
		}
	}
	return out
}

// handleAppleNativeSignIn is POST /api/auth/apple: verify the token, map the
// Apple subject to an account (find-or-create, shared with the web flow) and
// hand back its API key. The app keeps that key in the keychain; the user
// never sees or types a key.
func (s *Server) handleAppleNativeSignIn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.auth.appleID == "" {
		http.Error(w, "apple sign-in not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		IdentityToken string `json:"identityToken"`
		Nonce         string `json:"nonce"`
		Name          string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil || req.IdentityToken == "" || req.Nonce == "" {
		http.Error(w, `{"error":"identityToken and nonce required"}`, http.StatusBadRequest)
		return
	}
	reject := func(reason string) {
		s.logf("auth: apple native sign-in rejected: %s", reason)
		if !s.appleAuthLimiterFor().allow(remoteIP(r), appleAuthFailureWindow) {
			http.Error(w, "too many attempts, retry later", http.StatusTooManyRequests)
			return
		}
		http.Error(w, `{"error":"invalid Apple identity token"}`, http.StatusUnauthorized)
	}
	id, err := verifyAppleIdentityToken(req.IdentityToken, time.Now(), s.appleAudiences())
	if err != nil {
		reject(err.Error())
		return
	}
	if id.nonce == "" || id.nonce != sha256Hex(req.Nonce) {
		reject("nonce mismatch")
		return
	}
	if id.email == "" {
		// Apple only includes the email on the FIRST authorization; later
		// logins carry just the stable subject (same as the web flow, #215).
		id.email = fmt.Sprintf("%s@users.noreply.apple.com", id.subject)
		id.emailVerified = true
	}
	// #215: an email the provider has not verified must never reach the
	// find-or-create logic - it would claim (and rotate the key of) any
	// pre-registered address.
	if !id.emailVerified {
		s.logf("auth: apple native login rejected: email %q not verified (subject %s)", id.email, id.subject)
		http.Error(w, "email not verified by provider", http.StatusForbidden)
		return
	}
	name := cleanDisplayName(req.Name)
	acct, err := s.oauthFindOrCreate("apple", &oauthIdentityRes{subject: id.subject, email: id.email, name: name, emailVerified: true})
	if err != nil {
		http.Error(w, "account create failed", http.StatusUnprocessableEntity)
		return
	}
	// A returning user whose account predates the name keeps the first one
	// that arrives; an existing name is never overwritten.
	if name != "" {
		s.accounts.Mutate(acct.Email, func(a *Account) {
			if a.Name == "" {
				a.Name = name
			}
		})
	}
	current, ok := s.accounts.LookupEmail(acct.Email)
	if !ok {
		http.Error(w, "account unavailable", http.StatusUnprocessableEntity)
		return
	}
	s.logf("auth: apple native sign-in: %s", current.Email)
	writeJSON(w, http.StatusOK, map[string]string{"apiKey": current.APIKey, "email": current.Email, "tier": current.Tier})
}
