package server

// Partner API (contract: docs/partner-burrow.md). Another app of this
// developer team sells etunnel's subdomains - premium short ones (1-3
// characters) and fixed ones (4-63, target custom-domain) - as its own in-app
// purchases, while this server stays the only system of record for the names.
// First and, for now, only partner: Burrow.
//
// Every route here is server-to-server: the partner's backend authenticates
// with a bearer token that must never reach a device. A device only ever holds
// the etunnel account's API key, which /api/me and the tunnel already take.
//
// Identity is the Apple subject, not the email. An account is found by
// (provider, subject), so one Apple ID is the same account in the partner app
// and in the etunnel app. An account created here is tagged with the
// partner's name (Account.Source): that is what lets a partner-origin account
// be deleted on request while an account that carries etunnel-native data
// (a plan bought elsewhere, a passkey) is kept.

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// partnerMaxSuggest bounds the suggestion list of one call.
const (
	partnerMaxSuggest = 50
	// partnerSuggestMaxLen is the longest name `suggest` proposes. Longer
	// names are typed by the user, not generated.
	partnerSuggestMaxLen = 20
	// partnerMaxSeed bounds the seed a suggestion request may carry: it
	// travels in the query string, which no body limit covers.
	partnerMaxSeed = 100
)

// errPartnerOtherApp marks a notification for a bundle that is not the
// partner's: a forwarding mistake, answered 4xx so it is not retried forever.
var errPartnerOtherApp = errors.New("etunnel: partner: notification is for another app")

// partnerConfig is one calling app (env: PARTNER_BURROW_TOKEN,
// PARTNER_BURROW_BUNDLE_ID, PARTNER_BURROW_PRODUCTS=product:target;...).
type partnerConfig struct {
	Name     string            // identity on the accounts it creates
	Token    string            `json:"-"` // bearer token; empty = the partner API is off
	BundleID string            // the app's bundle id: what its transactions carry
	Products map[string]string // its App Store product id -> etunnel target
	Problems []string          // startup warnings (bad product mappings)
}

// enabled reports whether the partner API answers: the token is what
// switches it on.
func (c partnerConfig) enabled() bool { return c.Token != "" }

// partnerFromEnv reads the Burrow partner configuration. The Apple root, the
// App Store Server API cross-check key and the sandbox allow list are not
// repeated here: a purchase is a purchase, whoever's app made it.
func partnerFromEnv() partnerConfig {
	c := partnerConfig{
		Name:     "burrow",
		Token:    strings.TrimSpace(os.Getenv("PARTNER_BURROW_TOKEN")),
		BundleID: strings.TrimSpace(os.Getenv("PARTNER_BURROW_BUNDLE_ID")),
		Products: map[string]string{},
	}
	if c.BundleID == "" {
		c.BundleID = "dev.burrow.Burrow"
	}
	for _, pair := range strings.Split(os.Getenv("PARTNER_BURROW_PRODUCTS"), ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		id, target, ok := strings.Cut(pair, ":")
		id, target = strings.TrimSpace(id), strings.TrimSpace(target)
		switch {
		case !ok || id == "" || target == "":
			c.Problems = append(c.Problems, fmt.Sprintf("PARTNER_BURROW_PRODUCTS: bad entry %q (want product:target)", pair))
		case !partnerTargetAllowed(target):
			c.Problems = append(c.Problems, fmt.Sprintf("PARTNER_BURROW_PRODUCTS: target %q is not one of short-domain-1, short-domain-2, short-domain-3, custom-domain", target))
		default:
			c.Products[id] = target
		}
	}
	if c.Token != "" && len(c.Products) == 0 {
		c.Problems = append(c.Problems, "PARTNER_BURROW_TOKEN is set but PARTNER_BURROW_PRODUCTS maps no product: every partner purchase would be rejected")
	}
	return c
}

// partnerTargetAllowed keeps a partner on the sold-subdomain products. A tier
// sold through a partner would need the tier's own subscription lifecycle on
// the partner's bundle, which this contract does not have.
func partnerTargetAllowed(target string) bool {
	return target == "short-domain-1" || target == "short-domain-2" || target == "short-domain-3" || target == customDomainTarget
}

// handlePartner routes /api/partner/v1/*. An empty token disables the whole
// surface (404), so a deployment that never configured a partner exposes
// nothing to find.
func (s *Server) handlePartner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.partner.Token == "" {
		partnerNotFound(w)
		return
	}
	got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.partner.Token)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid partner token"})
		return
	}
	section, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/partner/v1/"), "/")
	switch section {
	case "accounts":
		if rest == "" {
			s.partnerAccountUpsert(w, r)
			return
		}
		s.partnerAccount(w, r, rest)
	case "apple":
		switch rest {
		case "verify":
			s.partnerAppleVerify(w, r)
		case "notifications":
			s.partnerAppleNotifications(w, r)
		default:
			partnerNotFound(w)
		}
	case "domains":
		switch rest {
		case "availability":
			s.partnerDomainAvailability(w, r)
		case "stock":
			s.partnerDomainStock(w, r)
		case "suggest":
			s.partnerDomainSuggest(w, r)
		default:
			partnerNotFound(w)
		}
	default:
		partnerNotFound(w)
	}
}

func partnerNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

// partnerMask is how a subject appears in the log: enough to follow one user
// through a session, not enough to replay.
func partnerMask(subject string) string {
	if len(subject) > 8 {
		return subject[:8] + "..."
	}
	return subject
}

// partnerNoreplyEmail is the address of an account whose user has not shared
// one - the same stand-in the native Sign in with Apple path uses, so the
// two paths agree on one address for one subject.
func partnerNoreplyEmail(subject string) string {
	return fmt.Sprintf("%s@users.noreply.apple.com", subject)
}

// partnerAccountUpsert is POST /accounts: find or create the etunnel account
// of an Apple subject. Idempotent, so the partner calls it whenever it needs
// the account's key again.
func (s *Server) partnerAccountUpsert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
		Email    string `json:"email"`
		Name     string `json:"name"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.Subject = strings.TrimSpace(req.Subject)
	if req.Provider != "apple" || req.Subject == "" || len(req.Subject) > 255 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provider must be \"apple\" and subject is required"})
		return
	}
	if acct, ok := s.accounts.FindByProvider("apple", req.Subject); ok {
		s.partnerAccountReply(w, acct.Email, false)
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email != "" && !validAccountEmail(email) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid email"})
		return
	}
	if email == "" {
		email = partnerNoreplyEmail(req.Subject)
	}
	// Deliberately not oauthFindOrCreate: its fallback claims whichever
	// account already owns the email and rotates that account's key. An
	// address is the partner's word here (it saw the Apple identity token,
	// this server did not), so a mismatch creates a second account under the
	// noreply address instead of taking one over. The etunnel app's own Apple
	// sign-in still finds the account by subject.
	acct, err := s.createAccountChecked(email, "free")
	if err != nil && email != partnerNoreplyEmail(req.Subject) {
		email = partnerNoreplyEmail(req.Subject)
		acct, err = s.createAccountChecked(email, "free")
	}
	if err != nil {
		s.logf("partner: %s: account create refused for apple subject %s: %v", s.partner.Name, partnerMask(req.Subject), err)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "account create failed"})
		return
	}
	s.accounts.Mutate(acct.Email, func(a *Account) {
		a.Provider, a.Subject = "apple", req.Subject
		if n := cleanDisplayName(req.Name); n != "" {
			a.Name = n
		}
		if a.Source == "" {
			a.Source = s.partner.Name
		}
	})
	s.logf("partner: %s: account created for apple subject %s", s.partner.Name, partnerMask(req.Subject))
	s.partnerAccountReply(w, acct.Email, true)
}

// partnerAccount is GET and DELETE /accounts/{provider}/{subject}.
func (s *Server) partnerAccount(w http.ResponseWriter, r *http.Request, rest string) {
	provider, subject, _ := strings.Cut(rest, "/")
	if provider != "apple" || subject == "" {
		partnerNotFound(w)
		return
	}
	acct, found := s.accounts.FindByProvider("apple", subject)
	switch r.Method {
	case http.MethodGet:
		if !found {
			partnerNotFound(w)
			return
		}
		s.partnerAccountReply(w, acct.Email, false)
	case http.MethodDelete:
		s.partnerAccountDelete(w, acct)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET or DELETE only"})
	}
}

// partnerAccountReply answers with what the partner needs to use the account:
// its etunnel API key and the appAccountToken its purchases carry.
func (s *Server) partnerAccountReply(w http.ResponseWriter, email string, created bool) {
	token := s.partnerAppAccountToken(email)
	acct, ok := s.accounts.LookupEmail(email)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "account unavailable"})
		return
	}
	resp := map[string]any{
		"apiKey":          acct.APIKey,
		"appAccountToken": token,
		"email":           acct.Email,
		"tier":            acct.Tier,
		"created":         created,
	}
	// source names the app that made the account; an account made in etunnel
	// has none to report.
	if acct.Source != "" {
		resp["source"] = acct.Source
	}
	writeJSON(w, http.StatusOK, resp)
}

// partnerAppAccountToken is /api/me/appstore-token for an account that is not
// on the line: the stable UUID its StoreKit purchases carry as appAccountToken.
func (s *Server) partnerAppAccountToken(email string) string {
	var token string
	s.accounts.Mutate(email, func(a *Account) {
		l := appleLink(a)
		if l.AppAccountToken == "" {
			l.AppAccountToken = newAppAccountToken()
		}
		token = l.AppAccountToken
	})
	s.appleAccts.link(email, token, "")
	return token
}

// partnerAccountDelete is DELETE /accounts/{provider}/{subject}: the user
// deleted their account in the partner app.
func (s *Server) partnerAccountDelete(w http.ResponseWriter, acct *Account) {
	if acct == nil {
		partnerNotFound(w)
		return
	}
	if acct.Source != s.partner.Name {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the account was not created through " + s.partner.Name + "; nothing was deleted",
			"code":  "has_etunnel_data",
		})
		return
	}
	if what := partnerNativeAsset(acct, s.partner.Products, time.Now()); what != "" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "the account holds etunnel data (" + what + "); nothing was deleted",
			"code":  "has_etunnel_data",
		})
		return
	}
	// #350, as for the admin delete: close the account's live tunnels first,
	// with a reason the client can show.
	s.kickSessionsByAccount(acct.APIKey, "account deleted by "+s.partner.Name)
	if err := s.accounts.DeleteWithError(acct.APIKey); err != nil {
		if errors.Is(err, errAccountNotFound) {
			partnerNotFound(w)
			return
		}
		// #366: a delete that did not reach storage resurrects the account
		// after a restart.
		s.logf("partner: %s: delete failed for apple subject %s: %v", s.partner.Name, partnerMask(acct.Subject), err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete failed; may reappear after restart"})
		return
	}
	s.logf("partner: %s: account deleted for apple subject %s", s.partner.Name, partnerMask(acct.Subject))
	w.WriteHeader(http.StatusNoContent)
}

// partnerNativeAsset names the first thing on the account that etunnel, not
// the partner, is responsible for. Such an account is never deleted on a
// partner's request: the user paid for it somewhere else and would lose it
// without a word.
func partnerNativeAsset(a *Account, partnerProducts map[string]string, now time.Time) string {
	switch {
	case len(a.Passkeys) > 0:
		return "passkey"
	case a.Tier != "" && a.Tier != "free" && (a.ExpiresAt.IsZero() || a.ExpiresAt.After(now)):
		return "paid plan"
	case a.AppStore != nil && a.AppStore.ProductID != "" && !containsMapKey(partnerProducts, a.AppStore.ProductID):
		return "App Store purchase made in etunnel"
	}
	return ""
}

func containsMapKey(m map[string]string, key string) bool {
	_, ok := m[key]
	return ok
}

// partnerAppleVerify is POST /apple/verify: a purchase made in the partner
// app. It runs the same application as the etunnel app's own verify
// (applyAppleTransaction), for the partner's bundle and product map.
func (s *Server) partnerAppleVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	if !s.appleIAP.enabled() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not configured"})
		return
	}
	var req struct {
		Subject           string `json:"subject"`
		SignedTransaction string `json:"signedTransaction"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	req.Subject = strings.TrimSpace(req.Subject)
	if req.Subject == "" || req.SignedTransaction == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "subject and signedTransaction are required"})
		return
	}
	acct, ok := s.accounts.FindByProvider("apple", req.Subject)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "no account for this subject - call POST /api/partner/v1/accounts first",
			"code":  "account_not_found",
		})
		return
	}
	tx, err := s.decodeAppleTransaction(req.SignedTransaction)
	if err != nil {
		s.logf("partner: %s: verify for apple subject %s: %v", s.partner.Name, partnerMask(req.Subject), err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid signed transaction"})
		return
	}
	status, body := s.applyAppleTransaction(acct.Email, tx, s.partner.BundleID, s.partner.Products)
	if status != http.StatusOK {
		s.logf("partner: %s: verify answered %d (%v) for apple subject %s", s.partner.Name, status, body["error"], partnerMask(req.Subject))
	}
	writeJSON(w, status, body)
}

// partnerAppleNotifications is POST /apple/notifications: the App Store
// Server Notifications the partner's backend forwards for its own app (Apple
// delivers them to the URL configured on that app).
func (s *Server) partnerAppleNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		Subject       string `json:"subject"`
		SignedPayload string `json:"signedPayload"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if req.SignedPayload == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "signedPayload is required"})
		return
	}
	payload, err := verifyAppleJWS(req.SignedPayload, s.appleIAP.Roots, time.Now())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad signed payload"})
		return
	}
	var n appleNotification
	if err := json.Unmarshal(payload, &n); err != nil || n.NotificationUUID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad notification"})
		return
	}
	// Same de-duplication as the etunnel webhook: the partner answers Apple
	// with a non-2xx until this call succeeds, so Apple (and the partner) may
	// deliver twice.
	event := "partner:" + n.NotificationUUID
	done, _, ok := s.paymentClaim(w, event)
	if !ok {
		return
	}
	if done {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "handled": false, "status": "duplicate"})
		return
	}
	handled, status, err := s.applyPartnerAppleNotification(n, strings.TrimSpace(req.Subject))
	switch {
	case errors.Is(err, errPartnerOtherApp):
		s.abortPaymentEvent(event)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "notification is for another app"})
		return
	case err != nil:
		s.abortPaymentEvent(event)
		s.logf("partner: %s: notification %s/%s (%s): %v", s.partner.Name, n.NotificationType, n.Subtype, n.NotificationUUID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "retry later"})
		return
	}
	s.markPaymentEvent(event)
	resp := map[string]any{"ok": true, "handled": handled}
	if status != "" {
		resp["status"] = status
	}
	writeJSON(w, http.StatusOK, resp)
}

// applyPartnerAppleNotification applies what concerns the partner's products:
// a refund drops the purchased subdomain that transaction paid for, at once.
// Everything else - another product, a type that changes nothing here, an
// account this server cannot place - is "not handled", never an error, so a
// forward never wedges the partner's retry queue.
func (s *Server) applyPartnerAppleNotification(n appleNotification, subject string) (handled bool, status string, err error) {
	if n.NotificationType == "TEST" || n.Data.SignedTransactionInfo == "" {
		return false, "", nil
	}
	tx, err := s.decodeAppleTransaction(n.Data.SignedTransactionInfo)
	if err != nil {
		return false, "", err
	}
	if tx.BundleID != s.partner.BundleID {
		s.logf("partner: %s: notification for bundle %q (expected %q)", s.partner.Name, tx.BundleID, s.partner.BundleID)
		return false, "", errPartnerOtherApp
	}
	target, known := s.partner.Products[tx.ProductID]
	if !known || (n.NotificationType != "REFUND" && n.NotificationType != "REVOKE") || !isDomainTarget(target) {
		return false, "", nil
	}
	email := ""
	if subject != "" {
		if a, ok := s.accounts.FindByProvider("apple", subject); ok {
			email = a.Email
		}
	}
	if email == "" {
		email, _ = s.appleAccts.lookup(tx.AppAccountToken, tx.OriginalTransactionID)
		if email == "" {
			// Accounts created since the index was built: one rebuild.
			s.appleAccts.rebuild(s.accounts.List())
			email, _ = s.appleAccts.lookup(tx.AppAccountToken, tx.OriginalTransactionID)
		}
	}
	if email == "" {
		s.logf("partner: %s: refund of tx %s has no linked account - nothing to revoke", s.partner.Name, tx.TransactionID)
		return false, "", nil
	}
	if tx.AppAccountToken != "" {
		s.appleAccts.link(email, tx.AppAccountToken, tx.OriginalTransactionID)
	}
	s.revokeShortDomainEntitlement(email, tx.TransactionID)
	s.logf("partner: %s: refund of tx %s (%s) revoked for %s", s.partner.Name, tx.TransactionID, tx.ProductID, email)
	return true, "revoked", nil
}

// partnerTakenNames is what cannot be registered right now: names registered
// on an account, and names a live purchase record still binds (a paid unit
// whose name is not picked yet, or a name its owner removed - both stay
// reserved until the record expires). One pass over the store, so a
// suggestion list costs the same as a single lookup.
func (s *Server) partnerTakenNames() (registered, reserved map[string]bool) {
	now := time.Now()
	registered, reserved = map[string]bool{}, map[string]bool{}
	for _, a := range s.accounts.List() {
		for _, d := range a.Domains {
			registered[d] = true
		}
		for _, rec := range a.ShortDomains {
			if rec.Name != "" && a.holdsShortDomain(rec.Name, now) && !registered[rec.Name] {
				reserved[rec.Name] = true
			}
		}
	}
	return registered, reserved
}

// partnerStockView is one length's inventory, taken included so a shop can
// say how many of a length are taken without a second call. total is every
// name of the length; what is not in remaining is taken or kept by the
// service (reserved_names.go) - either way, not for sale.
func (s *Server) partnerStockView(n int) map[string]any {
	total := shortDomainSupply(n)
	remaining := s.shortDomainRemaining(n)
	return map[string]any{
		"total":     total,
		"taken":     total - remaining,
		"remaining": remaining,
		"soldOut":   remaining <= 0,
	}
}

// partnerDomainAvailability is GET /domains/availability?name=foo. It reserves
// nothing: a name is bound with POST /api/me/domain after the purchase.
func (s *Server) partnerDomainAvailability(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	name := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("name")))
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	resp := map[string]any{"name": name, "len": len(name), "valid": validSubdomain(name), "available": false, "reason": ""}
	switch {
	case !validSubdomain(name):
		resp["reason"] = "invalid"
	case reservedSubdomain(name):
		// Kept by the service (reserved_names.go): never for sale.
		resp["reason"] = "reserved"
	default:
		registered, reserved := s.partnerTakenNames()
		switch {
		case registered[name]:
			resp["reason"] = "taken"
		case reserved[name]:
			resp["reason"] = "reserved"
		default:
			resp["available"] = true
		}
		// target: the product target that buys the name. A short one is
		// stock-limited; a fixed one (4-63 characters) is not.
		if len(name) <= 3 {
			resp["target"] = "short-domain-" + strconv.Itoa(len(name))
			resp["stock"] = s.partnerStockView(len(name))
		} else {
			resp["target"] = customDomainTarget
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// partnerDomainStock is GET /domains/stock: the inventory of the three lengths.
func (s *Server) partnerDomainStock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	lens := map[string]any{}
	for n := 1; n <= 3; n++ {
		lens[strconv.Itoa(n)] = s.partnerStockView(n)
	}
	writeJSON(w, http.StatusOK, map[string]any{"lens": lens})
}

// partnerDomainSuggest is GET /domains/suggest?seed=burrow&count=12&len=3:
// names derived from a seed that are free right now.
func (s *Server) partnerDomainSuggest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	q := r.URL.Query()
	seed := strings.ToLower(strings.TrimSpace(q.Get("seed")))
	if seed == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "seed is required"})
		return
	}
	if len(seed) > partnerMaxSeed {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("seed must be at most %d characters", partnerMaxSeed)})
		return
	}
	n, count := 3, 12
	var err error
	if v := q.Get("len"); v != "" {
		if n, err = strconv.Atoi(v); err != nil || n < 1 || n > partnerSuggestMaxLen {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("len must be 1..%d", partnerSuggestMaxLen)})
			return
		}
	}
	if v := q.Get("count"); v != "" {
		if count, err = strconv.Atoi(v); err != nil || count < 1 || count > partnerMaxSuggest {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "count must be 1.." + strconv.Itoa(partnerMaxSuggest)})
			return
		}
	}
	registered, reserved := s.partnerTakenNames()
	out := []map[string]any{}
	for _, c := range partnerNameCandidates(seed, n) {
		if registered[c] || reserved[c] || reservedSubdomain(c) {
			continue
		}
		out = append(out, map[string]any{"name": c, "len": n})
		if len(out) >= count {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"suggestions": out})
}

// partnerSuffixes are what a stem shorter than the wanted length is finished
// with, best first: letters and numbers a buyer would still read as theirs.
var partnerSuffixes = map[int][]string{
	1: {"r", "1", "x", "s", "0", "2", "7", "5", "9", "z", "k", "m"},
	2: {"go", "io", "ai", "it", "me", "my", "up", "hq", "01", "07", "12", "42", "99", "xx"},
	// Tails for fixed subdomains (4-63 characters): short words read
	// better than padded digits.
	3: {"app", "dev", "hub", "lab", "web", "get", "run", "one", "pro", "new"},
	4: {"site", "page", "link", "live", "demo", "news", "blog", "shop", "tool", "work"},
}

// partnerAlphabet is the walk order of the fallback below.
const partnerAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// partnerNameCandidates lists names of exactly n characters that a buyer of
// seed would recognise as theirs, best first. Deterministic: the same seed and
// length always give the same list, so a screen does not reshuffle between two
// calls. Nothing here knows what is free; the caller filters.
func partnerNameCandidates(seed string, n int) []string {
	if n < 1 || n > partnerSuggestMaxLen {
		return nil
	}
	var words []string
	for _, w := range strings.FieldsFunc(seed, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		words = append(words, w)
	}
	stem := strings.Join(words, "")
	if stem == "" {
		return nil
	}
	stems := []string{stem}
	if skel := strings.Map(func(r rune) rune {
		switch r {
		case 'a', 'e', 'i', 'o', 'u':
			return -1
		}
		return r
	}, stem); skel != "" && skel != stem {
		stems = append(stems, skel)
	}
	if len(words) > 1 {
		var initials []byte
		for _, w := range words {
			initials = append(initials, w[0])
		}
		if s := string(initials); s != stem {
			stems = append(stems, s)
		}
	}

	var out []string
	seen := map[string]bool{}
	add := func(c string) {
		if len(c) == n && validSubdomain(c) && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, st := range stems {
		if len(st) >= n {
			add(st[:n])
			add(st[len(st)-n:])
			continue
		}
		for _, suf := range partnerSuffixes[n-len(st)] {
			add(st + suf)
		}
	}
	// A short seed exhausts the friendly forms quickly. Finish with a
	// deterministic walk after the seed's own beginning, so there is always
	// something to offer; 300 is far more than a screen shows and bounds the
	// work for a one-character seed.
	prefix := stems[0]
	if len(prefix) > n-1 {
		prefix = prefix[:n-1]
	}
	for i := 0; len(out) < 300; i++ {
		tail := partnerDigits(i, n-len(prefix))
		if tail == "" {
			break
		}
		add(prefix + tail)
	}
	return out
}

// partnerDigits is the i-th tail of the given width, written in base 36
// (a-z0-9), and "" past the last one. 36^10 does not fit an int, so a
// width beyond 9 is filled block by block: every tail is still
// deterministic and the first 36^9 of them are distinct.
func partnerDigits(i, width int) string {
	const blockMax = 9
	block := min(width, blockMax)
	limit := powInt(len(partnerAlphabet), block)
	if width < 1 || i >= limit {
		return ""
	}
	b := make([]byte, 0, width)
	for next := i; len(b) < width; next = (next*7919 + 104729) % limit {
		var blk [blockMax]byte
		for k, n := block-1, next; k >= 0; k-- {
			blk[k] = partnerAlphabet[n%len(partnerAlphabet)]
			n /= len(partnerAlphabet)
		}
		b = append(b, blk[:block]...)
	}
	return string(b[:width]) // the last block may run past the width
}

func powInt(base, exp int) int {
	n := 1
	for ; exp > 0; exp-- {
		n *= base
	}
	return n
}
