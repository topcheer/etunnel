package etunnel_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	etunnel "github.com/topcheer/etunnel/sdk"
	"github.com/topcheer/etunnel/server"
)

const testDomain = "t.test"

func startTestServer(t *testing.T, mut func(*server.Config)) (*server.Server, string) {
	t.Helper()
	cfg := server.Config{
		Domain:       testDomain,
		WSPath:       "/tunnel",
		TLS:          server.TLSConfig{Mode: server.TLSModeHTTP},
		AccountsFile: filepath.Join(t.TempDir(), "accounts.json"),
		AdminAddr:    "",
	}
	cfg.Tiers = server.DefaultTiers()
	if mut != nil {
		mut(&cfg)
	}
	srv, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Clients and the SDK dial this listener by IP, so Host arrives as
	// 127.0.0.1:port. Production traffic reaches the same handler via vhost
	// routing on the configured domain; normalize the dial-by-IP artifact so
	// host-based routing (#35) behaves exactly as in production. Explicit
	// hosts - tunnel subdomains, foreign hosts in security tests - pass
	// through untouched.
	ts := httptest.NewServer(hostNormalizer(testDomain, srv.Handler()))
	t.Cleanup(ts.Close)
	return srv, ts.URL
}

// hostNormalizer maps a dial-by-IP Host header to the given base domain,
// simulating the vhost routing production traffic goes through (#35).
func hostNormalizer(domain string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, _, err := net.SplitHostPort(r.Host); err == nil && net.ParseIP(h) != nil {
			r.Host = domain
		}
		next.ServeHTTP(w, r)
	})
}

func sdkURL(serverURL string) string {
	return "ws" + strings.TrimPrefix(serverURL, "http") + "/tunnel"
}

func clientThroughServer(t *testing.T, serverURL string) *http.Client {
	t.Helper()
	u, err := url.Parse(serverURL)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, u.Host)
	}
	tr := &http.Transport{ForceAttemptHTTP2: false, DialContext: dial}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func connectTunnel(t *testing.T, serverURL string, localURL string, mut func(*etunnel.Options)) *etunnel.Tunnel {
	t.Helper()
	local := strings.TrimPrefix(localURL, "http://")
	opts := etunnel.Options{Server: sdkURL(serverURL), LocalAddr: local}
	if mut != nil {
		mut(&opts)
	}
	tun, err := etunnel.Connect(context.Background(), opts)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { tun.Close("test done") })
	return tun
}

func newLocalService(t *testing.T, h http.Handler) string {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts.URL
}

func localMux(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-For") == "" {
			t.Error("missing X-Forwarded-For at local service")
		}
		w.Header().Set("X-Local", "yes")
		io.WriteString(w, "hello world")
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(b)
	})
	return newLocalService(t, mux)
}

func TestBasicHTTPTunnel(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	local := localMux(t)
	tun := connectTunnel(t, srvURL, local, nil)
	if tun.URL() == "" || !strings.HasSuffix(tun.Hostname(), "."+testDomain) {
		t.Fatalf("bad welcome: url=%q host=%q", tun.URL(), tun.Hostname())
	}
	// Free tier TTL is 150 minutes (server.DefaultTiers "free"); the welcome
	// carries it as expiresAt, so the tunnel's remaining lifetime must be
	// just under that.
	const freeTTL = 150 * time.Minute
	if rem := time.Until(tun.ExpiresAt()); rem > freeTTL || rem < freeTTL-2*time.Minute {
		t.Fatalf("free tunnel should have %v expiry, got %v left", freeTTL, rem)
	}

	cli := clientThroughServer(t, srvURL)

	resp, err := cli.Get(tun.URL() + "/hello")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello world" {
		t.Fatalf("GET failed: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Local") != "yes" {
		t.Fatal("response header not forwarded")
	}

	big := bytes.Repeat([]byte("etunnel!"), 64*1024)
	resp, err = cli.Post(tun.URL()+"/echo", "application/octet-stream", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, big) {
		t.Fatalf("POST echo failed: %d len=%d", resp.StatusCode, len(body))
	}
}

func TestStreamingResponse(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	streamer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := w.(http.Flusher)
		for i := 0; i < 5; i++ {
			io.WriteString(w, "chunk-")
			f.Flush()
			time.Sleep(30 * time.Millisecond)
		}
	})
	local := newLocalService(t, streamer)
	tun := connectTunnel(t, srvURL, local, nil)
	cli := clientThroughServer(t, srvURL)

	resp, err := cli.Get(tun.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "chunk-chunk-chunk-chunk-chunk-" {
		t.Fatalf("stream body mismatch: %q", got)
	}
}

func TestUnknownSubdomain404(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	cli := clientThroughServer(t, srvURL)
	resp, err := cli.Get("http://nope-does-not-exist." + testDomain + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
}

func TestLandingPage(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	cli := clientThroughServer(t, srvURL)
	resp, err := cli.Get("http://" + testDomain + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(b), "etunnel") {
		t.Fatalf("landing page missing: %d %q", resp.StatusCode, b)
	}
}

func TestAnonymousCannotUseCustomSubdomain(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	local := newLocalService(t, http.NotFoundHandler())
	_, err := etunnel.Connect(context.Background(), etunnel.Options{
		Server:    sdkURL(srvURL),
		LocalAddr: strings.TrimPrefix(local, "http://"),
		Subdomain: "myname",
	})
	apiErr, ok := err.(*etunnel.APIError)
	if !ok {
		t.Fatalf("expected APIError, got %v", err)
	}
	if apiErr.Code != "subdomain_plan" {
		t.Fatalf("expected subdomain_plan, got %s", apiErr.Code)
	}
}

func TestPaidCustomSubdomains(t *testing.T) {
	srv, srvURL := startTestServer(t, nil)
	acct, err := srv.Accounts().Create("dev@example.com", "starter")
	if err != nil {
		t.Fatal(err)
	}
	// Ownership gate: custom names must be added to the account first (portal /me).
	srv.Accounts().Mutate("dev@example.com", func(a *server.Account) { a.Domains = []string{"mydev"} })
	local := newLocalService(t, http.NotFoundHandler())

	tun := connectTunnel(t, srvURL, local, func(o *etunnel.Options) {
		o.Token = acct.APIKey
		o.Subdomain = "mydev"
	})
	if !strings.HasPrefix(tun.Hostname(), "mydev.") {
		t.Fatalf("custom hostname not assigned: %q", tun.Hostname())
	}
	if tun.ExpiresAt().Before(time.Now().Add(71 * time.Hour)) {
		t.Fatal("starter tier should get 72h ttl")
	}

	_, err = etunnel.Connect(context.Background(), etunnel.Options{
		Server:    sdkURL(srvURL),
		LocalAddr: strings.TrimPrefix(local, "http://"),
		Token:     acct.APIKey,
		Subdomain: "other",
	})
	apiErr, ok := err.(*etunnel.APIError)
	if !ok || apiErr.Code != "limit_reached" {
		t.Fatalf("expected limit_reached, got %v", err)
	}

	tun2 := connectTunnel(t, srvURL, local, func(o *etunnel.Options) {
		o.Token = acct.APIKey
	})
	if tun2.Hostname() == tun.Hostname() {
		t.Fatal("second tunnel got the same hostname")
	}
}

func TestBadTokenRejected(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	local := newLocalService(t, http.NotFoundHandler())
	_, err := etunnel.Connect(context.Background(), etunnel.Options{
		Server:    sdkURL(srvURL),
		LocalAddr: strings.TrimPrefix(local, "http://"),
		Token:     "et_bogus",
	})
	apiErr, ok := err.(*etunnel.APIError)
	if !ok || apiErr.Code != "unauthorized" {
		t.Fatalf("expected unauthorized, got %v", err)
	}
}

func TestTTLExpiry(t *testing.T) {
	_, srvURL := startTestServer(t, func(c *server.Config) {
		c.Tiers["micro"] = &server.Tier{Name: "Micro", TTL: 400 * time.Millisecond}
		c.DefaultTier = "micro"
	})
	local := newLocalService(t, http.NotFoundHandler())
	tun := connectTunnel(t, srvURL, local, nil)

	select {
	case <-tun.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("tunnel did not expire")
	}
	if tun.CloseReason() != "ttl_expired" {
		t.Fatalf("expected ttl_expired, got %q", tun.CloseReason())
	}
}

func TestBandwidthLimit(t *testing.T) {
	_, srvURL := startTestServer(t, func(c *server.Config) {
		c.Tiers["slow"] = &server.Tier{Name: "Slow", Bandwidth: 512_000}
		c.DefaultTier = "slow"
	})
	payload := bytes.Repeat([]byte("x"), 256*1024)
	big := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	})
	local := newLocalService(t, big)
	tun := connectTunnel(t, srvURL, local, nil)
	cli := clientThroughServer(t, srvURL)

	start := time.Now()
	resp, err := cli.Get(tun.URL() + "/big")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(payload) {
		t.Fatalf("body truncated: %d", len(got))
	}
	if elapsed < 1200*time.Millisecond {
		t.Fatalf("bandwidth limit not enforced: elapsed %v", elapsed)
	}
	t.Logf("256KiB took %v under a 512kbps cap", elapsed)
}

func wsEcho(t *testing.T) string {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "")
		for {
			_, rd, err := ws.Reader(r.Context())
			if err != nil {
				return
			}
			msg, _ := io.ReadAll(rd)
			if err := ws.Write(r.Context(), websocket.MessageText, msg); err != nil {
				return
			}
		}
	})
	return newLocalService(t, h)
}

func TestWebSocketPassthrough(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	local := wsEcho(t)
	tun := connectTunnel(t, srvURL, local, nil)

	u, _ := url.Parse(srvURL)
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, u.Host)
	}
	wsClient := &http.Client{Transport: &http.Transport{ForceAttemptHTTP2: false, DialContext: dial}}

	wsURL := "ws" + strings.TrimPrefix(tun.URL(), "http") + "/echo"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: wsClient})
	if err != nil {
		t.Fatalf("ws dial through tunnel: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	for i := 0; i < 3; i++ {
		msg := []byte("ping-through-tunnel")
		if err := ws.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, rd, err := ws.Reader(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		got, _ := io.ReadAll(rd)
		if !bytes.Equal(got, msg) {
			t.Fatalf("echo mismatch: %q", got)
		}
	}
}

func TestConcurrentRequests(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		io.WriteString(w, r.URL.Query().Get("id"))
	})
	local := newLocalService(t, h)
	tun := connectTunnel(t, srvURL, local, nil)
	cli := clientThroughServer(t, srvURL)

	var wg sync.WaitGroup
	var mu sync.Mutex
	failed := 0
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := cli.Get(tun.URL() + "/?id=" + string(rune('a'+i%26)))
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}
			io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				mu.Lock()
				failed++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if failed > 0 {
		t.Fatalf("%d/24 concurrent requests failed", failed)
	}
}

// Regression: the server's brand-asset file server used to claim the global
// /assets/ subtree, so a tunneled WebUI's own /assets/*.js|css requests never
// reached the tunnel - they hit the FileServer and returned Go's default
// "404 page not found". /assets/ must be host-scoped: base host gets brand
// files, any tunnel subdomain proxies to the local service.
func TestTunnelServesOwnAssets(t *testing.T) {
	_, srvURL := startTestServer(t, nil)
	ui := http.NewServeMux()
	ui.HandleFunc("/assets/app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		io.WriteString(w, "window.__ui=1")
	})
	ui.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<html>ui</html>")
	})
	local := newLocalService(t, ui)
	tun := connectTunnel(t, srvURL, local, nil)
	cli := clientThroughServer(t, srvURL)

	resp, err := cli.Get(tun.URL() + "/assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("tunneled asset: %d %q", resp.StatusCode, body)
	}
	if string(body) != "window.__ui=1" {
		t.Fatalf("tunneled asset body: %q", body)
	}

	// Homepage still proxies (control).
	resp, err = cli.Get(tun.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("tunneled homepage: %d", resp.StatusCode)
	}
}

// PROTOCOL.md 3a: the edge answers /.well-known/etunnel-health itself - 200
// for a live tunnel, 404 when it does not know the hostname, always marked
// X-Etunnel-Edge so SDKs can tell the edge from a middlebox - and the path
// never reaches the local service.
func TestEdgeHealthEndpoint(t *testing.T) {
	var localHits atomic.Int32
	local := newLocalService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		_, _ = w.Write([]byte("local"))
	}))
	_, serverURL := startTestServer(t, nil)
	tun := connectTunnel(t, serverURL, local, nil)
	client := clientThroughServer(t, serverURL)
	host := tun.Hostname()

	get := func(method, host string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+host+server.EdgeHealthPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	live := get(http.MethodGet, host)
	if live.StatusCode != http.StatusOK || live.Header.Get(server.EdgeHeader) != "1" {
		t.Fatalf("live tunnel: status=%d marker=%q", live.StatusCode, live.Header.Get(server.EdgeHeader))
	}
	if cc := live.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	body, _ := io.ReadAll(live.Body)
	if !strings.Contains(string(body), "\"ok\":true") {
		t.Errorf("live body = %q", body)
	}
	if head := get(http.MethodHead, host); head.StatusCode != http.StatusOK || head.Header.Get(server.EdgeHeader) != "1" {
		t.Errorf("HEAD: status=%d", head.StatusCode)
	}
	if post := get(http.MethodPost, host); post.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST on live tunnel: status=%d, want 405", post.StatusCode)
	}
	unknown := get(http.MethodGet, "never-opened-zzz."+testDomain)
	if unknown.StatusCode != http.StatusNotFound || unknown.Header.Get(server.EdgeHeader) != "1" {
		t.Fatalf("unknown tunnel: status=%d marker=%q, want 404 + marker", unknown.StatusCode, unknown.Header.Get(server.EdgeHeader))
	}
	if body, _ = io.ReadAll(unknown.Body); !strings.Contains(string(body), "tunnel_not_found") {
		t.Errorf("unknown body = %q", body)
	}

	// Once the client leaves, the edge must stop vouching for the name.
	tun.Close("test done")
	deadline := time.Now().Add(3 * time.Second)
	for {
		gone := get(http.MethodGet, host)
		if gone.StatusCode == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("edge still vouches for %s after close (status %d)", host, gone.StatusCode)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := localHits.Load(); n != 0 {
		t.Fatalf("probe path reached the local service %d time(s)", n)
	}
}

// End to end through PROTOCOL.md 3a with the real server: the SDK's probe
// against the live edge (dialled via the test listener, Host = tunnel
// hostname) settles on EdgeOK and leaves a healthy tunnel open. The "edge
// does not know this tunnel" path is covered by TestEdgeHealthEndpoint (the
// marked 404) and the sdk package's TestEdgeProbeClosesWhenEdgeLostTunnel
// (the client reaction); reproducing it here would need a live socket with a
// dropped registry entry, which only a cluster peer split produces.
func TestEdgeProbeAgainstRealEdge(t *testing.T) {
	local := newLocalService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	_, serverURL := startTestServer(t, nil)

	healthy := connectTunnel(t, serverURL, local, func(o *etunnel.Options) {
		o.EdgeProbeInterval = 50 * time.Millisecond
		o.EdgeProbeURL = serverURL
	})
	deadline := time.Now().Add(3 * time.Second)
	for healthy.EdgeState() != etunnel.EdgeOK && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if healthy.EdgeState() != etunnel.EdgeOK {
		t.Fatalf("state = %s, want ok against the real edge", healthy.EdgeState())
	}
	select {
	case <-healthy.Done():
		t.Fatalf("healthy probe must not close the tunnel (reason %q)", healthy.CloseReason())
	case <-time.After(300 * time.Millisecond):
	}
}
