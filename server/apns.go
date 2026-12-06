package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// APNs push relay for the mobile companion app (apps/ios). Devices are
// registered per account through /api/me/devices; notifyUser (notify.go)
// writes the in-app history and relays an alert through Apple's HTTP/2
// API using a provider token (ES256 JWT signed with an APNs auth key)
// instead of client certificates.

const (
	apnsProduction = "https://api.push.apple.com"
	apnsSandbox    = "https://api.sandbox.push.apple.com"
	// apnsTokenTTL stays well inside Apple's one-hour provider token limit.
	apnsTokenTTL = 50 * time.Minute
)

// errAPNSUnregistered makes notifyUser drop the device token (the app was
// uninstalled or the token rotated).
var errAPNSUnregistered = errors.New("etunnel: apns: device token unregistered")

type apnsError struct {
	status int
	reason string
}

func (e *apnsError) Error() string {
	return fmt.Sprintf("etunnel: apns: http %d: %s", e.status, e.reason)
}

// apnsConfig is the relay's static configuration (env: APNS_TEAM_ID,
// APNS_KEY_ID, APNS_PRIVATE_KEY, APNS_TOPIC, APNS_ENVIRONMENT=sandbox).
type apnsConfig struct {
	TeamID     string
	KeyID      string
	Topic      string // bundle id; defaults to APPLE_IAP_BUNDLE_ID
	PrivateKey []byte // PEM
	Sandbox    bool
}

func apnsFromEnv() apnsConfig {
	return apnsConfig{
		TeamID:     strings.TrimSpace(os.Getenv("APNS_TEAM_ID")),
		KeyID:      strings.TrimSpace(os.Getenv("APNS_KEY_ID")),
		Topic:      strings.TrimSpace(os.Getenv("APNS_TOPIC")),
		PrivateKey: []byte(loadPEMValue(os.Getenv("APNS_PRIVATE_KEY"))),
		Sandbox:    strings.EqualFold(strings.TrimSpace(os.Getenv("APNS_ENVIRONMENT")), "sandbox"),
	}
}

type apnsSender struct {
	cfg      apnsConfig
	key      *ecdsa.PrivateKey
	endpoint string       // base URL override (tests)
	client   *http.Client // transport override (tests)
	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// newAPNS returns nil (relay off) when APNs is not configured, and an
// error for a configured but unusable key so a typo fails startup loudly
// instead of silently dropping every push.
func newAPNS(cfg apnsConfig) (*apnsSender, error) {
	if cfg.TeamID == "" || cfg.KeyID == "" || len(cfg.PrivateKey) == 0 {
		return nil, nil
	}
	if cfg.Topic == "" {
		cfg.Topic = strings.TrimSpace(os.Getenv("APPLE_IAP_BUNDLE_ID"))
	}
	key, err := parseP256Key(cfg.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("etunnel: apns: APNS_PRIVATE_KEY: %w", err)
	}
	return &apnsSender{cfg: cfg, key: key}, nil
}

// bearer returns a cached provider token (Apple: valid <= 1 hour).
func (a *apnsSender) bearer(now time.Time) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && now.Before(a.tokenExp) {
		return a.token, nil
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"` + a.cfg.KeyID + `","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{"iss": a.cfg.TeamID, "iat": now.Unix(), "exp": now.Add(apnsTokenTTL).Unix()})
	if err != nil {
		return "", err
	}
	signing := hdr + "." + base64.RawURLEncoding.EncodeToString(claims)
	sig, err := signES256(a.key, signing)
	if err != nil {
		return "", err
	}
	a.token, a.tokenExp = signing+"."+sig, now.Add(apnsTokenTTL-time.Minute)
	return a.token, nil
}

func (a *apnsSender) base(env string) string {
	if a.endpoint != "" {
		return a.endpoint
	}
	if env == "sandbox" || a.cfg.Sandbox {
		return apnsSandbox
	}
	return apnsProduction
}

func (a *apnsSender) httpClient() *http.Client {
	if a.client != nil {
		return a.client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// push sends one alert to deviceToken. Unregistered/invalid tokens come
// back as errAPNSUnregistered so the caller can forget the device.
func (a *apnsSender) push(ctx context.Context, deviceToken, env, title, body string, data map[string]string) error {
	tok, err := a.bearer(time.Now())
	if err != nil {
		return err
	}
	payload := map[string]any{
		"aps": map[string]any{
			"alert": map[string]string{"title": title, "body": body},
			"sound": "default",
		},
	}
	if len(data) > 0 {
		payload["data"] = data
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base(env)+"/3/device/"+deviceToken, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "bearer "+tok)
	req.Header.Set("apns-topic", a.cfg.Topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("content-type", "application/json")
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	var e struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&e)
	if resp.StatusCode == http.StatusGone || e.Reason == "Unregistered" || e.Reason == "BadDeviceToken" || e.Reason == "DeviceTokenNotForTopic" {
		return errAPNSUnregistered
	}
	return &apnsError{status: resp.StatusCode, reason: e.Reason}
}

// signES256 signs message with key and returns the raw (r||s) JWS signature.
func signES256(key *ecdsa.PrivateKey, message string) (string, error) {
	sum := sha256.Sum256([]byte(message))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return base64.RawURLEncoding.EncodeToString(sig), nil
}

// parseP256Key reads a PKCS#8 (Apple .p8) or SEC1 EC P-256 private key.
func parseP256Key(keyPEM []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if ek, ok := k.(*ecdsa.PrivateKey); ok {
			return ek, nil
		}
	}
	return x509.ParseECPrivateKey(block.Bytes)
}
