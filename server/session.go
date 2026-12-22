package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/time/rate"

	"github.com/topcheer/etunnel/protocol"
)

var (
	errSessionClosed = errors.New("etunnel: session closed")
	errStreamReset   = errors.New("etunnel: stream reset by peer")
)

// ipCounterTTL is the rolling expiry on per-IP anonymous quota keys
// (issue #36). Each accepted handshake from the IP refreshes it, so an active
// NAT with long-lived tunnels never loses its count, while a key whose owner
// vanished (SIGKILL behind a NAT, no Bye) is garbage-collected instead of
// keeping the IP locked out of quota forever.
const ipCounterTTL = 24 * time.Hour

type wsOut struct {
	text bool
	data []byte
}

// Session is one live tunnel: a single WebSocket connection from an SDK
// client, owning a set of multiplexed HTTP streams.
type Session struct {
	// policy is the per-tunnel edge protection from hello.policy (nil = none).
	policy *TunnelPolicy
	srv    *Server
	ws     *websocket.Conn
	ip     string
	remote string
	id     string

	sub      string
	hostname string
	url      string
	custom   bool

	tier    *Tier
	account *Account
	// ipCounter is the counter that granted this session's anonymous
	// per-IP slot (#232): the shared counter normally, the local fallback
	// while it is degraded. Close returns the slot to it.
	ipCounter Counter
	expires   time.Time // zero = no expiry
	// started is the handshake completion time (issue #69): the session
	// ledger's open/close journal lines and the duration column derive
	// from it. Written once at build, read at close.
	started time.Time
	// ttlTimer expires the session; it is stopped on early close so a closed
	// 30-day session is not retained until its expiry (#12). Written and read
	// under mu: the callback can fire before the field is assigned.
	ttlTimer *time.Timer
	limiter  *rate.Limiter

	ctx       context.Context
	cancel    context.CancelFunc
	out       chan wsOut
	closed    chan struct{}
	closeOnce sync.Once
	closeMsg  atomic.Value // string
	// claimed is set once the cluster router claim for s.sub succeeded
	// (#396): Close releases the subdomain cluster-wide only for claimed
	// sessions, so a kick hitting a pre-claim handshake no longer broadcasts
	// a spurious mesh release that a peer would misapply to its own owner
	// mapping (same class #389 fixed at the recheck).
	claimed atomic.Bool
	// byePending holds the bye message when the outbound queue was too full to
	// take it: writeLoop writes it after draining, so the close reason is
	// never silently lost (#12 review).
	byePending atomic.Value // []byte

	mu      sync.Mutex
	streams map[uint32]*Stream
	nextID  uint32

	lastPong     atomic.Int64 // unix nanos
	lastActivity atomic.Int64
	// Usage counters for the companion app (usage.go): requests served,
	// body bytes both ways, distinct visitor IPs and their countries. All
	// atomics or guarded by visMu; the hot path only does atomic adds.
	bytesIn   atomic.Int64
	bytesOut  atomic.Int64
	reqs      atomic.Int64
	visMu     sync.Mutex
	visitors  map[string]struct{}
	countries map[string]int64
}

// Stream is one multiplexed HTTP exchange inside a session. The server sends
// the Req meta message, then DATA/FIN frames carrying the request body; the
// client answers with Res meta then DATA/FIN frames carrying the response
// body (or switches to a raw byte pipe after a 101 upgrade).
type Stream struct {
	id   uint32
	sess *Session

	ctx    context.Context
	cancel context.CancelFunc

	resCh chan *protocol.Res

	frames chan protocol.Frame
	bodyPr *io.PipeReader // response body arriving from the client
	bodyPw *io.PipeWriter

	done     chan struct{}
	doneOnce sync.Once
}

// --- accessors -------------------------------------------------------------

// Subdomain returns the assigned subdomain label.
func (s *Session) Subdomain() string { return s.sub }

// Hostname returns the full tunnel hostname (sub + base domain).
func (s *Session) Hostname() string { return s.hostname }

// URL returns the public URL of the tunnel.
func (s *Session) URL() string { return s.url }

// Plan returns the tier name.
func (s *Session) Plan() string { return s.tier.Name }

// ExpiresAt returns the tunnel expiry (zero when unlimited).
func (s *Session) ExpiresAt() time.Time { return s.expires }

// RemoteIP returns the SDK client IP.
func (s *Session) RemoteIP() string { return s.ip }

// IsCustom reports whether the tunnel holds a plan-gated custom subdomain.
func (s *Session) IsCustom() bool { return s.custom }

// accountEmail returns the account email or "" for anonymous tunnels -
// the journal/ledger projection of account (issue #69).
func (s *Session) accountEmail() string {
	if s.account == nil {
		return ""
	}
	return s.account.Email
}

func (s *Session) streamCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams)
}

// accountTunnelLimitReached reports whether acct already holds the maximum
// number of concurrent tunnels its plan allows (issue #10). Anonymous sessions
// and unlimited plans (MaxTunnels <= 0) are never limited here.
// kickSessionsByAccount closes every live session held by the account with
// the given API key (#350: account deletion / entitlement revocation must
// cascade to the holder's tunnels instead of leaving them served). It
// returns the number of sessions closed.
func (s *Server) kickSessionsByAccount(apiKey, reason string) int {
	return s.kickSessionsWhere(func(sess *Session) bool {
		return sess.account != nil && sess.account.APIKey == apiKey
	}, reason)
}

// kickSessionsByNames closes the account's tunnels that serve one of names,
// and nothing else it runs. A purchased name that left its owner - refunded,
// or past its days - is on sale again the same moment, so its tunnel goes
// with it: left alone it keeps the name registered (the next buyer cannot
// open it) and keeps answering on it until the plan's tunnel TTL. It returns
// the number of sessions closed.
func (s *Server) kickSessionsByNames(apiKey string, names []string, reason string) int {
	if len(names) == 0 {
		return 0
	}
	return s.kickSessionsWhere(func(sess *Session) bool {
		return sess.account != nil && sess.account.APIKey == apiKey && sliceContains(names, sess.sub)
	}, reason)
}

// kickSessionsWhere closes every live session match selects. Sessions are
// located via reg.Snapshot() and closed with a readable reason; Close is
// idempotent (closeOnce), so racing with the holder's own teardown is safe.
// It returns the number of sessions closed.
func (s *Server) kickSessionsWhere(match func(*Session) bool, reason string) int {
	deadline := time.Now().Add(5 * time.Second) // #366: caller-facing budget
	n := 0
	var remainder []*Session
	for _, sess := range s.reg.Snapshot() {
		if !match(sess) {
			continue
		}
		if time.Now().After(deadline) {
			remainder = append(remainder, sess)
			continue
		}
		sess.Close(reason)
		n++
	}
	if len(remainder) > 0 {
		// #385: the remainder is finished in a background goroutine with an
		// independent 30s budget - Close is idempotent, and the caller
		// (delete/rollback handlers) must not block on PG-bound ledger work.
		s.logf("kick: budget exhausted after %d closed; finishing %d remainder async (30s budget)", n, len(remainder))
		// #396: track the finisher so Run's shutdown can wait for it
		// (bounded) instead of leaving a goroutine writing recordClose into a
		// pool that is already closed.
		s.kickWG.Add(1)
		go func() {
			defer s.kickWG.Done()
			background := time.NewTimer(30 * time.Second)
			defer background.Stop()
			for _, sess := range remainder {
				select {
				case <-background.C:
					s.logf("kick: background finisher timed out, %d sessions left to their own TTL", len(remainder))
					return
				default:
				}
				sess.Close(reason)
			}
		}()
	}
	return n
}

func (s *Server) accountTunnelLimitReached(acct *Account, tier *Tier) bool {
	if acct == nil || tier == nil || tier.MaxTunnels <= 0 {
		return false
	}
	return s.reg.countForAccount(acct.APIKey) >= tier.MaxTunnels
}

// --- websocket session entry ----------------------------------------------

// handleTunnelWS upgrades, authenticates, assigns a subdomain and runs the
// session until it ends.
func (s *Server) handleTunnelWS(w http.ResponseWriter, r *http.Request) {
	// #321 LOW8: browsers always attach an Origin to WebSocket connects, and
	// a cross-site page can open anonymous tunnels that burn the visitor's
	// per-IP quota. SDK clients never send one - reject handshakes that do.
	if r.Header.Get("Origin") != "" {
		http.Error(w, "browser-origin tunnels are not supported; use the SDK", http.StatusForbidden)
		return
	}
	// WSS source ban (owner directive): CF Workers/WARP-hosted clients churn
	// tunnel slots; refuse the upgrade before any state is created.
	if banWSS(s, r.RemoteAddr) {
		s.logf("wss: banned source %s (Cloudflare range) refused", r.RemoteAddr)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:   []string{protocol.Subprotocol},
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		return
	}
	ws.SetReadLimit(128 * 1024)

	ip, _, _ := net.SplitHostPort(r.RemoteAddr)

	// Read hello.
	helloCtx, helloCancel := context.WithTimeout(context.Background(), 15*time.Second)
	typ, rd, err := ws.Reader(helloCtx)
	if err != nil {
		helloCancel()
		_ = ws.Close(websocket.StatusProtocolError, "expected hello")
		return
	}
	if typ != websocket.MessageText {
		helloCancel()
		_ = ws.Close(websocket.StatusProtocolError, "expected text hello")
		return
	}
	b, err := io.ReadAll(io.LimitReader(rd, 64*1024))
	helloCancel()
	if err != nil {
		_ = ws.Close(websocket.StatusProtocolError, "bad hello")
		return
	}
	msg, err := protocol.DecodeControl(b)
	if err != nil {
		s.wsErrorClose(ws, protocol.ErrCodeBadMessage, err.Error())
		return
	}
	hello, ok := msg.(*protocol.Hello)
	if !ok {
		s.wsErrorClose(ws, protocol.ErrCodeBadMessage, "expected hello")
		return
	}
	// Per-tunnel edge protection (feature-gap #1/#3). Invalid policy fails
	// the handshake loudly rather than silently serving unprotected.
	var pol *TunnelPolicy
	if len(hello.Policy) > 0 {
		var raw rawPolicy
		if err := json.Unmarshal(hello.Policy, &raw); err != nil {
			s.wsErrorClose(ws, protocol.ErrCodeBadMessage, "policy: "+err.Error())
			return
		}
		tp, err := parseTunnelPolicy(&raw)
		if err != nil {
			s.wsErrorClose(ws, protocol.ErrCodeBadMessage, err.Error())
			return
		}
		pol = tp
	}
	if hello.Proto != protocol.ProtoVersion {
		s.wsErrorClose(ws, protocol.ErrCodeProtoVersion,
			fmt.Sprintf("server speaks proto %d, client sent %d", protocol.ProtoVersion, hello.Proto))
		return
	}
	// hello.version gate (client_version.go): after the wire check, before any
	// account/token work, so an outdated SDK is turned away cheaply and with a
	// message that names the floor and the download URL.
	if err := s.clientVersion.Check(hello.Version); err != nil {
		// Observable on purpose: the error frame goes to the client only, so
		// without this line an operator cannot tell a quiet service from one
		// that is turning every SDK away (which SDK, which version).
		s.logf("tunnel: client_outdated from %s: client=%q version=%q (floor %s)",
			remoteIP(r), hello.Client, hello.Version, s.clientVersion.floorVersion())
		s.wsErrorClose(ws, protocol.ErrCodeClientOutdated, err.Error())
		return
	}

	// Resolve account + tier. The handshake reads a private snapshot: the live
	// *Account is mutated by billing/OAuth under the store lock, and this
	// goroutine (plus the stats handler via sess.account) must not observe
	// those writes unsynchronised (issue #4).
	var acct *Account
	if hello.Token != "" {
		snap, found := s.accounts.Snapshot(hello.Token)
		if !found {
			s.wsErrorClose(ws, protocol.ErrCodeUnauthorized, "unknown API token")
			return
		}
		acct = &snap
	} else if s.cfg.RequireToken {
		s.wsErrorClose(ws, protocol.ErrCodeUnauthorized, "this server requires an API token")
		return
	}
	tierID := s.cfg.DefaultTier
	if acct != nil {
		tierID = acct.Tier
	}
	tier, ok := s.cfg.Tiers[tierID]
	if !ok {
		s.wsErrorClose(ws, protocol.ErrCodeUnauthorized, "account tier no longer exists")
		return
	}

	// Per-account concurrent tunnel cap (issue #10): per-IP limits only cover
	// anonymous tunnels, so without this one key could hold every subdomain and
	// every registry/TLS slot it can request.
	if s.accountTunnelLimitReached(acct, tier) {
		s.wsErrorClose(ws, protocol.ErrCodeLimitReached,
			fmt.Sprintf("plan %s allows %d concurrent tunnel(s)", tier.Name, tier.MaxTunnels))
		return
	}

	// Per-IP limit for anonymous tunnels. In a cluster this counter is the
	// shared one (Redis), so the limit is global; single node keeps the
	// in-memory counter with identical semantics.
	//
	// The accepted key gets a rolling expiry (issue #36): nothing else bounds
	// the keyspace, and without a TTL every accepted handshake leaves a
	// Redis key with TTL=-1 that only a clean disconnect would remove. The
	// TTL is refreshed on each accepted handshake from the same IP.
	// Per-IP limit for anonymous tunnels (#232): the decision lives in
	// takeIPSlot; ipSlot is the counter that granted this handshake's slot
	// (nil when none was needed), so releases always go back to the ledger
	// that actually took them - the shared counter in the happy path, the
	// local fallback while it is degraded.
	var ipSlot Counter
	releaseIPSlot := func() {
		if ipSlot != nil {
			_ = ipSlot.Decr(r.Context(), "ip:"+ip)
			ipSlot = nil
		}
	}
	// Burst guard (anonymous only): new tunnels per network prefix per minute.
	// Runs before the per-IP slot is taken so a rejection needs no release.
	// Observed: 8 tunnels in 40s from 94.192.76.1/.2/.3 - three IPs, one /24,
	// each under the per-IP limit; rejected with too_many_tunnels so the
	// client backs off, and the admin channel is paged once per prefix.
	if acct == nil && !s.takeIP24Slot(r.Context(), ip) {
		s.wsErrorClose(ws, protocol.ErrCodeTooManyTunnels,
			"too many new tunnels from your network, retry in a minute")
		return
	}
	if acct == nil && s.cfg.MaxTunnelsPerIP > 0 && s.counter != nil {
		if ipSlot = s.takeIPSlot(r.Context(), ip); ipSlot == nil {
			s.wsErrorClose(ws, protocol.ErrCodeTooManyTunnels,
				fmt.Sprintf("too many tunnels from %s", ip))
			return
		}
	}

	// Build the session before acquiring a subdomain (registry needs it).
	now := time.Now()
	sid := make([]byte, 8)
	_, _ = rand.Read(sid)
	ctx, cancel := context.WithCancel(r.Context())
	sess := &Session{
		policy:    pol,
		srv:       s,
		ws:        ws,
		ip:        ip,
		remote:    r.RemoteAddr,
		id:        hex.EncodeToString(sid),
		tier:      tier,
		account:   acct,
		ipCounter: ipSlot,
		ctx:       ctx,
		cancel:    cancel,
		out:       make(chan wsOut, 256),
		closed:    make(chan struct{}),
		streams:   make(map[uint32]*Stream),
		nextID:    1,
		started:   now,
	}
	if tier.Bandwidth > 0 {
		sess.limiter = rate.NewLimiter(rate.Limit(tier.Bandwidth/8), protocol.MaxPayload)
	}
	// Identity fields are final BEFORE the registry publishes the session:
	// Close/usage/API readers locate sessions through the registry, so a kick
	// landing mid-handshake can no longer Close a half-initialized session
	// (which read an empty sub and leaked its registry slot/counters) or race
	// these writes from another goroutine.
	expiryForTier := time.Time{}
	if tier.TTL > 0 {
		expiryForTier = now.Add(tier.TTL)
	}
	setIdentity := func(sub string, custom bool, expires time.Time) {
		sess.sub = sub
		sess.custom = custom
		sess.hostname = sub + "." + s.cfg.Domain
		sess.url = s.cfg.PublicScheme + "://" + sess.hostname
		sess.expires = expires
	}

	// Resolve subdomain. A valid resume token reclaims the previous subdomain.
	// #292: the token is bound to the presenting identity (account, or client
	// IP for anonymous tunnels) and resume no longer short-circuits plan
	// gating - custom names re-pass the same ownership/quota checks the
	// request path applies. Any rejection falls through to normal resolution.
	resumed := ""
	if hello.Resume != "" {
		tok, err := verifyResumeToken(hello.Resume, resumeOwner(acct, ip), time.Now())
		sub := tok.sub // zero value when the token is invalid
		switch {
		case err != nil:
			s.logf("session %s: resume token rejected: %v", sess.id, err)
		case tok.custom && (acct == nil || tier.CustomDomains <= 0):
			s.logf("session %s: resume of %s rejected: plan grants no custom subdomains (#292)", sess.id, sub)
		case tok.custom && !containsStr(acct.Domains, sub):
			// #292: ownership gate, same as the request path.
			s.logf("session %s: resume of %s rejected: name not in the account domain list (#292)", sess.id, sub)
		case tok.custom && protocol.ValidateSubdomain(sub) != nil:
			s.logf("session %s: resume of %s rejected: invalid subdomain (#292)", sess.id, sub)
		default:
			// A random subdomain has no ownership record; the identity binding
			// inside the token is the proof of entitlement.
			exp := tok.sessExpiry
			if exp.IsZero() {
				exp = expiryForTier // unbounded original: the current plan's TTL applies
			}
			setIdentity(sub, tok.custom, exp)
			var aerr error
			if tok.custom {
				// #312: count and acquire share the registry lock
				// (AcquireCustom), so concurrent resumes of different custom
				// names - e.g. a supervisor replaying several tokens after a
				// restart - cannot each pass a pre-check and exceed the plan
				// quota. Quota failure falls through like any other rejection.
				aerr = s.reg.AcquireBounded(sub, sess, acct, tier.MaxTunnels, true, tier.CustomDomains)
				if errors.Is(aerr, ErrAccountQuota) {
					s.logf("session %s: resume of %s rejected: plan %s allows %d custom subdomain(s), all in use (#292/#312)", sess.id, sub, tier.Name, tier.CustomDomains)
					break
				}
			} else {
				// #331 M1: random-name resumes enforce MaxTunnels atomically
				// too - a supervisor replaying N random tokens concurrently
				// must not exceed the plan's concurrent-tunnel limit.
				aerr = s.reg.AcquireBounded(sub, sess, acct, tier.MaxTunnels, false, 0)
				if errors.Is(aerr, ErrAccountQuota) {
					s.logf("session %s: resume of %s rejected: plan %s allows %d concurrent tunnel(s), all in use (#331)", sess.id, sub, tier.Name, tier.MaxTunnels)
					break
				}
			}
			if aerr == nil {
				resumed = sub
				s.logf("session %s: resumed subdomain %s", sess.id, sub)
			} else {
				s.logf("session %s: resume token valid but %s is taken, falling through", sess.id, sub)
			}
		}
	}
	if resumed == "" && hello.Subdomain != "" {
		if acct == nil || tier.CustomDomains <= 0 {
			cancel()
			releaseIPSlot()
			s.wsErrorClose(ws, protocol.ErrCodeSubdomainPlan,
				"a static subdomain needs a (free) API key - register at /me to claim one")
			return
		}
		if used := s.reg.countCustomForAccount(acct); used >= tier.CustomDomains {
			cancel()
			releaseIPSlot()
			s.wsErrorClose(ws, protocol.ErrCodeLimitReached,
				fmt.Sprintf("plan %s allows %d custom subdomain(s), all in use", tier.Name, tier.CustomDomains))
			return
		}
		sub := protocol.NormalizeSubdomain(hello.Subdomain)
		// Ownership gate: paid users may only claim subdomains they added
		// via the portal (/me) - purchase alone does not unlock any name.
		if !containsStr(acct.Domains, sub) {
			cancel()
			releaseIPSlot()
			s.wsErrorClose(ws, protocol.ErrCodeSubdomainPlan,
				fmt.Sprintf("subdomain %q is not in your account's domain list (add it at /me first)", sub))
			return
		}
		if err := protocol.ValidateSubdomain(sub); err != nil {
			cancel()
			releaseIPSlot()
			s.wsErrorClose(ws, protocol.ErrCodeSubdomainBad, err.Error())
			return
		}
		// #304 A-3: quota is enforced atomically inside AcquireCustom; the
		// pre-count above stays as the friendly fast path only.
		setIdentity(sub, true, expiryForTier)
		if err := s.reg.AcquireBounded(sub, sess, acct, tier.MaxTunnels, true, tier.CustomDomains); err != nil {
			cancel()
			releaseIPSlot()
			if errors.Is(err, ErrAccountQuota) {
				s.wsErrorClose(ws, protocol.ErrCodeLimitReached,
					fmt.Sprintf("plan %s allows %d custom subdomain(s), all in use", tier.Name, tier.CustomDomains))
			} else {
				s.wsErrorClose(ws, protocol.ErrCodeSubdomainTaken,
					fmt.Sprintf("subdomain %q is already in use", sub))
			}
			return
		}
	} else if resumed == "" {
		// No resume token and no requested subdomain: allocate a random one.
		var sub string
		for i := 0; i < 12; i++ {
			cand := protocol.RandomSubdomain()
			setIdentity(cand, false, expiryForTier)
			aerr := s.reg.AcquireBounded(cand, sess, acct, tier.MaxTunnels, false, 0)
			if aerr == nil {
				sub = cand
				break
			}
			if errors.Is(aerr, ErrAccountQuota) {
				cancel()
				releaseIPSlot()
				s.wsErrorClose(ws, protocol.ErrCodeLimitReached,
					fmt.Sprintf("plan %s allows %d concurrent tunnel(s)", tier.Name, tier.MaxTunnels))
				return
			}
		}
		if sub == "" {
			cancel()
			releaseIPSlot()
			s.wsErrorClose(ws, protocol.ErrCodeTooManyTunnels, "no free subdomains, try again")
			return
		}
	}

	// #366: post-acquire re-check - a concurrent delete (or key reset)
	// between the handshake's Snapshot(token) and the acquire above would
	// leave a tunnel authenticated by a revoked key serving until TTL.
	// Release + close if the token no longer resolves to this account.
	if hello.Token != "" {
		snapNow, still := s.accounts.Snapshot(hello.Token)
		if !still || snapNow.APIKey != acct.APIKey {
			// #389: the subdomain was acquired in the registry but NOT yet
			// claimed into the cluster router (the claim happens below) -
			// releasing the router here is a spurious release on an
			// unclaimed name. Only the registry acquire needs unwinding.
			s.logf("session %s: token revoked mid-handshake, releasing %s", sess.id, sess.sub)
			s.reg.Release(sess.sub, sess)
			cancel()
			releaseIPSlot()
			s.wsErrorClose(ws, protocol.ErrCodeUnauthorized, "token revoked during connect - reconnect with a fresh key")
			return
		}
	}

	// Cluster: announce ownership (resume / custom / random all land here).
	// #236: a claim the cluster cannot see must fail the handshake - the
	// alternative is a tunnel only this node knows about (split-brain URL).
	if s.router != nil && sess.sub != "" {
		if err := s.router.Claim(sess.sub); err != nil {
			s.logf("session %s: cluster claim for %s failed: %v", sess.id, sess.sub, err)
			cancel()
			releaseIPSlot()
			s.reg.Release(sess.sub, sess)
			s.wsErrorClose(ws, protocol.ErrCodeServerShutdown, "cluster routing unavailable, try again")
			return
		}
		sess.claimed.Store(true)
	}

	// #292: a resumed session keeps the hard expiry its original session was
	// granted (carried signed inside the token) - resume never extends TTL.
	// setIdentity applied it before the registry published the session.
	s.metrics.tunnelsTotal.Add(1)

	// Start the session machinery and answer with welcome.
	go sess.writeLoop()
	if err := sess.sendJSON(&protocol.Welcome{
		Type:      protocol.MsgWelcome,
		Proto:     protocol.ProtoVersion,
		Hostname:  sess.hostname,
		Subdomain: sess.sub,
		URL:       sess.url,
		ExpiresAt: expiresUnix(sess.expires),
		Plan:      tier.Name,
		// Signed so the client can reclaim this exact subdomain after a
		// disconnect, including across a server restart.
		ResumeToken: issueResumeToken(sess.sub, resumeOwner(acct, ip), sess.expires, sess.custom, time.Now()),
	}); err != nil {
		sess.Close("welcome failed")
		return
	}
	// #304 A-4: arm the timer whenever an expiry is set - a tier-upgrade
	// resume can carry an expires value even when the new tier's TTL is 0;
	// gating on tier.TTL left such sessions alive past their expiry with no
	// timer.
	s.armTTLTimer(sess)
	go sess.pingLoop()
	nowNano := time.Now().UnixNano()
	sess.lastPong.Store(nowNano)
	sess.lastActivity.Store(nowNano)

	// Session ledger (issue #69): the audit main line. Tier 1 journal line
	// always; Tier 2 PG row when a DSN is configured. Format is stable for
	// grep/structured collection on purpose.
	s.logf("session %s: open ip=%s sub=%s plan=%s account=%s custom=%t",
		sess.id, sess.ip, sess.sub, tier.Name, sess.accountEmail(), sess.custom)
	// #407: off the handshake path entirely - the write runs in its own
	// goroutine (snapshot taken here); failures are counted + sampled inside.
	s.ledger.recordOpenAsync(sess)

	// Telegram: push the tunnel-open event to the admin chat. Resume
	// reconnects walk this same path - the per-subdomain cooldown inside
	// notifyTunnelOpen keeps a flapping tunnel from spamming.
	s.notifyTunnelOpen(sess, tier.Name)
	// Companion app: in-app + APNs push to the account owner (accounts
	// without registered devices are skipped inside, so web-only users
	// cost nothing; the per-subdomain cooldown lives in notify.go).
	if email := sess.accountEmail(); email != "" {
		s.notifyUserAsync(email, "tunnel_open", "Tunnel started", sess.url+" is live", map[string]string{"subdomain": sess.sub, "url": sess.url})
	}

	// Serve until the connection dies.
	sess.readLoop()
}

func expiresUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// armTTLTimer starts the session expiry timer when the session carries an
// expiry (#304 A-4: the gate must be on the expires value itself, not on the
// current tier's TTL - a tier-upgrade resume can hand a TTL-0 session an
// expires value from the previous tier).
func (s *Server) armTTLTimer(sess *Session) {
	if sess.expires.IsZero() {
		return
	}
	// Assign under mu: an already-expired TTL can run the callback
	// immediately, and Close reads the field to stop it.
	sess.mu.Lock()
	sess.ttlTimer = time.AfterFunc(time.Until(sess.expires), func() {
		sess.Close(protocol.ErrCodeTTlExpired)
	})
	sess.mu.Unlock()
}

func (s *Server) wsErrorClose(ws *websocket.Conn, code, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b, _ := json.Marshal(&protocol.ErrorMsg{Type: protocol.MsgError, Code: code, Message: msg})
	_ = ws.Write(ctx, websocket.MessageText, b)
	_ = ws.Close(websocket.StatusPolicyViolation, code)
}

// --- session plumbing ------------------------------------------------------

func (s *Session) enqueue(text bool, data []byte) error {
	select {
	case s.out <- wsOut{text: text, data: data}:
		return nil
	case <-s.closed:
		return errSessionClosed
	}
}

func (s *Session) sendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.enqueue(true, b)
}

func (s *Session) sendData(id uint32, chunk []byte) error {
	return s.enqueue(false, protocol.Frame{Kind: protocol.KindData, StreamID: id, Payload: chunk}.Encode())
}

func (s *Session) sendFin(id uint32) error {
	return s.enqueue(false, protocol.Frame{Kind: protocol.KindFin, StreamID: id}.Encode())
}

func (s *Session) sendRst(id uint32) error {
	return s.enqueue(false, protocol.Frame{Kind: protocol.KindRst, StreamID: id}.Encode())
}

func (s *Session) writeLoop() {
	for {
		select {
		case m := <-s.out:
			// Independent timeout: during shutdown s.ctx is already canceled
			// but queued frames (the bye) still need to be flushed.
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			typ := websocket.MessageBinary
			if m.text {
				typ = websocket.MessageText
			}
			err := s.ws.Write(ctx, typ, m.data)
			cancel()
			if err != nil {
				s.Close("write failed")
				return
			}
		case <-s.closed:
			// Flush anything already queued (e.g. the bye message) then stop.
			// The drain is bounded by a total budget: 256 queued frames against
			// the 2s per-write deadline would otherwise stretch shutdown to
			// ~8.5 minutes, holding the socket and goroutine open (#12).
			deadline := time.Now().Add(5 * time.Second)
		flush:
			for time.Now().Before(deadline) {
				select {
				case m := <-s.out:
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					typ := websocket.MessageBinary
					if m.text {
						typ = websocket.MessageText
					}
					_ = s.ws.Write(ctx, typ, m.data)
					cancel()
				default:
					break flush
				}
			}
			// A bye that could not be queued (full out queue) is written here,
			// after the drain, so the close reason is never lost.
			if v, ok := s.byePending.Load().([]byte); ok {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = s.ws.Write(ctx, websocket.MessageText, v)
				cancel()
			}
			// Graceful close handshake first, then release the reader
			// (canceling earlier would tear the connection down before the bye
			// hits the wire).
			_ = s.ws.Close(websocket.StatusNormalClosure, "bye")
			s.cancel()
			return
		}
	}
}

func (s *Session) pingLoop() {
	ticker := time.NewTicker(s.srv.cfg.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := s.sendJSON(&protocol.Ping{Type: protocol.MsgPing, TS: time.Now().Unix()}); err != nil {
				return
			}
			now := time.Now().UnixNano()
			if now-s.lastPong.Load() > s.srv.cfg.PingTimeout.Nanoseconds() &&
				now-s.lastActivity.Load() > s.srv.cfg.PingTimeout.Nanoseconds() {
				s.Close(protocol.ErrCodePingTimeout)
				return
			}
		case <-s.closed:
			return
		}
	}
}

func (s *Session) readLoop() {
	defer s.Close("read closed")
	for {
		typ, rd, err := s.ws.Reader(s.ctx)
		if err != nil {
			return
		}
		s.lastActivity.Store(time.Now().UnixNano())
		switch typ {
		case websocket.MessageText:
			b, err := io.ReadAll(io.LimitReader(rd, 64*1024))
			if err != nil {
				return
			}
			// Oversize control frames must fail with a reason, not a misleading
			// JSON-decode error from the truncated prefix (#14 F#3): if the
			// limit left bytes unread, the frame was over 64 KiB.
			if extra, rerr := io.ReadAll(io.LimitReader(rd, 1)); rerr == nil && len(extra) > 0 {
				s.srv.logf("session %s: control frame over 64 KiB; closing", s.Subdomain())
				_ = s.ws.Close(websocket.StatusMessageTooBig, "control message too large (limit 64 KiB)")
				return
			}
			// Tolerate client WebSocket libraries that send binary frames
			// with the text opcode: JSON control messages start with '{',
			// stream frames start with a kind byte.
			if len(b) > 0 && b[0] != '{' {
				if f, ferr := protocol.ReadFrame(bytes.NewReader(b)); ferr == nil {
					s.dispatchFrame(f)
					continue
				}
			}
			if err := s.handleControl(b); err != nil {
				return
			}
		case websocket.MessageBinary:
			f, err := protocol.ReadFrame(rd)
			if err != nil {
				return
			}
			s.dispatchFrame(f)
		}
	}
}

func (s *Session) handleControl(b []byte) error {
	msg, err := protocol.DecodeControl(b)
	if err != nil {
		// PROTOCOL.md: unknown control types are ignored (forward
		// compatibility - a newer client probing an extension must not lose
		// its tunnel). Malformed KNOWN types stay fatal below.
		if errors.Is(err, protocol.ErrUnknownControlType) {
			if s.srv != nil {
				s.srv.logf("session %s: ignoring unknown control message: %v", s.id, err)
			}
			return nil
		}
		return err
	}
	switch m := msg.(type) {
	case *protocol.Pong:
		s.lastPong.Store(time.Now().UnixNano())
	case *protocol.Ping:
		_ = s.sendJSON(&protocol.Pong{Type: protocol.MsgPong, TS: m.TS})
	case *protocol.Res:
		s.mu.Lock()
		st := s.streams[m.StreamID]
		s.mu.Unlock()
		if st != nil {
			select {
			case st.resCh <- m:
			default:
			}
		}
	case *protocol.Bye:
		return errSessionClosed
	default:
		// hello/welcome/req/error from a client are ignored
	}
	return nil
}

func (s *Session) dispatchFrame(f protocol.Frame) {
	stall := time.Duration(0)
	if s.srv != nil {
		stall = s.srv.cfg.StreamStallTimeout
	}
	s.routeFrame(f, stall)
}

// routeFrame delivers one stream frame to that stream's pump and reports
// whether it was accepted. stall=0 keeps the unbounded handoff (tests and
// embedders building a Session without a Server).
//
// With a positive stall the handoff is bounded: the pump drains st.frames into
// the response pipe on its own goroutine, so a full queue means the external
// consumer has stopped reading. Blocking here would freeze the shared read
// loop - and with it ping/pong handling for every other stream - until the
// session dies at PingTimeout (issue #8). Instead the stuck stream alone is
// reset and the reader keeps serving the rest of the tunnel.
func (s *Session) routeFrame(f protocol.Frame, stall time.Duration) bool {
	s.mu.Lock()
	st := s.streams[f.StreamID]
	s.mu.Unlock()
	if st == nil {
		return false // unknown or already finished stream: drop
	}
	if stall <= 0 {
		select {
		case st.frames <- f:
			return true
		case <-st.done:
			return false
		}
	}
	timer := time.NewTimer(stall)
	defer timer.Stop()
	select {
	case st.frames <- f:
		return true
	case <-st.done:
		return false
	case <-timer.C:
		if s.srv != nil {
			s.srv.logf("session %s: stream %d stalled for %s with no consumer progress, resetting it", s.id, st.id, stall)
		}
		if s.out != nil {
			// Best-effort RST: never block the reader here. enqueue() waits on
			// a full out channel, which would reintroduce the very head-of-line
			// stall this path exists to break. Dropping the frame is fine - the
			// stream is aborted locally either way.
			select {
			case s.out <- wsOut{data: protocol.Frame{Kind: protocol.KindRst, StreamID: st.id}.Encode()}:
			default:
			}
		}
		st.abort()
		return false
	}
}

// Close terminates the session: flush streams, free the subdomain.
func (s *Session) Close(reason string) {
	s.closeOnce.Do(func() {
		s.closeMsg.Store(reason)
		// Cluster: release the subdomain so peers stop forwarding to us.
		// #220: Release does blocking per-peer mesh sends; run it off the
		// close path so a flapping mesh cannot hold this Once (and the four
		// goroutines waiting on it) hostage. Its result was already
		// best-effort everywhere.
		// #396: only CLAIMED sessions release - a kick that lands between
		// registry acquire and the router claim must not broadcast a mesh
		// release for a name nobody owns here; a peer receiving it would
		// delete its own owner mapping for that subdomain (self-heals via
		// 10s rebroadcast, but still). Mirrors the #389 recheck gate.
		if s.srv != nil && s.srv.router != nil && s.sub != "" && s.claimed.Load() {
			go s.srv.router.Release(s.sub)
		}
		// Cluster: drop the anonymous per-IP slot this session owns, back to
		// the counter that granted it (#232), with a bounded deadline so a
		// stalled backend cannot park the close (#220).
		if s.ipCounter != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := s.ipCounter.Decr(ctx, "ip:"+s.ip); err != nil {
				s.srv.logf("session %s: per-IP slot release failed: %v", s.id, err)
			}
			cancel()
		}
		s.mu.Lock()
		ttl := s.ttlTimer
		s.mu.Unlock()
		if ttl != nil {
			ttl.Stop()
		}
		// Hand the bye to the writer BEFORE closing the signal so it is flushed
		// ahead of the close frame. It is never dropped: when the outbound queue
		// is full (a writer still busy on a slow socket) it is parked in
		// byePending for the writer's drain path instead, so the peer always
		// learns the close reason (#12 review).
		b, _ := json.Marshal(&protocol.Bye{Type: protocol.MsgBye, Reason: reason})
		select {
		case s.out <- wsOut{text: true, data: b}:
		default:
			s.byePending.Store(b)
		}
		close(s.closed)
		// NOTE: s.cancel() is deferred to the write loop (after the bye is
		// flushed and the close handshake done) so a canceled reader cannot
		// race the final writes.
		s.mu.Lock()
		streams := make([]*Stream, 0, len(s.streams))
		for _, st := range s.streams {
			streams = append(streams, st)
		}
		s.streams = make(map[uint32]*Stream)
		s.mu.Unlock()

		// Session ledger (issue #69): the paired close line - duration,
		// reason, stream count - and the PG row update. Best effort: an audit
		// sink never blocks the close path.
		s.srv.logf("session %s: close ip=%s sub=%s dur=%s reason=%s streams=%d",
			s.id, s.ip, s.sub, time.Since(s.started).Round(time.Second), reason, len(streams))
		// #407: off the close path - the subdomain slot below is released
		// without waiting on PG; failures are counted + sampled inside.
		s.srv.ledger.recordCloseAsync(s, reason, len(streams))
		// Companion app (usage.go): keep the final counters for the
		// account's stats and notify its devices. Anonymous tunnels have
		// no owner and skip this entirely.
		if s.srv != nil {
			if email := s.accountEmail(); email != "" {
				s.srv.usage.record(email, s.usageSnapshot(time.Now(), reason))
				s.srv.notifyUserAsync(email, "tunnel_closed", "Tunnel closed", s.sub+" stopped ("+reason+")", map[string]string{"subdomain": s.sub, "url": s.url})
			}
		}
		for _, st := range streams {
			st.abort()
		}
		// The write loop drains the queued bye and then closes the socket,
		// guaranteeing the bye is sent before the close frame.
		s.srv.reg.Release(s.sub, s)
	})
}

// CloseReason returns why the session ended ("" while running).
func (s *Session) CloseReason() string {
	if v, ok := s.closeMsg.Load().(string); ok {
		return v
	}
	return ""
}

// --- streams ---------------------------------------------------------------

// OpenStream registers a new server-initiated stream, or nil if the session is
// closing or over its stream limit.
func (s *Session) OpenStream() *Stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closed:
		return nil
	default:
	}
	if len(s.streams) >= s.srv.cfg.MaxStreamsPerTunnel {
		return nil
	}
	// IDs are odd and monotonic. On wraparound (2^31 streams on one very
	// long-lived session) skip IDs still in use: overwriting a live stream
	// would cross-talk its frames and leak its pump (#11). At most
	// len(s.streams) probes can collide.
	id := s.nextID
	if id == 0 {
		id = 1 // server-side IDs are odd; a zero-valued counter still starts correctly
	}
	for probe := 0; probe <= len(s.streams); probe++ {
		if _, busy := s.streams[id]; !busy {
			break
		}
		id += 2 // server-side IDs are odd
	}
	if _, busy := s.streams[id]; busy {
		return nil // no free ID in the probe window: refuse rather than overwrite
	}
	s.nextID = id + 2
	ctx, cancel := context.WithCancel(s.ctx)
	pr, pw := io.Pipe()
	st := &Stream{
		id:     id,
		sess:   s,
		ctx:    ctx,
		cancel: cancel,
		resCh:  make(chan *protocol.Res, 1),
		frames: make(chan protocol.Frame, 16),
		bodyPr: pr,
		bodyPw: pw,
		done:   make(chan struct{}),
	}
	s.streams[id] = st
	go st.pump()
	return st
}

func (s *Session) removeStream(id uint32) {
	s.mu.Lock()
	delete(s.streams, id)
	s.mu.Unlock()
}

func (st *Stream) finished() bool {
	select {
	case <-st.done:
		return true
	default:
		return false
	}
}

// finish marks the stream complete and removes it from the session. It does
// NOT cancel the stream context, so a response body already fully buffered
// still flushes to the external client.
func (st *Stream) finish() {
	st.doneOnce.Do(func() {
		close(st.done)
		st.sess.removeStream(st.id)
		// #188: finish() can run while a body reader is still parked in
		// bodyPr.Read (HEAD responses finish at header time) or a pump is
		// blocked in bodyPw.Write. Closing the pipe wakes both with EOF
		// instead of leaving them parked forever on a removed stream.
		_ = st.bodyPw.CloseWithError(io.EOF)
	})
}

// abort finishes the stream and cancels its context, stopping any pending
// body transfer.
func (st *Stream) abort() {
	st.finish()
	st.cancel()
	_ = st.bodyPw.CloseWithError(errStreamReset)
}

// pump moves response frames from the session dispatcher into the response
// body pipe (with backpressure), on a per-stream goroutine so a slow external
// consumer cannot stall the shared WebSocket reader.
func (st *Stream) pump() {
	for {
		select {
		case f := <-st.frames:
			switch f.Kind {
			case protocol.KindData:
				if _, err := st.bodyPw.Write(f.Payload); err != nil {
					// External side went away.
					_ = st.sess.sendRst(st.id)
					st.finish()
					return
				}
			case protocol.KindFin:
				_ = st.bodyPw.CloseWithError(io.EOF)
				st.finish()
				return
			case protocol.KindRst:
				_ = st.bodyPw.CloseWithError(errStreamReset)
				st.finish()
				return
			}
		case <-st.done:
			return
		}
	}
}

// waitRes blocks for the client's response headers.
func (st *Stream) waitRes(timeout time.Duration) (*protocol.Res, error) {
	select {
	case res := <-st.resCh:
		return res, nil
	case <-st.done:
		return nil, errStreamReset
	case <-time.After(timeout):
		return nil, errors.New("etunnel: header wait timeout")
	}
}
