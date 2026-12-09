package server

// The pages this server renders itself carry the project's own promotion:
// the etunnel repository (star it) and ggcode, the agent etunnel is built
// with. These pages are the only place promotion is shown - tunnel traffic
// is never rewritten - so the links must be right on every owned page and
// in every language.

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const (
	promoEtunnelRepo = `href="https://github.com/topcheer/etunnel"`
	promoGgcodeLink  = `href="https://github.com/topcheer/ggcode">ggcode</a>`
)

func TestLandingFooterLinksGgcodeInEveryLanguage(t *testing.T) {
	for _, lang := range uiLangs {
		page := landingHTML(Config{Domain: "t.test", WSPath: "/tunnel"}, lang, "/")
		if !strings.Contains(page, promoGgcodeLink) {
			t.Errorf("%s: landing footer lacks the ggcode link", lang)
		}
	}
	if T("ar", "foot.ggcode") == T("en", "foot.ggcode") {
		t.Fatal("foot.ggcode is copied verbatim from English into Arabic")
	}
}

func TestErrorPagesLinkBothRepos(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.badGateway(rec, "zz.t.test:443", "upstream down")
	if body := rec.Body.String(); !strings.Contains(body, promoGgcodeLink) || !strings.Contains(body, promoEtunnelRepo) {
		t.Fatalf("502 page lacks the repository links: %.300s", body)
	}

	nf := notFoundHTML(Config{}, httptest.NewRequest(http.MethodGet, "https://zz.t.test/x", nil))
	if !strings.Contains(nf, promoGgcodeLink) || !strings.Contains(nf, promoEtunnelRepo) {
		t.Fatal("404 page lacks the repository links")
	}
}

// The 404 page sends the visitor on to the project page after a fixed delay.
// Its meta refresh, its sentence and its script must all say the same number,
// and so must the sentence kept for every UI language.
func TestNotFoundPageRedirectDelay(t *testing.T) {
	page := notFoundHTML(Config{}, httptest.NewRequest(http.MethodGet, "https://zz.t.test/x", nil))
	secs := strconv.Itoa(notFoundRedirectSecs)
	for _, want := range []string{
		`content="` + secs + `; url=https://github.com/topcheer/etunnel">`,
		"in " + secs + ` seconds...<`,
		`location.href="https://github.com/topcheer/etunnel"},` + strconv.Itoa(notFoundRedirectSecs*1000) + `)`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("404 page lacks %q", want)
		}
	}
	for _, lang := range uiLangs {
		if text := T(lang, "nf.redirect"); !strings.Contains(text, secs) {
			t.Errorf("%s: nf.redirect does not say %s seconds: %s", lang, secs, text)
		}
	}
}
