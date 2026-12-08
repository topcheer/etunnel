package etunnel_test

// The connecting interstitial on a real tunnel: the edge answers a person's
// first navigation with the page, and the continuation - and everything that
// is not a person's navigation - reaches the tunnel untouched. A paid tunnel
// never sees it.

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	etunnel "github.com/topcheer/etunnel/sdk"
	"github.com/topcheer/etunnel/server"
)

func TestInterstitialFreeTunnelOnce(t *testing.T) {
	_, srvURL := startTestServer(t, func(c *server.Config) {
		c.Interstitial = server.InterstitialConfig{Enabled: true, Every: 2 * time.Hour, Seconds: 1}
	})
	cli := clientThroughServer(t, srvURL)
	local := newLocalService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "tunnel content for "+r.URL.RequestURI())
	}))
	tun := connectTunnel(t, srvURL, local, nil)
	page := tun.URL() + "/page?x=1"

	nav := func(cookie *http.Cookie) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, page, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-User", "?1")
		req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatalf("navigation: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}

	// A person's first visit: the page, not the tunnel.
	resp, body := nav(nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Connecting to") || !strings.Contains(body, `var t="/page?x=1";`) {
		t.Fatalf("first navigation: status %d body %.200q", resp.StatusCode, body)
	}
	if strings.Contains(body, "tunnel content") {
		t.Fatal("the interstitial leaked the tunnel's response into its own page")
	}
	if xr := resp.Header.Get("X-Robots-Tag"); !strings.Contains(xr, "noindex") || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("first navigation headers: X-Robots-Tag %q Cache-Control %q", xr, resp.Header.Get("Cache-Control"))
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || cookies[0].Name != server.InterstitialCookie {
		t.Fatalf("the page must set %s, got %v", server.InterstitialCookie, cookies)
	}

	// The automatic continuation (and a click on Continue) carries the cookie.
	resp, body = nav(cookies[0])
	if resp.StatusCode != http.StatusOK || body != "tunnel content for /page?x=1" {
		t.Fatalf("continuation: status %d body %q", resp.StatusCode, body)
	}

	// Without the cookie either (a visitor that refuses them): the same
	// address was shown the page inside the window.
	resp, body = nav(nil)
	if body != "tunnel content for /page?x=1" {
		t.Fatalf("repeat visit without a cookie got %.200q", body)
	}

	// Not a person's navigation - an API client, a monitor, a crawler - is
	// never intercepted, even on a first visit.
	req, _ := http.NewRequest(http.MethodGet, page, nil)
	req.Header.Set("Accept", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(raw) != "tunnel content for /page?x=1" {
		t.Fatalf("API client got %.200q", raw)
	}
}

func TestInterstitialNeverOnPaidTunnels(t *testing.T) {
	srv, srvURL := startTestServer(t, func(c *server.Config) {
		c.Interstitial = server.InterstitialConfig{Enabled: true}
	})
	cli := clientThroughServer(t, srvURL)
	local := newLocalService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "paid content")
	}))
	for _, tier := range []string{"free", "starter", "pro"} {
		acct, err := srv.Accounts().Create("interstitial-"+tier+"@example.com", tier)
		if err != nil {
			t.Fatal(err)
		}
		tun := connectTunnel(t, srvURL, local, func(o *etunnel.Options) { o.Token = acct.APIKey })
		req, _ := http.NewRequest(http.MethodGet, tun.URL()+"/", nil)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-User", "?1")
		req.Header.Set("Accept", "text/html")
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := "paid content"
		if tier == "free" {
			want = "Connecting to"
		}
		if !strings.Contains(string(body), want) {
			t.Fatalf("tier %s: got %.200q, want it to contain %q", tier, body, want)
		}
	}
}
