package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Issue #13: etunneld is the network edge, so caller-supplied forwarding
// headers are untrusted. They must be replaced, never extended.

func TestForwardedHeadersAreAuthoritative(t *testing.T) {
	for _, isUpgrade := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "https://dev.t.test/", nil)
		req.RemoteAddr = "203.0.113.9:5555"
		req.Host = "dev.t.test"
		req.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
		req.Header.Set("X-Real-Ip", "1.2.3.4")
		req.Header.Set("X-Forwarded-Host", "evil.example")
		req.Header.Set("X-Forwarded-Proto", "https")

		h := forwardRequestHeaders(req, isUpgrade)

		assertHeader(t, h, "X-Forwarded-For", "203.0.113.9", isUpgrade)
		assertHeader(t, h, "X-Real-Ip", "203.0.113.9", isUpgrade)
		assertHeader(t, h, "X-Forwarded-Host", "dev.t.test", isUpgrade)
	}
}

// A request with no forwarding headers still gets a single authoritative hop.
func TestForwardedHeadersSynthesised(t *testing.T) {
	// Plain http on purpose: this case asserts X-Forwarded-Proto reports "http"
	// for the TLS-less listener that only redirects/terminates ACME.
	req := httptest.NewRequest(http.MethodGet, "http://dev.t.test/", nil)
	req.RemoteAddr = "198.51.100.7:1234"
	req.Host = "dev.t.test"
	h := forwardRequestHeaders(req, false)
	assertHeader(t, h, "X-Forwarded-For", "198.51.100.7", false)
	assertHeader(t, h, "X-Real-Ip", "198.51.100.7", false)
	assertHeader(t, h, "X-Forwarded-Host", "dev.t.test", false)
	assertHeader(t, h, "X-Forwarded-Proto", "http", false)
}

func assertHeader(t *testing.T, h map[string][]string, name, want string, isUpgrade bool) {
	t.Helper()
	got := h[name]
	if len(got) != 1 || got[0] != want {
		t.Fatalf("upgrade=%v %s = %v, want exactly [%q]", isUpgrade, name, got, want)
	}
}

// Behind a trusted TLS-terminating proxy (Helm chart: -tls-mode=http) the
// socket is plain HTTP; the forwarded scheme must describe the visitor's hop.
func TestForwardedProtoFromTrustedProxy(t *testing.T) {
	old := trustForwardedFor
	trustForwardedFor = true
	defer func() { trustForwardedFor = old }()

	req := httptest.NewRequest(http.MethodGet, "http://dev.t.test/", nil)
	req.RemoteAddr = "10.0.0.5:1234"
	req.Host = "dev.t.test"
	req.Header.Set("X-Forwarded-Proto", "https")
	h := forwardRequestHeaders(req, false)
	assertHeader(t, h, "X-Forwarded-Proto", "https", false)

	// An unexpected value is ignored (socket truth wins).
	req.Header.Set("X-Forwarded-Proto", "gopher")
	h = forwardRequestHeaders(req, false)
	assertHeader(t, h, "X-Forwarded-Proto", "http", false)
}

// The internal listener is the cluster's peer-forwarding surface: it requires
// the peer marker, only serves tunnel hosts, and must not expose the portal.
func TestInternalHandlerRequiresPeerMarker(t *testing.T) {
	s := &Server{cfg: Config{Domain: "t.test"}, reg: newRegistry()}
	h := s.internalHandler()

	for _, tc := range []struct {
		name     string
		host     string
		header   string
		wantHTML bool
	}{
		{"no marker", "dev.t.test", "", false},
		{"base host", "t.test", "peer", false},
		{"tunnel host", "unknown.t.test", "peer", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/", nil)
			r.Host = tc.host
			r.RemoteAddr = "127.0.0.1:5555"
			if tc.header != "" {
				r.Header.Set(ForwardHeader, tc.header)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", w.Code)
			}
			gotHTML := strings.Contains(w.Header().Get("Content-Type"), "text/html")
			if gotHTML != tc.wantHTML {
				t.Fatalf("content-type %q (html=%v), want html=%v", w.Header().Get("Content-Type"), gotHTML, tc.wantHTML)
			}
		})
	}
}

// A trusted forward preserves the first edge's visitor headers; an untrusted
// request always gets this edge's socket truth.
func TestTrustedForwardPreservesVisitorHeaders(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://dev.t.test/x", nil)
	r.Host = "dev.t.test"
	r.RemoteAddr = "203.0.113.9:5555"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	r.Header.Set("X-Real-Ip", "1.2.3.4")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "evil.example")

	setAuthoritativeForwardHeaders(r)
	h := forwardRequestHeaders(r, false)
	assertHeader(t, h, "X-Forwarded-For", "203.0.113.9", false)
	assertHeader(t, h, "X-Real-Ip", "203.0.113.9", false)
	assertHeader(t, h, "X-Forwarded-Proto", "http", false)
	assertHeader(t, h, "X-Forwarded-Host", "dev.t.test", false)

	// Trusted: the first edge already sanitized these; keep them.
	r2 := httptest.NewRequest(http.MethodGet, "http://dev.t.test/x", nil)
	r2.Host = "dev.t.test"
	r2.RemoteAddr = "10.0.0.7:5555"
	r2.Header.Set("X-Forwarded-For", "198.51.100.7")
	r2.Header.Set("X-Real-Ip", "198.51.100.7")
	r2.Header.Set("X-Forwarded-Proto", "https")
	r2.Header.Set("X-Forwarded-Host", "dev.t.test")
	r2 = markTrustedForward(r2)
	h2 := forwardRequestHeaders(r2, false)
	assertHeader(t, h2, "X-Forwarded-For", "198.51.100.7", false)
	assertHeader(t, h2, "X-Real-Ip", "198.51.100.7", false)
	assertHeader(t, h2, "X-Forwarded-Proto", "https", false)
	assertHeader(t, h2, "X-Forwarded-Host", "dev.t.test", false)
}

// With a trusted proxy enabled the authoritative hop is the visitor IP from
// the proxy's header, not the proxy's socket address.
func TestAuthoritativeForwardHeadersUseTrustedClientIP(t *testing.T) {
	old := trustForwardedFor
	trustForwardedFor = true
	defer func() { trustForwardedFor = old }()

	r := httptest.NewRequest(http.MethodGet, "http://dev.t.test/x", nil)
	r.Host = "dev.t.test"
	r.RemoteAddr = "10.0.0.5:5555" // the proxy
	r.Header.Set("X-Real-IP", "198.51.100.7")
	setAuthoritativeForwardHeaders(r)
	if got := r.Header.Get("X-Forwarded-For"); got != "198.51.100.7" {
		t.Fatalf("X-Forwarded-For = %q, want the visitor IP", got)
	}
	h := forwardRequestHeaders(r, false)
	assertHeader(t, h, "X-Forwarded-For", "198.51.100.7", false)
	assertHeader(t, h, "X-Real-Ip", "198.51.100.7", false)
}

// On an internal forward the visitor IP comes from the edge-sanitized headers
// even without -trust-forwarded-for; policy allowIPs must not see the peer.
func TestTrustedForwardClientIPUsesForwardedHeaders(t *testing.T) {
	old := trustForwardedFor
	trustForwardedFor = false
	defer func() { trustForwardedFor = old }()

	r := httptest.NewRequest(http.MethodGet, "http://dev.t.test/x", nil)
	r.RemoteAddr = "10.0.0.9:5555" // the peer
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := clientIP(r).String(); got != "10.0.0.9" {
		t.Fatalf("untrusted clientIP = %q, want the socket address", got)
	}
	r = markTrustedForward(r)
	if got := clientIP(r).String(); got != "198.51.100.7" {
		t.Fatalf("trusted clientIP = %q, want the forwarded visitor IP", got)
	}
}
