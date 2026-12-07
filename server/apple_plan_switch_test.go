package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests follow one subscription group through a plan change: a
// downgrade is confirmed by Apple at once but starts at the next renewal,
// and the account must do the same.

var notifSeq int64

// notifID makes a notification UUID unique across tests: the payment-event
// window de-duplicates by UUID and is shared by the whole test binary.
func notifID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, atomic.AddInt64(&notifSeq, 1))
}

func starterTransaction(id, orig string, expires time.Time) appleTransaction {
	tx := proTransaction(id, orig, expires)
	tx.ProductID = appleTestStarter
	return tx
}

// verifyApple is what the app does with a transaction right after the
// purchase sheet: POST its JWS to /api/billing/apple/verify.
func verifyApple(t *testing.T, s *Server, key, jws string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/billing/apple/verify", strings.NewReader(`{"signedTransaction":`+jsonStr(jws)+`}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	s.handleAppleVerify(w, r)
	return w
}

// postAppleWithRenewal is a notification that also carries signedRenewalInfo.
func postAppleWithRenewal(t *testing.T, ca *appleTestCA, s *Server, typ, uuid string, tx appleTransaction, ren appleRenewalInfo) *httptest.ResponseRecorder {
	t.Helper()
	signed := ca.jws(t, map[string]any{
		"notificationType": typ, "notificationUUID": uuid,
		"data": map[string]any{
			"bundleId":              tx.BundleID,
			"environment":           tx.Environment,
			"signedTransactionInfo": ca.jws(t, tx, "ES256"),
			"signedRenewalInfo":     ca.jws(t, ren, "ES256"),
		},
	}, "ES256")
	return postApple(t, s, signed)
}

// expireNow moves the account's period end into the past without waiting
// for it: the plan has run out, nothing else has changed.
func expireNow(t *testing.T, s *Server, email string) {
	t.Helper()
	s.accounts.Mutate(email, func(a *Account) { a.ExpiresAt = time.Now().Add(-time.Minute) })
}

// subscribePro parks a Pro subscription (20 days left) on a fresh account
// and returns the account with the period end.
func subscribePro(t *testing.T, s *Server, ca *appleTestCA, email string) (Account, time.Time) {
	t.Helper()
	cp := appleTestAccount(t, s, email)
	linkApple(t, s, cp.Email, appleTestAppToken)
	proEnd := time.Now().Add(20 * 24 * time.Hour).Truncate(time.Second)
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", notifID("n-pro"), proTransaction("tx-p", "orig-p", proEnd))); w.Code != http.StatusOK {
		t.Fatalf("subscribe: %d", w.Code)
	}
	return cp, proEnd
}

// TestAppleDowngradeWaitsForTheCurrentPeriod: the purchase sheet confirms a
// downgrade at once, the plan changes when the current period ends.
func TestAppleDowngradeWaitsForTheCurrentPeriod(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "downgrade@t.test")

	st := starterTransaction("tx-s", "orig-s", proEnd.Add(30*24*time.Hour))
	w := verifyApple(t, s, cp.APIKey, ca.jws(t, st, "ES256"))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"scheduled"`) || !strings.Contains(w.Body.String(), `"currentTier":"pro"`) {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd.Unix() {
		t.Fatalf("the downgrade cut the running plan short: %s until %s", got.Tier, got.ExpiresAt)
	}
	if got.AppStore == nil || got.AppStore.PendingTier != "starter" || got.AppStore.OriginalTransactionID != "orig-p" {
		t.Fatalf("the downgrade was not parked behind the current plan: %+v", got.AppStore)
	}

	// Renewal day: the Pro period is over and Starter's first period starts.
	expireNow(t, s, cp.Email)
	if w := postApple(t, s, ca.notify(t, "DID_RENEW", notifID("n-st"), st)); w.Code != http.StatusOK {
		t.Fatalf("renewal: %d", w.Code)
	}
	got = accountOf(t, s, cp.Email)
	if got.Tier != "starter" || got.ExpiresAt.Unix() != st.ExpiresDate/1000 || got.AppStore == nil || got.AppStore.PendingTier != "" || got.AppStore.OriginalTransactionID != "orig-s" {
		t.Fatalf("the downgrade did not start at the period end: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}
}

// TestAppleUpgradeIsImmediate: a Starter subscriber who buys Pro holds Pro
// at once - a higher plan never waits.
func TestAppleUpgradeIsImmediate(t *testing.T) {
	s, ca := appleTestServer(t)
	cp := appleTestAccount(t, s, "upgrade@t.test")
	linkApple(t, s, cp.Email, appleTestAppToken)
	stEnd := time.Now().Add(25 * 24 * time.Hour).Truncate(time.Second)
	if w := postApple(t, s, ca.notify(t, "SUBSCRIBED", notifID("n-st"), starterTransaction("tx-s", "orig-s", stEnd))); w.Code != http.StatusOK {
		t.Fatalf("subscribe: %d", w.Code)
	}
	proEnd := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second)
	w := verifyApple(t, s, cp.APIKey, ca.jws(t, proTransaction("tx-p", "orig-p", proEnd), "ES256"))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"active"`) || !strings.Contains(w.Body.String(), `"tier":"pro"`) {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd.Unix() || got.AppStore.PendingTier != "" || got.AppStore.OriginalTransactionID != "orig-p" {
		t.Fatalf("the upgrade was not applied at once: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}
}

// TestAppleLateLowerRenewalKeepsTheBetterPlan: a renewal of a lower plan
// that arrives while a better one runs - the subscription the user moved up
// from, retried after the upgrade, or one still running next to a plan
// bought on the web - must not pull the account back down.
func TestAppleLateLowerRenewalKeepsTheBetterPlan(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "late@t.test")

	if w := postApple(t, s, ca.notify(t, "DID_RENEW", notifID("n-old"), starterTransaction("tx-old", "orig-old", proEnd.Add(-5*24*time.Hour)))); w.Code != http.StatusOK {
		t.Fatalf("late renewal: %d", w.Code)
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd.Unix() || got.AppStore.PendingTier != "starter" {
		t.Fatalf("a lower plan's renewal lowered the account: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}

	// The Pro renewal carries on and forgets what was parked.
	proEnd2 := proEnd.Add(30 * 24 * time.Hour)
	expireNow(t, s, cp.Email)
	if w := postApple(t, s, ca.notify(t, "DID_RENEW", notifID("n-p2"), proTransaction("tx-p2", "orig-p", proEnd2))); w.Code != http.StatusOK {
		t.Fatalf("renewal: %d", w.Code)
	}
	got = accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd2.Unix() || got.AppStore.PendingTier != "" {
		t.Fatalf("the renewal did not move on: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}
}

// TestReapExpiredTiersStartsTheParkedPlan: when the better plan runs out
// and Apple's renewal notification for the lower one is nowhere yet, the
// reaper starts it instead of dropping a paying account to Free.
func TestReapExpiredTiersStartsTheParkedPlan(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "reap@t.test")
	stEnd := proEnd.Add(30 * 24 * time.Hour)
	if w := verifyApple(t, s, cp.APIKey, ca.jws(t, starterTransaction("tx-s", "orig-s", stEnd), "ES256")); w.Code != http.StatusOK {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}

	expireNow(t, s, cp.Email)
	s.reapExpiredTiers(time.Now())
	got := accountOf(t, s, cp.Email)
	if got.Tier != "starter" || got.ExpiresAt.Unix() != stEnd.Unix() || !got.LapsedAt.IsZero() || got.AppStore == nil || got.AppStore.PendingTier != "" || got.AppStore.OriginalTransactionID != "orig-s" {
		t.Fatalf("the parked plan did not take over: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}

	// Nothing is parked any more: the next lapse is an ordinary one.
	expireNow(t, s, cp.Email)
	s.reapExpiredTiers(time.Now())
	if got = accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatalf("an account with nothing parked did not lapse: %s", got.Tier)
	}
}

// TestAppleExpiryHandsOverToTheParkedPlan: Apple's EXPIRED for the better
// plan and the renewal of the lower one cross in the mail; the first to
// arrive must not end the account.
func TestAppleExpiryHandsOverToTheParkedPlan(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "handover@t.test")
	stEnd := proEnd.Add(30 * 24 * time.Hour)
	if w := verifyApple(t, s, cp.APIKey, ca.jws(t, starterTransaction("tx-s", "orig-s", stEnd), "ES256")); w.Code != http.StatusOK {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}

	expireNow(t, s, cp.Email)
	ended := proTransaction("tx-p", "orig-p", time.Now().Add(-time.Minute))
	if w := postApple(t, s, ca.notify(t, "EXPIRED", notifID("n-exp"), ended)); w.Code != http.StatusOK {
		t.Fatalf("expired: %d", w.Code)
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "starter" || got.ExpiresAt.Unix() != stEnd.Unix() {
		t.Fatalf("EXPIRED ended an account with a plan waiting behind it: %s", got.Tier)
	}

	// The same EXPIRED delivered again after the switch is history.
	if w := postApple(t, s, ca.notify(t, "EXPIRED", notifID("n-exp2"), ended)); w.Code != http.StatusOK {
		t.Fatalf("expired again: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); got.Tier != "starter" {
		t.Fatalf("a late EXPIRED for the old plan ended the new one: %s", got.Tier)
	}
}

// TestAppleRefundOfTheParkedPlanKeepsTheCurrentPlan: a downgrade that is
// refunded before it starts only removes the parked plan; the plan the
// account runs was not refunded.
func TestAppleRefundOfTheParkedPlanKeepsTheCurrentPlan(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "refund-pending@t.test")
	ptx := proTransaction("tx-p", "orig-p", proEnd)
	st := starterTransaction("tx-s", "orig-s", proEnd.Add(30*24*time.Hour))
	if w := verifyApple(t, s, cp.APIKey, ca.jws(t, st, "ES256")); w.Code != http.StatusOK {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}

	if w := postApple(t, s, ca.notify(t, "REFUND", notifID("n-rs"), st)); w.Code != http.StatusOK {
		t.Fatalf("refund of the parked plan: %d", w.Code)
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd.Unix() || got.AppStore.PendingTier != "" {
		t.Fatalf("the refund of the parked plan touched the current one: %s %+v", got.Tier, got.AppStore)
	}

	if w := postApple(t, s, ca.notify(t, "REFUND", notifID("n-rp"), ptx)); w.Code != http.StatusOK {
		t.Fatalf("refund of the current plan: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatalf("the refund of the current plan left it active: %s", got.Tier)
	}
}

// TestAppleAutoRenewOffDropsTheParkedPlan: auto-renew off ends the
// subscription at its expiry, so the downgrade parked behind it never
// starts - the account must not fall back to it for free.
func TestAppleAutoRenewOffDropsTheParkedPlan(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "autorenew@t.test")
	ptx := proTransaction("tx-p", "orig-p", proEnd)
	if w := verifyApple(t, s, cp.APIKey, ca.jws(t, starterTransaction("tx-s", "orig-s", proEnd.Add(30*24*time.Hour)), "ES256")); w.Code != http.StatusOK {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}

	ren := appleRenewalInfo{OriginalTransactionID: "orig-p", AutoRenewProductID: appleTestPro, AutoRenewStatus: 0}
	if w := postAppleWithRenewal(t, ca, s, "DID_CHANGE_RENEWAL_STATUS", notifID("n-off"), ptx, ren); w.Code != http.StatusOK {
		t.Fatalf("auto-renew off: %d", w.Code)
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.AppStore.PendingTier != "" {
		t.Fatalf("auto-renew off left a downgrade parked: %s %+v", got.Tier, got.AppStore)
	}

	expireNow(t, s, cp.Email)
	if w := postApple(t, s, ca.notify(t, "EXPIRED", notifID("n-exp"), proTransaction("tx-p", "orig-p", time.Now().Add(-time.Minute)))); w.Code != http.StatusOK {
		t.Fatalf("expired: %d", w.Code)
	}
	if got = accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatalf("a cancelled subscription handed the account a plan for free: %s", got.Tier)
	}
}

// TestWebLowerPlanWaitsForTheRunningOne: a purchase on the site follows the
// same rule as one in the app - Starter bought there while an App Store Pro
// subscription runs does not pull the account down.
func TestWebLowerPlanWaitsForTheRunningOne(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "web-down@t.test")
	before := time.Now()
	if _, err := s.activate(cp.Email, "starter"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd.Unix() || got.AppStore == nil || got.AppStore.PendingTier != "starter" {
		t.Fatalf("a web purchase lowered the running plan: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}
	pend := got.AppStore.PendingExpiresAt
	if pend.Before(before.Add(subscriptionPeriod-time.Minute)) || pend.After(time.Now().Add(subscriptionPeriod)) {
		t.Fatalf("the web period was not kept whole: %v", pend)
	}

	// The App Store plan runs out: the web plan starts for the time paid.
	expireNow(t, s, cp.Email)
	s.reapExpiredTiers(time.Now())
	if got = accountOf(t, s, cp.Email); got.Tier != "starter" || !got.ExpiresAt.Equal(pend) || got.AppStore.PendingTier != "" {
		t.Fatalf("the web plan did not start: %s until %s %+v", got.Tier, got.ExpiresAt, got.AppStore)
	}
	// Its own renewal is an ordinary one.
	if _, err := s.activate(cp.Email, "starter"); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if got = accountOf(t, s, cp.Email); got.Tier != "starter" || !got.ExpiresAt.After(pend) {
		t.Fatalf("the web renewal did not extend the plan: %s until %s", got.Tier, got.ExpiresAt)
	}
}

// TestWebRefundOfTheParkedPlanKeepsTheCurrentPlan: the rollback a refunded
// web payment triggers ends only the plan that payment bought.
func TestWebRefundOfTheParkedPlanKeepsTheCurrentPlan(t *testing.T) {
	s, ca := appleTestServer(t)
	cp, proEnd := subscribePro(t, s, ca, "web-refund@t.test")
	if _, err := s.activate(cp.Email, "starter"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	s.rollbackWebPayment(cp.Email)
	got := accountOf(t, s, cp.Email)
	if got.Tier != "pro" || got.ExpiresAt.Unix() != proEnd.Unix() || got.AppStore.PendingTier != "" {
		t.Fatalf("the web refund touched the running plan: %s %+v", got.Tier, got.AppStore)
	}
	// With nothing parked the rollback is the ordinary one.
	s.rollbackWebPayment(cp.Email)
	if got = accountOf(t, s, cp.Email); got.Tier != "free" {
		t.Fatalf("a refund with nothing parked did not roll the account back: %s", got.Tier)
	}
}
