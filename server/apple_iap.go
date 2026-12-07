package server

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	appleServerAPIProduction = "https://api.storekit.itunes.apple.com"
	appleServerAPISandbox    = "https://api.storekit-sandbox.itunes.apple.com"
)

// handleAppStoreWebhook receives App Store Server Notifications V2. The
// JWS signedPayload is verified against Apple's root, de-duplicated by
// notificationUUID through the shared payment-event window (payments.go)
// and applied; a 5xx makes Apple retry.
func (s *Server) handleAppStoreWebhook(w http.ResponseWriter, r *http.Request) {
	if !s.appleIAP.enabled() {
		http.Error(w, "not configured", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	var req struct {
		SignedPayload string `json:"signedPayload"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.SignedPayload == "" {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	payload, err := verifyAppleJWS(req.SignedPayload, s.appleIAP.Roots, time.Now())
	if err != nil {
		s.logf("appstore: webhook: %v", err)
		http.Error(w, "bad signed payload", http.StatusBadRequest)
		return
	}
	var n appleNotification
	if err := json.Unmarshal(payload, &n); err != nil || n.NotificationUUID == "" {
		http.Error(w, "bad notification", http.StatusBadRequest)
		return
	}
	if paymentEventSeen("apple:" + n.NotificationUUID) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	if err := s.applyAppleNotification(n); err != nil {
		s.logf("appstore: %s/%s (%s): %v", n.NotificationType, n.Subtype, n.NotificationUUID, err)
		http.Error(w, "retry later", http.StatusInternalServerError)
		return
	}
	markPaymentEvent("apple:" + n.NotificationUUID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) decodeAppleTransaction(jws string) (appleTransaction, error) {
	payload, err := verifyAppleJWS(jws, s.appleIAP.Roots, time.Now())
	if err != nil {
		return appleTransaction{}, err
	}
	var tx appleTransaction
	if err := json.Unmarshal(payload, &tx); err != nil {
		return appleTransaction{}, fmt.Errorf("etunnel: apple: transaction: %w", err)
	}
	return tx, nil
}

func (s *Server) decodeAppleRenewal(jws string) *appleRenewalInfo {
	if jws == "" {
		return nil
	}
	payload, err := verifyAppleJWS(jws, s.appleIAP.Roots, time.Now())
	if err != nil {
		return nil
	}
	var ri appleRenewalInfo
	if json.Unmarshal(payload, &ri) != nil {
		return nil
	}
	return &ri
}

// applyAppleNotification credits/revokes the entitlement for one verified
// notification. Returning an error answers 5xx so Apple retries.
func (s *Server) applyAppleNotification(n appleNotification) error {
	if n.NotificationType == "TEST" {
		s.logf("appstore: TEST notification received (environment %s)", n.Data.Environment)
		return nil
	}
	if n.Data.SignedTransactionInfo == "" {
		s.logf("appstore: %s/%s carried no transaction - ignored", n.NotificationType, n.Subtype)
		return nil
	}
	tx, err := s.decodeAppleTransaction(n.Data.SignedTransactionInfo)
	if err != nil {
		return err
	}
	if tx.BundleID != "" && tx.BundleID != s.appleIAP.BundleID {
		s.logf("appstore: ignoring notification for bundle %q (ours %q)", tx.BundleID, s.appleIAP.BundleID)
		return nil
	}
	target, known := s.appleIAP.Products[tx.ProductID]
	if !known {
		// Not an error: a product this server does not map must not wedge
		// Apple's retry queue.
		s.logf("appstore: unmapped product %q (tx %s) - add it to APPLE_IAP_PRODUCTS", tx.ProductID, tx.TransactionID)
		return nil
	}
	email, _ := s.appleAccts.lookup(tx.AppAccountToken, tx.OriginalTransactionID)
	if email == "" {
		// Accounts created since the index was built: one rebuild.
		s.appleAccts.rebuild(s.accounts.List())
		email, _ = s.appleAccts.lookup(tx.AppAccountToken, tx.OriginalTransactionID)
	}
	if email == "" {
		s.logf("appstore: tx %s (%s) has no linked account (token %q, orig %s) - not credited; the user must sign in to the app and restore the purchase",
			tx.TransactionID, tx.ProductID, tx.AppAccountToken, tx.OriginalTransactionID)
		return nil
	}
	if tx.Environment == "Sandbox" && !s.appleIAP.sandboxAllowed(email) {
		s.logf("appstore: sandbox tx %s for %s ignored (not in APPLE_IAP_SANDBOX_EMAILS)", tx.TransactionID, email)
		return nil
	}
	ren := s.decodeAppleRenewal(n.Data.SignedRenewalInfo)
	s.appleAccts.link(email, tx.AppAccountToken, tx.OriginalTransactionID)
	switch n.NotificationType {
	case "SUBSCRIBED", "DID_RENEW", "OFFER_REDEEMED", "RENEWAL_EXTENDED", "RENEWAL_EXTENDED_AT_CHEAPER_PRICE",
		"ONE_TIME_CHARGE":
		// ONE_TIME_CHARGE is what Apple sends for a consumable (the short-domain
		// products); it was unhandled, so a purchase only ever landed through the
		// app's /verify call and a webhook-only delivery was dropped on the floor.
		if strings.HasPrefix(target, "short-domain-") {
			return s.applyAppleConsumable(email, target, tx)
		}
		return s.applyAppleSubscription(email, target, tx, ren)
	case "DID_CHANGE_RENEWAL_STATUS", "DID_CHANGE_RENEWAL_PREF", "PRICE_INCREASE_HAS_BEEN_INCREASED", "PRICE_INCREASE_HAS_BEEN_DECLINED", "GRACE_PERIOD_HAS_STARTED":
		s.recordAppleRenewal(email, tx, ren)
		return nil
	case "DID_FAIL_TO_RENEW":
		s.notifyUserAsync(email, "billing", "Payment issue", "Apple could not renew your etunnel subscription. Update your payment method to keep your plan.", nil)
		return nil
	case "EXPIRED", "GRACE_PERIOD_EXPIRED":
		s.expireAppleSubscription(email, tx)
		return nil
	case "REFUND", "REVOKE":
		if strings.HasPrefix(target, "short-domain-") {
			s.revokeShortDomainEntitlement(email)
			s.notifyUserAsync(email, "billing", "Purchase refunded", "Your short subdomain entitlement was refunded and released.", nil)
		} else {
			s.downgradeApple(email, "refunded")
		}
		return nil
	case "CONSUMPTION_REQUEST":
		s.logf("appstore: consumption request for %s (tx %s)", email, tx.TransactionID)
		return nil
	default:
		s.logf("appstore: unhandled notification %s/%s for %s - ignored", n.NotificationType, n.Subtype, email)
		return nil
	}
}

// applyAppleSubscription grants the tier until Apple's expiresDate, never
// shortening a longer entitlement the account already holds (e.g. a web
// period bought meanwhile).
func (s *Server) applyAppleSubscription(email, tier string, tx appleTransaction, ren *appleRenewalInfo) error {
	if _, ok := s.cfg.Tiers[tier]; !ok {
		return fmt.Errorf("etunnel: apple: product %q maps to unknown tier %q", tx.ProductID, tier)
	}
	expires := appleTime(tx.ExpiresDate)
	if expires.IsZero() || time.Now().After(expires) {
		s.logf("appstore: %s: transaction %s already expired (%s) - not granting %s", email, tx.TransactionID, expires.Format(time.RFC3339), tier)
		return nil
	}
	found, err := s.accounts.mutate(email, func(a *Account) {
		a.Tier = tier
		if a.ExpiresAt.IsZero() || expires.After(a.ExpiresAt) {
			a.ExpiresAt = expires
		}
		a.LapsedAt = time.Time{}
		l := appleLink(a)
		l.AppAccountToken, l.OriginalTransactionID, l.ProductID = tx.AppAccountToken, tx.OriginalTransactionID, tx.ProductID
		l.Environment, l.ExpiresAt = tx.Environment, expires
		l.AutoRenew = ren == nil || ren.AutoRenewStatus == 1
	})
	if !found {
		return fmt.Errorf("etunnel: apple: account %q vanished during activation", email)
	}
	if err != nil {
		return fmt.Errorf("etunnel: apple: persist tier for %q: %w", email, err)
	}
	s.logf("billing: apple %s activated %s until %s (%s)", email, tier, expires.Format(time.RFC3339), tx.Environment)
	s.notifyPayment(email, tier)
	plan := tier
	if t := s.cfg.Tiers[tier]; t != nil {
		plan = t.Name
	}
	s.notifyUserAsync(email, "subscription", "Subscription active", fmt.Sprintf("%s plan active until %s.", plan, expires.Format("Jan 2, 2006")), map[string]string{"tier": tier})
	return nil
}

// applyAppleConsumable applies a one-shot consumable (short subdomain
// entitlement: one name of the product's length) at most once per
// transactionId.
//
// The consumed check, the stock check, the grant and the marker are ONE
// critical section. Apple's ONE_TIME_CHARGE webhook and the app's /verify
// call carry the same transaction within milliseconds of each other; the
// old check-then-apply split let both pass the check before either wrote
// the marker, so the entitlement was granted twice and the transaction id
// recorded twice (seen live: one sandbox transaction twice in `consumed`).
//
// When every name of the length is taken the purchase is left UNCONSUMED
// and errShortDomainSoldOut is returned: the webhook answers 5xx so Apple
// re-sends the notification, and the app keeps the transaction unfinished
// and re-sends it - it is applied as soon as a name is released.
func (s *Server) applyAppleConsumable(email, product string, tx appleTransaction) error {
	if tx.RevocationDate != 0 {
		return nil
	}
	n := shortDomainLen(product)
	if n == 0 {
		return fmt.Errorf("invalid short-domain product %q", product)
	}
	already, soldOut := false, false
	now := time.Now()
	found, err := s.accounts.MutateShortStock(email, n, func(a *Account, remaining int) bool {
		l := appleLink(a)
		if sliceContains(l.Consumed, tx.TransactionID) {
			already = true
			return false
		}
		if !shortStockFits(a, n, remaining, now) {
			soldOut = true
			return false
		}
		a.PaidShort = &ShortDomain{Len: n, ExpiresAt: now.Add(subscriptionPeriod)}
		l.Consumed = append(l.Consumed, tx.TransactionID)
		if len(l.Consumed) > 50 {
			l.Consumed = l.Consumed[len(l.Consumed)-50:]
		}
		l.AppAccountToken, l.OriginalTransactionID, l.Environment = tx.AppAccountToken, tx.OriginalTransactionID, tx.Environment
		return true
	})
	switch {
	case !found:
		// The Apple paths resolved this email from an existing account; one
		// deleted in between must not be resurrected with a credit.
		return fmt.Errorf("etunnel: apple: account %q vanished during consumable apply", email)
	case err != nil:
		return fmt.Errorf("etunnel: apple: persist consumable for %q: %w", email, err)
	case already:
		s.logf("appstore: consumable tx %s already applied for %s", tx.TransactionID, email)
		return nil
	case soldOut:
		return fmt.Errorf("%w: tx %s (%d characters) for %s", errShortDomainSoldOut, tx.TransactionID, n, email)
	}
	s.logf("billing: apple %s redeemed %s (tx %s)", email, product, tx.TransactionID)
	s.notifyUserAsync(email, "subscription", "Purchase complete", fmt.Sprintf("Your %d-character subdomain purchase is active. Pick the name under Tunnels.", n), nil)
	return nil
}

// recordAppleRenewal keeps the auto-renew flag current and tells the user
// when auto-renew was switched off.
func (s *Server) recordAppleRenewal(email string, tx appleTransaction, ren *appleRenewalInfo) {
	if ren == nil {
		return
	}
	wasOn := false
	var expires time.Time
	s.accounts.Mutate(email, func(a *Account) {
		l := appleLink(a)
		wasOn = l.AutoRenew
		l.AutoRenew = ren.AutoRenewStatus == 1
		l.Environment = tx.Environment
		expires = a.ExpiresAt
	})
	if wasOn && ren.AutoRenewStatus != 1 {
		s.notifyUserAsync(email, "subscription", "Auto-renew turned off", fmt.Sprintf("Your subscription will not renew and ends on %s.", expires.Format("Jan 2, 2006")), nil)
	}
}

// expireAppleSubscription downgrades only when the Apple subscription is
// what was keeping the tier: a longer entitlement from another channel
// stays until its own expiry (the tier reaper handles it).
func (s *Server) expireAppleSubscription(email string, tx appleTransaction) {
	var tier, orig string
	var expires time.Time
	s.accounts.Mutate(email, func(a *Account) {
		tier, expires = a.Tier, a.ExpiresAt
		if a.AppStore != nil {
			orig = a.AppStore.OriginalTransactionID
		}
	})
	if tier == "" || tier == "free" {
		return
	}
	if orig != "" && tx.OriginalTransactionID != "" && orig != tx.OriginalTransactionID {
		return // another subscription owns the account now
	}
	if expires.After(time.Now()) {
		s.logf("appstore: %s: subscription expired but the tier runs until %s (other channel) - kept", email, expires.Format(time.RFC3339))
		return
	}
	s.downgradeApple(email, "expired")
}

// downgradeApple ends a refund/expiration: Free tier, tunnels kicked.
func (s *Server) downgradeApple(email, why string) {
	var key string
	s.accounts.Mutate(email, func(a *Account) {
		key = a.APIKey
		if a.AppStore != nil {
			a.AppStore.ExpiresAt = time.Now()
			a.AppStore.AutoRenew = false
		}
	})
	if !s.accounts.DowngradeToFree(email) {
		return
	}
	s.kickSessionsByAccount(key, "Apple subscription "+why)
	s.logf("billing: apple %s downgraded (%s)", email, why)
	s.notifyUserAsync(email, "subscription", "Subscription ended", "Your Apple subscription ended; tunnels now run on the Free plan.", nil)
}

// handleAppleVerify is the client-side verification the companion app
// calls after a StoreKit purchase/restore: the signed transaction is
// verified against Apple's root (and, when configured, cross-checked with
// the App Store Server API), bound to the caller's account, and applied.
func (s *Server) handleAppleVerify(w http.ResponseWriter, r *http.Request) {
	if !s.appleIAP.enabled() {
		http.Error(w, "not configured", http.StatusServiceUnavailable)
		return
	}
	acct, ok := s.requireAPIKey(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		SignedTransaction string `json:"signedTransaction"`
	}
	if err := jsonDecodeBody(r, &req); err != nil || req.SignedTransaction == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "signedTransaction (JWS) required"})
		return
	}
	tx, err := s.decodeAppleTransaction(req.SignedTransaction)
	if err != nil {
		s.logf("appstore: verify for %s: %v", acct.Email, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid signed transaction"})
		return
	}
	if tx.BundleID != s.appleIAP.BundleID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "transaction is for another app"})
		return
	}
	target, known := s.appleIAP.Products[tx.ProductID]
	if !known {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown product " + tx.ProductID})
		return
	}
	if tx.Environment == "Sandbox" && !s.appleIAP.sandboxAllowed(acct.Email) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "sandbox purchases are not accepted for this account"})
		return
	}
	if err := s.appleServerCrossCheck(&tx); err != nil {
		s.logf("appstore: server cross-check failed for %s: %v", acct.Email, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "App Store verification unavailable, try again"})
		return
	}
	s.appleAccts.link(acct.Email, tx.AppAccountToken, tx.OriginalTransactionID)
	if tx.AppAccountToken != "" {
		s.accounts.Mutate(acct.Email, func(a *Account) { appleLink(a).AppAccountToken = tx.AppAccountToken })
	}
	resp := map[string]any{"ok": true, "productId": tx.ProductID, "productType": tx.ProductType, "environment": tx.Environment}
	switch {
	case tx.RevocationDate != 0:
		if strings.HasPrefix(target, "short-domain-") {
			s.revokeShortDomainEntitlement(acct.Email)
		} else {
			s.downgradeApple(acct.Email, "refunded")
		}
		resp["status"] = "revoked"
	case strings.HasPrefix(target, "short-domain-"):
		if err := s.applyAppleConsumable(acct.Email, target, tx); err != nil {
			if errors.Is(err, errShortDomainSoldOut) {
				// Not consumed: the app keeps the transaction unfinished and the
				// next sync re-sends it, so it lands once a name is released.
				s.logf("appstore: sold out for %s: %v", acct.Email, err)
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": "sold out: every subdomain of this length is taken. Your purchase is kept and applied as soon as a name is released.",
					"code":  "short_domain_sold_out",
				})
				return
			}
			s.logf("appstore: consumable for %s: %v", acct.Email, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not apply purchase"})
			return
		}
		resp["status"], resp["entitlement"] = "active", target
	case tx.ExpiresDate != 0 && appleTime(tx.ExpiresDate).Before(time.Now()):
		resp["status"] = "expired"
	default:
		if err := s.applyAppleSubscription(acct.Email, target, tx, nil); err != nil {
			s.logf("appstore: verify apply for %s: %v", acct.Email, err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not apply purchase"})
			return
		}
		resp["status"], resp["tier"], resp["expiresAt"] = "active", target, appleTime(tx.ExpiresDate).UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

// appleServerCrossCheck asks the App Store Server API for the transaction
// (the authoritative record) when a server key is configured, and
// replaces *tx with Apple's copy. A mismatch between what the client
// claimed and what Apple holds therefore cannot grant anything.
func (s *Server) appleServerCrossCheck(tx *appleTransaction) error {
	cfg := s.appleIAP
	if !cfg.serverAPI() {
		return nil
	}
	if tx.TransactionID == "" {
		return fmt.Errorf("etunnel: apple: transaction has no id")
	}
	base := cfg.ServerURL
	if base == "" {
		if tx.Environment == "Sandbox" {
			base = appleServerAPISandbox
		} else {
			base = appleServerAPIProduction
		}
	}
	tok, err := appleServerJWT(cfg.KeyID, cfg.IssuerID, cfg.BundleID, cfg.ServerKey, time.Now())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/inApps/v1/transactions/"+tx.TransactionID, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("etunnel: apple: server api: http %d for tx %s", resp.StatusCode, tx.TransactionID)
	}
	var out struct {
		SignedTransactionInfo string `json:"signedTransactionInfo"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.SignedTransactionInfo == "" {
		return fmt.Errorf("etunnel: apple: server api: empty transaction response")
	}
	server, err := s.decodeAppleTransaction(out.SignedTransactionInfo)
	if err != nil {
		return fmt.Errorf("etunnel: apple: server api: %w", err)
	}
	if server.TransactionID != tx.TransactionID || server.ProductID != tx.ProductID {
		return fmt.Errorf("etunnel: apple: server api: transaction %s does not match the client's", server.TransactionID)
	}
	*tx = server
	return nil
}

// appleServerJWT builds the ES256 bearer token for the App Store Server
// API (5-minute lifetime, Apple's documented claims): iss is the
// In-App Purchase key's issuer id, aud is appstoreconnect-v1 and bid is the
// app's bundle id - In-App Purchase keys are app-scoped and Apple answers
// 401 to a token without bid.
func appleServerJWT(keyID, issuer, bundleID string, keyPEM []byte, now time.Time) (string, error) {
	key, err := parseP256Key(keyPEM)
	if err != nil {
		return "", fmt.Errorf("etunnel: apple: APPLE_IAP_PRIVATE_KEY: %w", err)
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"` + keyID + `","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iss": issuer, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
		"aud": "appstoreconnect-v1", "bid": bundleID,
	})
	if err != nil {
		return "", err
	}
	signing := hdr + "." + base64.RawURLEncoding.EncodeToString(claims)
	sig, err := signES256(key, signing)
	if err != nil {
		return "", err
	}
	return signing + "." + sig, nil
}

// appleRootsFromDER builds a pool from DER-encoded roots (tests).
func appleRootsFromDER(ders ...[]byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	for _, der := range ders {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		pool.AddCert(c)
	}
	return pool, nil
}
