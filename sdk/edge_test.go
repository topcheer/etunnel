package etunnel

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/topcheer/etunnel/protocol"
)

// startWelcomeAndStay accepts one WS connection, answers hello with a welcome
// and keeps the socket open (replying to pings) until the test ends.
func startWelcomeAndStay(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx := r.Context()
		wel, _ := protocol.EncodeControl(&protocol.Welcome{
			Type: protocol.MsgWelcome, URL: "https://edge.test", Subdomain: "edge",
		})
		for {
			_, raw, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if m, ok := protocol.DecodeControl(raw); ok == nil {
				if p, isPing := m.(*protocol.Ping); isPing {
					_ = ws.Write(ctx, websocket.MessageText, mustEncode(t, &protocol.Pong{Type: protocol.MsgPong, TS: p.TS}))
					continue
				}
			}
			_ = ws.Write(ctx, websocket.MessageText, wel)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func mustEncode(t *testing.T, m any) []byte {
	t.Helper()
	b, err := protocol.EncodeControl(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeEdge serves the probe path with a switchable answer: 0 = connection
// refused (server closed), otherwise status + optional edge marker.
type fakeEdge struct {
	status atomic.Int32
	marked atomic.Bool
	hits   atomic.Int32
	ts     *httptest.Server
	base   string // probe base URL, set by the test before connecting
}

func newFakeEdge(t *testing.T) *fakeEdge {
	t.Helper()
	f := &fakeEdge{}
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if r.URL.Path != EdgeHealthPath {
			http.NotFound(w, r)
			return
		}
		if f.marked.Load() {
			w.Header().Set(edgeHeader, "1")
		}
		w.WriteHeader(int(f.status.Load()))
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(f.ts.Close)
	f.base = f.ts.URL
	return f
}

// logCapture is what a test saw through OnLog. The edge probe logs from its
// own goroutine while the test goroutine reads, so both sides take the lock:
// a plain slice here is a data race in the test, and the race detector fails
// TestEdgeProbeRejectsUnmarkedAnswer with it under load.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *logCapture) add(line string) {
	c.mu.Lock()
	c.lines = append(c.lines, line)
	c.mu.Unlock()
}

// snapshot is a copy the test may read while the probe keeps logging.
func (c *logCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func (f *fakeEdge) connect(t *testing.T, interval time.Duration, logs *logCapture) *Tunnel {
	t.Helper()
	ws := startWelcomeAndStay(t)
	opts := Options{
		Server:            "ws" + strings.TrimPrefix(ws.URL, "http") + "/tunnel",
		LocalAddr:         "127.0.0.1:1",
		EdgeProbeInterval: interval,
		EdgeProbeURL:      f.base,
		OnLog: func(format string, args ...any) {
			if logs != nil {
				logs.add(strings.TrimSpace(fmt.Sprintf(format, args...)))
			}
		},
	}
	tun, err := Connect(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tun.Close("test done") })
	return tun
}

func waitState(t *testing.T, tun *Tunnel, want EdgeState, d time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if tun.EdgeState() == want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// The edge answering 404 for our hostname (with the edge marker) means it no
// longer routes us: after two consecutive answers the tunnel closes so the
// reconnecting supervisor re-lands it.
func TestEdgeProbeClosesWhenEdgeLostTunnel(t *testing.T) {
	edge := newFakeEdge(t)
	edge.status.Store(http.StatusNotFound)
	edge.marked.Store(true)
	var logs logCapture
	tun := edge.connect(t, 40*time.Millisecond, &logs)

	select {
	case <-tun.Done():
	case <-time.After(4 * time.Second):
		t.Fatalf("tunnel still open after %d lost probes (hits=%d)", edgeLostThreshold, edge.hits.Load())
	}
	if got := tun.CloseReason(); got != "edge lost tunnel" {
		t.Fatalf("close reason = %q, want %q", got, "edge lost tunnel")
	}
	if edge.hits.Load() < int32(edgeLostThreshold) {
		t.Fatalf("probe ran %d times, threshold not honoured", edge.hits.Load())
	}
	if !containsLog(&logs, "edge does not know this tunnel") {
		t.Fatalf("missing explanation in log: %v", logs.snapshot())
	}
}

// An edge that cannot be reached from this host (offline, DNS, proxy) is
// reported but the tunnel is kept: visitors on other networks may still be
// served. Recovery flips the state back.
func TestEdgeProbeUnreachableKeepsTunnelAndRecovers(t *testing.T) {
	edge := newFakeEdge(t)
	edge.status.Store(http.StatusOK)
	edge.marked.Store(true)
	// Phase 1: point the probe at a closed port.
	edge.ts.Close()
	var logs logCapture
	tun := edge.connect(t, 40*time.Millisecond, &logs)
	if !waitState(t, tun, EdgeUnreachable, 3*time.Second) {
		t.Fatalf("state = %s, want unreachable; logs=%v", tun.EdgeState(), logs.snapshot())
	}
	// Phase 2: the real edge comes back (new server, same base override).
	edge2 := newFakeEdge(t)
	edge2.status.Store(http.StatusOK)
	edge2.marked.Store(true)
	tun.edgeProbeBase.Store(edge2.base)
	if !waitState(t, tun, EdgeOK, 3*time.Second) {
		t.Fatalf("state = %s, want ok after recovery; logs=%v", tun.EdgeState(), logs.snapshot())
	}
	select {
	case <-tun.Done():
		t.Fatal("tunnel must stay open across an unreachable edge")
	case <-time.After(300 * time.Millisecond):
	}
	if !containsLog(&logs, "edge unreachable") || !containsLog(&logs, "edge reachable") {
		t.Fatalf("want both transition lines in log: %v", logs.snapshot())
	}
}

// A 200 without the edge marker is some middlebox answering for the name -
// unreachable, not ok, and never "lost".
func TestEdgeProbeRejectsUnmarkedAnswer(t *testing.T) {
	edge := newFakeEdge(t)
	edge.status.Store(http.StatusOK) // marked = false
	var logs logCapture
	tun := edge.connect(t, 40*time.Millisecond, &logs)
	if !waitState(t, tun, EdgeUnreachable, 3*time.Second) {
		t.Fatalf("state = %s, want unreachable; logs=%v", tun.EdgeState(), logs.snapshot())
	}
	select {
	case <-tun.Done():
		t.Fatal("unmarked answers must not close the tunnel")
	case <-time.After(400 * time.Millisecond):
	}
	if !containsLog(&logs, "not an etunnel edge") {
		t.Fatalf("want the middlebox explained in log: %v", logs.snapshot())
	}
}

// Negative interval disables probing: no request, state stays unknown.
func TestEdgeProbeDisabled(t *testing.T) {
	edge := newFakeEdge(t)
	edge.status.Store(http.StatusOK)
	edge.marked.Store(true)
	tun := edge.connect(t, -1, nil)
	time.Sleep(300 * time.Millisecond)
	if tun.EdgeState() != EdgeUnknown {
		t.Fatalf("state = %s, want unknown with probing disabled", tun.EdgeState())
	}
	if edge.hits.Load() != 0 {
		t.Fatalf("probe ran %d times while disabled", edge.hits.Load())
	}
}

// A healthy edge flips the state to ok exactly as PROTOCOL.md 3a promises.
func TestEdgeProbeOK(t *testing.T) {
	edge := newFakeEdge(t)
	edge.status.Store(http.StatusOK)
	edge.marked.Store(true)
	tun := edge.connect(t, 40*time.Millisecond, nil)
	if !waitState(t, tun, EdgeOK, 3*time.Second) {
		t.Fatalf("state = %s, want ok", tun.EdgeState())
	}
}

func containsLog(logs *logCapture, sub string) bool {
	for _, l := range logs.snapshot() {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}
