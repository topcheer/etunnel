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
	"time"
)

const (
	appleServerAPIProduction = "https://api.storekit.itunes.apple.com"
	appleServerAPISandbox    = "https://api.storekit-sandbox.itunes.apple.com"
)

// appleNotificationName is "TYPE" or "TYPE/SUBTYPE" for the journal.
func appleNotificationName(typ, subtype string) string {
	if subtype == "" {
		return typ
	}
	return typ + "/" + subtype
}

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
	id := "apple:" + n.NotificationUUID
	done, claimed, ok := s.paymentClaim(w, id)
	if !ok {
		return
	}
	if done {
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
		return
	}
	if err := s.applyAppleNotification(n); err != nil {
		if claimed {
			s.abortPaymentEvent(id)
		}
		s.logf("appstore: %s/%s (%s): %v", n.NotificationType, n.Subtype, n.NotificationUUID, err)
		http.Error(w, "retry later", http.StatusInternalServerError)
		return
	}
	s.markPaymentEvent(id)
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
	s.logf("appstore: %s for %s (tx %s, %s, %s)", appleNotificationName(n.NotificationType, n.Subtype), email, tx.TransactionID, tx.ProductID, tx.Environment)
	s.appleAccts.link(email, tx.AppAccountToken, tx.OriginalTransactionID)
	switch n.NotificationType {
	case "SUBSCRIBED", "DID_RENEW", "OFFER_REDEEMED", "RENEWAL_EXTENDED", "RENEWAL_EXTENDED_AT_CHEAPER_PRICE",
		"ONE_TIME_CHARGE":
		// ONE_TIME_CHARGE is what Apple sends for a consumable (the short-domain
		// products); it was unhandled, so a purchase only ever landed through the
		// app's /verify call and a webhook-only delivery was dropped on the floor.
		if isDomainTarget(target) {
			_, err := s.applyAppleConsumable(email, target, tx)
			return err
		}
		_, err := s.applyAppleSubscription(email, target, tx, ren)
		return err
	case "DID_CHANGE_RENEWAL_PREF":
		// An upgrade arrives here, with the better product's transaction: Apple's
		// documentation - "Upgrades take effect immediately". It was treated as
		// a preference note only, so an upgrade the app could not verify (Apple's
		// API answered 500 at that moment) never took effect until the app
		// re-sent it. A downgrade carries the running plan's transaction; the
		// next period renews as the lower product and that renewal applies it.
		if n.Subtype == "UPGRADE" {
			_, err := s.applyAppleSubscription(email, target, tx, ren)
			return err
		}
		s.recordAppleRenewal(email, tx, ren)
		return nil
	case "DID_CHANGE_RENEWAL_STATUS", "PRICE_INCREASE_HAS_BEEN_INCREASED", "PRICE_INCREASE_HAS_BEEN_DECLINED", "GRACE_PERIOD_HAS_STARTED":
		s.recordAppleRenewal(email, tx, ren)
		return nil
	case "DID_FAIL_TO_RENEW":
		// The renewal that would have started a parked downgrade failed: it
		// is not coming, so the account must not fall back to it later.
		s.dropPendingPlan(email, tx.OriginalTransactionID)
		s.notifyUserAsync(email, "billing", "Payment issue", "Apple could not renew your etunnel subscription. Update your payment method to keep your plan.", nil)
		return nil
	case "EXPIRED", "GRACE_PERIOD_EXPIRED":
		s.expireAppleSubscription(email, tx)
		return nil
	case "REFUND", "REVOKE":
		if isDomainTarget(target) {
			s.revokeShortDomainEntitlement(email, tx.TransactionID)
			s.notifyUserAsync(email, "billing", "Purchase refunded", "Your short subdomain entitlement was refunded and released.", nil)
		} else {
			s.refundApple(email, tx)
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
//
// A lower plan that arrives while a better one is still running is not
// applied now. When its own period outlasts the running one it is parked
// as the account's pending plan and takes over when the better plan's
// period ends (takePendingPlan); that is what Apple means by a downgrade
// when StoreKit hands back a transaction for the new period. In the sandbox
// a downgrade tap instead handed back the Starter transaction the user held
// BEFORE the upgrade (seen live: a period ending seven hours before the
// running Pro one): it can never start, so it is neither applied nor parked.
// Both also cover a late or retried renewal of another subscription, which
// says nothing about today. deferred reports that the transaction was not
// applied; the caller tells the user, who just confirmed the purchase.
//
// Re-sending the period that is already running (the app does at every
// launch) changes nothing and keeps the plan parked behind it.
func (s *Server) applyAppleSubscription(email, tier string, tx appleTransaction, ren *appleRenewalInfo) (deferred bool, err error) {
	if _, ok := s.cfg.Tiers[tier]; !ok {
		return false, fmt.Errorf("etunnel: apple: product %q maps to unknown tier %q", tx.ProductID, tier)
	}
	expires := appleTime(tx.ExpiresDate)
	if expires.IsZero() || time.Now().After(expires) {
		s.logf("appstore: %s: transaction %s already expired (%s) - not granting %s", email, tx.TransactionID, expires.Format(time.RFC3339), tier)
		return false, nil
	}
	now := time.Now()
	var curTier string
	var curExpires time.Time
	changed, parked := false, false
	found, err := s.accounts.mutate(email, func(a *Account) {
		curTier, curExpires = a.Tier, a.ExpiresAt
		if s.tierRank(tier) < s.tierRank(a.Tier) && a.ExpiresAt.After(now) {
			deferred = true
			parked = expires.After(a.ExpiresAt) && s.parkLowerPlan(a, parkedPlan{tier: tier, product: tx.ProductID, origTx: tx.OriginalTransactionID, expires: expires}, now)
			return
		}
		a.Tier = tier
		if a.ExpiresAt.IsZero() || expires.After(a.ExpiresAt) {
			a.ExpiresAt = expires
		}
		a.LapsedAt = time.Time{}
		l := appleLink(a)
		l.AppAccountToken, l.OriginalTransactionID, l.ProductID = tx.AppAccountToken, tx.OriginalTransactionID, tx.ProductID
		l.Environment, l.ExpiresAt = tx.Environment, expires
		l.AutoRenew = ren == nil || ren.AutoRenewStatus == 1
		if changed = curTier != tier || !a.ExpiresAt.Equal(curExpires); changed {
			// A new period of this plan supersedes whatever was parked behind
			// the last one. The same period again leaves the parked plan alone.
			l.PendingTier, l.PendingProductID, l.PendingExpiresAt, l.PendingOriginalTransactionID = "", "", time.Time{}, ""
		}
	})
	if !found {
		return false, fmt.Errorf("etunnel: apple: account %q vanished during activation", email)
	}
	if err != nil {
		return false, fmt.Errorf("etunnel: apple: persist tier for %q: %w", email, err)
	}
	if deferred {
		if parked {
			s.logf("billing: apple %s: %s parked behind %s (runs until %s), starts at its end (tx %s)",
				email, tier, curTier, curExpires.Format(time.RFC3339), tx.TransactionID)
		} else {
			s.logf("billing: apple %s: %s tx %s (period ended %s, before the running %s) - not applied, not parked",
				email, tier, tx.TransactionID, expires.Format(time.RFC3339), curTier)
		}
		return true, nil
	}
	if !changed {
		// The same period again. The app re-sends the running transaction at
		// every launch, and after a downgrade tap too: StoreKit confirms the
		// purchase at once but hands back the group's CURRENT transaction, the
		// one still running (the new plan's transaction arrives with its first
		// renewal). Apple's SUBSCRIBED webhook and the app's /verify also carry
		// one purchase within milliseconds. Seen live: one sandbox purchase
		// "activated" seven times in three days, each with a push to the user
		// and a payment event to the admin chat. Nothing changed, so nothing
		// is announced.
		s.logf("billing: apple %s already on %s until %s (tx %s)", email, tier, expires.Format(time.RFC3339), tx.TransactionID)
		return false, nil
	}
	s.logf("billing: apple %s activated %s until %s (%s)", email, tier, expires.Format(time.RFC3339), tx.Environment)
	s.notifyPayment(email, tier)
	s.notifyUserAsync(email, "subscription", "Subscription active", fmt.Sprintf("%s plan active until %s.", s.planLabel(tier), expires.Format("Jan 2, 2006")), map[string]string{"tier": tier})
	return false, nil
}

// applyAppleConsumable applies a one-shot consumable (a sold subdomain unit:
// short-domain-N for one name of that length, custom-domain for one name of
// 4-63 characters) at most once per transactionId.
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
// The returned time is the purchase record's expiry (zero when the
// transaction was already applied), so the app can show the new date after
// a renewal.
func (s *Server) applyAppleConsumable(email, product string, tx appleTransaction) (time.Time, error) {
	if tx.RevocationDate != 0 {
		return time.Time{}, nil
	}
	// n is the length a short product buys; 0 is the custom-domain target,
	// which is never sold out and so never leaves a purchase unconsumed.
	n := 0
	if product != customDomainTarget {
		if n = shortDomainLen(product); n == 0 {
			return time.Time{}, fmt.Errorf("invalid short-domain product %q", product)
		}
	}
	already, soldOut := false, false
	grant, expires := shortGrantNone, time.Time{}
	now := time.Now()
	found, err := s.accounts.MutateShortStock(email, max(n, 1), func(a *Account, remaining int) bool {
		l := appleLink(a)
		if sliceContains(l.Consumed, tx.TransactionID) {
			already = true
			return false
		}
		// A renewal the owner started extends its record and takes no new
		// unit; any other purchase is a new unit, which needs a free name.
		if n == 0 {
			grant, expires = a.grantCustomDomain(tx.TransactionID, now)
		} else {
			grant, expires = a.grantShortDomain(n, tx.TransactionID, now, remaining)
		}
		if grant == shortGrantSoldOut {
			soldOut = true
			return false
		}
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
		return time.Time{}, fmt.Errorf("etunnel: apple: account %q vanished during consumable apply", email)
	case err != nil:
		return time.Time{}, fmt.Errorf("etunnel: apple: persist consumable for %q: %w", email, err)
	case already:
		s.logf("appstore: consumable tx %s already applied for %s", tx.TransactionID, email)
		return time.Time{}, nil
	case soldOut:
		return time.Time{}, fmt.Errorf("%w: tx %s (%d characters) for %s", errShortDomainSoldOut, tx.TransactionID, n, email)
	}
	kind := fmt.Sprintf("%d-character subdomain", n)
	if n == 0 {
		kind = "fixed subdomain"
	}
	if grant == shortGrantRenewal {
		s.logf("billing: apple %s renewed the %s of %s (tx %s) until %s", email, kind, product, tx.TransactionID, expires.Format(time.RFC3339))
		s.notifyUserAsync(email, "subscription", "Purchase complete", fmt.Sprintf("Your %s is renewed until %s.", kind, expires.Format("Jan 2, 2006")), nil)
		return expires, nil
	}
	s.logf("billing: apple %s redeemed %s (tx %s)", email, product, tx.TransactionID)
	s.notifyUserAsync(email, "subscription", "Purchase complete", fmt.Sprintf("Your %s purchase is active. Pick the name under Tunnels.", kind), nil)
	return expires, nil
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
		// Auto-renew off ends the subscription at its expiry: a lower plan
		// parked behind it is never going to start.
		s.dropPendingPlan(email, tx.OriginalTransactionID)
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
	// This notification and the renewal of the lower plan behind it cross
	// in the mail; whichever arrives first must not end the account.
	if s.takePendingPlan(email, time.Now()) != "" {
		s.logf("billing: apple %s: subscription ended, the plan parked behind it takes over", email)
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
			a.AppStore.PendingTier, a.AppStore.PendingProductID = "", ""
			a.AppStore.PendingExpiresAt, a.AppStore.PendingOriginalTransactionID = time.Time{}, ""
		}
	})
	if !s.accounts.DowngradeToFree(email) {
		return
	}
	s.kickSessionsByAccount(key, "Apple subscription "+why)
	s.logf("billing: apple %s downgraded (%s)", email, why)
	s.notifyUserAsync(email, "subscription", "Subscription ended", "Your Apple subscription ended; tunnels now run on the Free plan.", nil)
}

// parkedPlan is a lower plan waiting behind a better one that is still
// running.
type parkedPlan struct {
	tier, product, origTx string
	expires               time.Time
}

// parkLowerPlan records p as the plan that starts when the account's current
// period ends. It reports whether it did; a higher or an equally ranked plan,
// or one bought after the current period ran out, is applied at once by the
// caller.
func (s *Server) parkLowerPlan(a *Account, p parkedPlan, now time.Time) bool {
	if s.tierRank(p.tier) >= s.tierRank(a.Tier) || !a.ExpiresAt.After(now) {
		return false
	}
	l := appleLink(a)
	l.PendingTier, l.PendingProductID, l.PendingExpiresAt, l.PendingOriginalTransactionID = p.tier, p.product, p.expires, p.origTx
	return true
}

// notifyPlanChange tells the user that a plan they bought starts later.
func (s *Server) notifyPlanChange(email, curTier string, curExpires time.Time, next string) {
	s.notifyUserAsync(email, "subscription", "Plan change scheduled",
		fmt.Sprintf("%s plan active until %s, then it changes to %s.", s.planLabel(curTier), curExpires.Format("Jan 2, 2006"), s.planLabel(next)), nil)
}

// tierRank is how good a plan is: a higher rank is a better plan, 0 is
// Free or an unranked custom tier.
func (s *Server) tierRank(tier string) int {
	if t, ok := s.cfg.Tiers[tier]; ok && t != nil {
		return t.Rank
	}
	return 0
}

// planLabel names a tier for messages: its configured name, else its id.
func (s *Server) planLabel(tier string) string {
	if t, ok := s.cfg.Tiers[tier]; ok && t != nil && t.Name != "" {
		return t.Name
	}
	return tier
}

// takePendingPlan starts the plan parked behind the one that just ran out
// instead of dropping the account to Free. It returns the tier started, ""
// when nothing was waiting (none, expired, or no longer a configured
// plan). The link moves to the parked subscription, so a late notification
// for the ended plan reads as history (expireAppleSubscription).
func (s *Server) takePendingPlan(email string, now time.Time) string {
	var tier, product, orig string
	var until time.Time
	found, err := s.accounts.mutate(email, func(a *Account) {
		l := a.AppStore
		if l == nil || l.PendingTier == "" {
			return
		}
		tier, product, orig, until = l.PendingTier, l.PendingProductID, l.PendingOriginalTransactionID, l.PendingExpiresAt
		l.PendingTier, l.PendingProductID, l.PendingExpiresAt, l.PendingOriginalTransactionID = "", "", time.Time{}, ""
		if _, ok := s.cfg.Tiers[tier]; !ok || tier == "free" || !until.After(now) {
			tier = ""
			return
		}
		a.Tier, a.ExpiresAt, a.LapsedAt = tier, until, time.Time{}
		l.OriginalTransactionID, l.ProductID, l.ExpiresAt = orig, product, until
	})
	if !found {
		return ""
	}
	if err != nil {
		// The switch is in memory only. Report it as done: falling through
		// to Free would take a paid plan away because a write failed.
		s.logf("billing: %s: persist the pending %s plan: %v", email, tier, err)
	}
	return tier
}

// dropPendingPlan forgets the plan parked behind the current one when
// Apple is no longer going to make that change: the current subscription
// stopped renewing, or its renewal failed. origTx is the transaction the
// news is about; a different subscription's news leaves the parked plan
// alone.
func (s *Server) dropPendingPlan(email, origTx string) {
	s.accounts.Mutate(email, func(a *Account) {
		l := a.AppStore
		if l == nil || l.PendingTier == "" {
			return
		}
		if origTx != "" && origTx != l.OriginalTransactionID && origTx != l.PendingOriginalTransactionID {
			return
		}
		l.PendingTier, l.PendingProductID, l.PendingExpiresAt, l.PendingOriginalTransactionID = "", "", time.Time{}, ""
	})
}

// refundApple ends the plan a refunded or revoked transaction paid for.
// When that transaction belongs to a plan still parked behind the current
// one, only the parked plan goes: the current plan was not refunded.
func (s *Server) refundApple(email string, tx appleTransaction) {
	pending := false
	s.accounts.Mutate(email, func(a *Account) {
		l := a.AppStore
		if l == nil || l.PendingTier == "" || l.PendingOriginalTransactionID == "" {
			return
		}
		if l.PendingOriginalTransactionID == tx.OriginalTransactionID && l.OriginalTransactionID != tx.OriginalTransactionID {
			pending = true
			l.PendingTier, l.PendingProductID, l.PendingExpiresAt, l.PendingOriginalTransactionID = "", "", time.Time{}, ""
		}
	})
	if pending {
		s.logf("billing: apple %s: refund of the plan parked behind the current one - the current plan is kept", email)
		return
	}
	s.downgradeApple(email, "refunded")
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
	status, body := s.applyAppleTransaction(acct.Email, tx, s.appleIAP.BundleID, s.appleIAP.Products)
	writeJSON(w, status, body)
}

// applyAppleTransaction applies a transaction that decoded and verified
// against Apple's roots to one account, and answers the status and body to
// return. It is the whole of the companion app's /api/billing/apple/verify
// after authentication, and the partner endpoint (partner.go) runs the
// same steps for a purchase made in another app of this developer team:
// bundleID is the bundle the transaction must carry and products that
// app's product map. One code path, so a sold-out purchase, a replay or a
// refund behaves the same wherever the purchase was made.
func (s *Server) applyAppleTransaction(email string, tx appleTransaction, bundleID string, products map[string]string) (int, map[string]any) {
	if tx.BundleID != bundleID {
		return http.StatusBadRequest, map[string]any{"error": "transaction is for another app"}
	}
	target, known := products[tx.ProductID]
	if !known {
		return http.StatusBadRequest, map[string]any{"error": "unknown product " + tx.ProductID}
	}
	if tx.Environment == "Sandbox" && !s.appleIAP.sandboxAllowed(email) {
		return http.StatusForbidden, map[string]any{"error": "sandbox purchases are not accepted for this account"}
	}
	if err := s.appleServerCrossCheckFor(&tx, bundleID); err != nil {
		s.logf("appstore: server cross-check failed for %s: %v", email, err)
		return http.StatusBadGateway, map[string]any{"error": "App Store verification unavailable, try again"}
	}
	s.appleAccts.link(email, tx.AppAccountToken, tx.OriginalTransactionID)
	if tx.AppAccountToken != "" {
		s.accounts.Mutate(email, func(a *Account) { appleLink(a).AppAccountToken = tx.AppAccountToken })
	}
	resp := map[string]any{"ok": true, "productId": tx.ProductID, "productType": tx.ProductType, "environment": tx.Environment}
	switch {
	case tx.RevocationDate != 0:
		if isDomainTarget(target) {
			s.revokeShortDomainEntitlement(email, tx.TransactionID)
		} else {
			s.refundApple(email, tx)
		}
		resp["status"] = "revoked"
	case isDomainTarget(target):
		expires, err := s.applyAppleConsumable(email, target, tx)
		if err != nil {
			if errors.Is(err, errShortDomainSoldOut) {
				// Not consumed: the app keeps the transaction unfinished and the
				// next sync re-sends it, so it lands once a name is released.
				s.logf("appstore: sold out for %s: %v", email, err)
				return http.StatusConflict, map[string]any{
					"error": "sold out: every subdomain of this length is taken. Your purchase is kept and applied as soon as a name is released.",
					"code":  "short_domain_sold_out",
				}
			}
			s.logf("appstore: consumable for %s: %v", email, err)
			return http.StatusInternalServerError, map[string]any{"error": "could not apply purchase"}
		}
		resp["status"], resp["entitlement"] = "active", target
		// The record's expiry: after a renewal the app shows the new date.
		if !expires.IsZero() {
			resp["expiresAt"] = expires.UTC().Format(time.RFC3339)
		}
	case tx.ExpiresDate != 0 && appleTime(tx.ExpiresDate).Before(time.Now()):
		resp["status"] = "expired"
	default:
		deferred, err := s.applyAppleSubscription(email, target, tx, nil)
		if err != nil {
			s.logf("appstore: verify apply for %s: %v", email, err)
			return http.StatusInternalServerError, map[string]any{"error": "could not apply purchase"}
		}
		if deferred {
			// A downgrade: Apple confirmed the purchase, the plan changes when
			// the current period ends. Report it as such, with the plan that
			// is still running.
			resp["status"], resp["tier"] = "scheduled", target
			if cur, ok := s.accounts.LookupEmail(email); ok {
				resp["currentTier"] = cur.Tier
				resp["startsAt"] = cur.ExpiresAt.UTC().Format(time.RFC3339)
				s.notifyPlanChange(email, cur.Tier, cur.ExpiresAt, target)
			}
		} else {
			resp["status"], resp["tier"], resp["expiresAt"] = "active", target, appleTime(tx.ExpiresDate).UTC().Format(time.RFC3339)
		}
	}
	return http.StatusOK, resp
}

// appleServerCrossCheck asks the App Store Server API for the transaction
// (the authoritative record) when a server key is configured, and
// replaces *tx with Apple's copy. A mismatch between what the client
// claimed and what Apple holds therefore cannot grant anything.
func (s *Server) appleServerCrossCheck(tx *appleTransaction) error {
	return s.appleServerCrossCheckFor(tx, s.appleIAP.BundleID)
}

// appleServerCrossCheckFor is appleServerCrossCheck for a transaction of
// another app of this developer team: the request is signed for that app's
// bundle id, the only one the App Store Server API answers for it.
func (s *Server) appleServerCrossCheckFor(tx *appleTransaction, bundleID string) error {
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
	tok, err := appleServerJWT(cfg.KeyID, cfg.IssuerID, bundleID, cfg.ServerKey, time.Now())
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
	// Apple's API has blips: a sandbox upgrade got "http 500" (errorCode
	// 5000001) at the moment of purchase and 200 a minute later, and the app
	// could only show "verification unavailable". One retry before that.
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		resp, err = client.Do(req)
		if err == nil && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
		if attempt > 0 {
			break
		}
		if resp != nil {
			_ = resp.Body.Close()
			resp = nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(700 * time.Millisecond):
		}
	}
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
