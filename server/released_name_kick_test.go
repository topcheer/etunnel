package server

// A purchased name that leaves its owner - refunded, or run past its days -
// takes its tunnel with it. The name is on sale again the same moment, and a
// tunnel left on it would keep the name registered (the next buyer could
// not open it) and keep answering on it until the plan's tunnel TTL.

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/topcheer/etunnel/protocol"
)

const (
	byeRefunded = "purchased subdomain refunded"
	byeExpired  = "purchased subdomain expired"
)

// buyerServer is a real server with one Free account that paid "order-1"
// for the 3-character name abc and registered it.
func buyerServer(t *testing.T, expires time.Time) (*Server, *httptest.Server, Account) {
	t.Helper()
	s, _, ts := quotaTestServer(t, nil)
	acct, err := s.createAccountChecked("buyer@t.test", "free")
	if err != nil {
		t.Fatal(err)
	}
	s.accounts.Mutate(acct.Email, func(a *Account) {
		a.ShortDomains = []ShortDomain{{Len: 3, Name: "abc", ExpiresAt: expires, Receipts: []string{"order-1"}}}
		a.Domains = []string{"abc"}
	})
	return s, ts, accountOf(t, s, acct.Email)
}

// tunnelReply is the first control message of a handshake: Welcome on
// success, an error message on refusal.
type tunnelReply struct {
	Type      string `json:"type"`
	Subdomain string `json:"subdomain"`
	Reason    string `json:"reason"`
}

// dialKeyedAs opens a tunnel for the account, on name or on a random name
// when name is empty, and returns the connection and the name it got.
func dialKeyedAs(t *testing.T, ts *httptest.Server, key, name string) (*websocket.Conn, string) {
	t.Helper()
	ws, got := dialKeyed(t, ts, key, name)
	if got.Subdomain == "" || (name != "" && got.Subdomain != name) {
		t.Fatalf("no tunnel on %q: type=%q reason=%q subdomain=%q", name, got.Type, got.Reason, got.Subdomain)
	}
	return ws, got.Subdomain
}

// dialKeyed sends one Hello and reads the first control message back. The
// connection is closed with the test.
func dialKeyed(t *testing.T, ts *httptest.Server, key, name string) (*websocket.Conn, tunnelReply) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/tunnel", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { ws.Close(websocket.StatusNormalClosure, "") })
	hello, _ := json.Marshal(&protocol.Hello{
		Type: protocol.MsgHello, Proto: protocol.ProtoVersion, Token: key, Subdomain: name,
	})
	if err := ws.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatalf("hello: %v", err)
	}
	_, raw, err := ws.Read(ctx)
	if err != nil {
		return ws, tunnelReply{Reason: "closed without a reply: " + err.Error()}
	}
	var got tunnelReply
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("reply not json: %v", err)
	}
	return ws, got
}

// byeReason reads until the server's bye and returns its reason.
func byeReason(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("tunnel closed without a bye: %v", err)
		}
		var m struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			continue // a frame of another kind; the bye is JSON text
		}
		if m.Type == protocol.MsgBye {
			return m.Reason
		}
	}
}

// assertHeld fails when no live tunnel holds name any more: it was closed
// while it should have kept running.
func assertHeld(t *testing.T, s *Server, name string) {
	t.Helper()
	sess := s.reg.Lookup(name)
	if sess == nil {
		t.Fatalf("no live tunnel on %q", name)
	}
	select {
	case <-sess.closed:
		t.Fatalf("the tunnel on %q was closed", name)
	default:
	}
}

func TestRefundClosesTheTunnelOnTheReleasedName(t *testing.T) {
	s, ts, acct := buyerServer(t, time.Now().Add(30*24*time.Hour))
	wsName, _ := dialKeyedAs(t, ts, acct.APIKey, "abc")
	_, other := dialKeyedAs(t, ts, acct.APIKey, "")

	// A refund of another order touches nothing.
	s.revokeShortDomainEntitlement(acct.Email, "order-other")
	assertHeld(t, s, "abc")
	assertHeld(t, s, other)
	if got := accountOf(t, s, acct.Email); len(got.ShortDomains) != 1 {
		t.Fatalf("an unrelated receipt revoked the record: %+v", got.ShortDomains)
	}

	s.revokeShortDomainEntitlement(acct.Email, "order-1")
	got := accountOf(t, s, acct.Email)
	if len(got.ShortDomains) != 0 || len(got.Domains) != 0 {
		t.Fatalf("refund did not release the name: records=%+v domains=%v", got.ShortDomains, got.Domains)
	}
	if reason := byeReason(t, wsName); reason != byeRefunded {
		t.Fatalf("tunnel on the refunded name: bye reason %q", reason)
	}
	if s.reg.Lookup("abc") != nil {
		t.Fatal("the released name is still held: the next buyer could not open it")
	}
	assertHeld(t, s, other)

	// Back on sale: the buyer who refunded is refused the name, and it can
	// be taken again.
	if _, w := dialKeyed(t, ts, acct.APIKey, "abc"); w.Subdomain != "" {
		t.Fatalf("the buyer who refunded opened a tunnel on %q", w.Subdomain)
	}
	if err := s.reg.Acquire("abc", &Session{id: "next-buyer", sub: "abc", closed: make(chan struct{})}); err != nil {
		t.Fatalf("name not free for the next buyer: %v", err)
	}
}

func TestExpiryClosesTheTunnelOnTheReleasedName(t *testing.T) {
	s, ts, acct := buyerServer(t, time.Now().Add(-time.Minute))
	wsName, _ := dialKeyedAs(t, ts, acct.APIKey, "abc")
	_, other := dialKeyedAs(t, ts, acct.APIKey, "")

	s.reapExpiredShortDomains(time.Now())
	got := accountOf(t, s, acct.Email)
	if len(got.ShortDomains) != 0 || len(got.Domains) != 0 {
		t.Fatalf("expiry did not release the name: records=%+v domains=%v", got.ShortDomains, got.Domains)
	}
	if reason := byeReason(t, wsName); reason != byeExpired {
		t.Fatalf("tunnel on the expired name: bye reason %q", reason)
	}
	if s.reg.Lookup("abc") != nil {
		t.Fatal("the expired name is still held: the next buyer could not open it")
	}
	assertHeld(t, s, other)
}

// The hourly sweep leaves a running record and its tunnel alone.
func TestExpirySweepKeepsTheTunnelOnARunningName(t *testing.T) {
	s, ts, acct := buyerServer(t, time.Now().Add(30*24*time.Hour))
	_, _ = dialKeyedAs(t, ts, acct.APIKey, "abc")

	s.reapExpiredShortDomains(time.Now())
	if got := accountOf(t, s, acct.Email); len(got.ShortDomains) != 1 {
		t.Fatalf("a running record was reaped: %+v", got.ShortDomains)
	}
	assertHeld(t, s, "abc")
}
