package server

// The pages this server renders itself carry the project's own promotion:
// the etunnel repository (star it) and ggcode, the agent etunnel is built
// with. These pages are the only place promotion is shown - tunnel traffic
// is never rewritten - so the links must be right on every owned page and
// in every language.

import (
	"net/http"
	"net/http/httptest"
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
