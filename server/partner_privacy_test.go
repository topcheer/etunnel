package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Burrow's gateway never stores the e-mail address on an account reply. An
// error body must not carry one either: a non-2xx answer is the kind a
// backend is likely to log together with its body (Burrow asked for this on
// 2026-12-13). The rule pinned here: only the 200 account replies carry an
// address; no other partner answer contains an "@" at all.
func TestPartnerErrorBodiesNeverCarryAnEmailAddress(t *testing.T) {
	s, ca := partnerTestServer(t)
	const email = "private.person@burrow-user.example"

	// The account whose address must not leak, linked WITH its address: the
	// success reply is the one place the address belongs.
	w := partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts",
		`{"provider":"apple","subject":"person-sub","email":"`+email+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), email) {
		t.Fatalf("the success reply is where the address belongs: %s", w.Body.String())
	}
	if w := partnerCall(t, s, http.MethodGet, "/api/partner/v1/accounts/apple/person-sub", ""); !strings.Contains(w.Body.String(), email) {
		t.Fatalf("the lookup reply is where the address belongs: %s", w.Body.String())
	}

	// Accounts whose deletion is refused: the refusal must not name them.
	native, err := s.accounts.Create("native-person@t.test", "free")
	if err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate(native.Email, func(a *Account) { a.Provider, a.Subject = "apple", "native-sub" })
	withKey := partnerLink(t, s, "passkey-sub")["email"].(string)
	s.accounts.Mutate(withKey, func(a *Account) { a.Passkeys = []Passkey{{}} })

	// A subject whose stand-in address is already taken: the create fails.
	if _, err := s.accounts.Create(partnerNoreplyEmail("taken-sub"), "free"); err != nil {
		t.Fatal(err)
	}

	// A purchase for another app of the same team: a valid Apple signature,
	// a bundle this partner API does not answer for.
	otherApp := fixedTransaction("990001", partnerTestFixed)
	otherApp.BundleID = "dev.someone.else"
	badTx, err := json.Marshal(map[string]string{"subject": "person-sub", "signedTransaction": "garbage"})
	if err != nil {
		t.Fatal(err)
	}
	noToken := httptest.NewRecorder()
	s.handlePartner(noToken, httptest.NewRequest(http.MethodGet, "/api/partner/v1/domains/stock", nil))

	cases := []struct {
		name string
		want int
		w    *httptest.ResponseRecorder
	}{
		{"no token", http.StatusUnauthorized, noToken},
		{"accounts wrong method", http.StatusMethodNotAllowed, partnerCall(t, s, http.MethodGet, "/api/partner/v1/accounts", "")},
		{"accounts bad json", http.StatusBadRequest, partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", "{")},
		{"accounts bad provider", http.StatusBadRequest, partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", `{"provider":"google","subject":"x"}`)},
		{"accounts invalid email", http.StatusBadRequest, partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", `{"provider":"apple","subject":"other","email":"not-an-address"}`)},
		{"accounts create failed", http.StatusUnprocessableEntity, partnerCall(t, s, http.MethodPost, "/api/partner/v1/accounts", `{"provider":"apple","subject":"taken-sub"}`)},
		{"lookup unknown subject", http.StatusNotFound, partnerCall(t, s, http.MethodGet, "/api/partner/v1/accounts/apple/nobody-here", "")},
		{"delete unknown subject", http.StatusNotFound, partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/nobody-here", "")},
		{"delete an account etunnel made", http.StatusConflict, partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/native-sub", "")},
		{"delete an account with a passkey", http.StatusConflict, partnerCall(t, s, http.MethodDelete, "/api/partner/v1/accounts/apple/passkey-sub", "")},
		{"verify unknown subject", http.StatusNotFound, partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/verify", `{"subject":"nobody-here","signedTransaction":"x"}`)},
		{"verify bad transaction", http.StatusBadRequest, partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/verify", string(badTx))},
		{"verify another app", http.StatusBadRequest, partnerBuy(t, s, ca, "person-sub", otherApp)},
		{"verify unknown product", http.StatusBadRequest, partnerBuy(t, s, ca, "person-sub", fixedTransaction("990002", "dev.burrow.unknown"))},
		{"notifications bad payload", http.StatusBadRequest, partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/notifications", `{"signedPayload":"garbage"}`)},
		{"notifications missing payload", http.StatusBadRequest, partnerCall(t, s, http.MethodPost, "/api/partner/v1/apple/notifications", `{"subject":"person-sub"}`)},
		{"unknown route", http.StatusNotFound, partnerCall(t, s, http.MethodGet, "/api/partner/v1/nope", "")},
		{"availability without a name", http.StatusBadRequest, partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/availability", "")},
		{"suggest bad length", http.StatusBadRequest, partnerCall(t, s, http.MethodGet, "/api/partner/v1/domains/suggest?seed=x&len=70&count=3", "")},
	}
	for _, c := range cases {
		if c.w.Code != c.want {
			t.Errorf("%s: got %d, want %d (%s)", c.name, c.w.Code, c.want, c.w.Body.String())
			continue
		}
		if strings.Contains(c.w.Body.String(), "@") {
			t.Errorf("%s: an error body carries an address: %s", c.name, c.w.Body.String())
		}
	}

	// The inventory endpoints are not account replies either.
	for _, path := range []string{"/api/partner/v1/domains/stock",
		"/api/partner/v1/domains/availability?name=my-dev-box",
		"/api/partner/v1/domains/suggest?seed=myapp&len=5&count=3"} {
		w := partnerCall(t, s, http.MethodGet, path, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "@") {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}
