package etunnel

// Edge liveness: ping/pong only proves the control socket is alive. The public
// hostname can stop routing while the socket stays up - the edge peer lost the
// session, a load balancer landed elsewhere, or a middlebox rewrote Host on the
// way in. The SDK therefore probes its own URL periodically and makes the
// result observable (EdgeState, OnLog), closing the tunnel only when the edge
// itself says it no longer knows the hostname (a reconnect re-lands it).
//
// Wire contract: PROTOCOL.md "3a. Edge liveness probe".

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// EdgeHealthPath is the probe path answered by the edge itself. It mirrors
// server.EdgeHealthPath as a literal: the SDK must not import the server.
const EdgeHealthPath = "/.well-known/etunnel-health"

// edgeHeader marks a genuine edge answer (200 or 404). Anything without it - a
// captive portal, a transparent proxy's error page - is "unreachable", not
// "tunnel unknown".
const edgeHeader = "X-Etunnel-Edge"

// Edge probe defaults.
const (
	// DefaultEdgeProbeInterval is how often a tunnel verifies its public
	// hostname (Options.EdgeProbeInterval, 0 = this).
	DefaultEdgeProbeInterval = 60 * time.Second
	// EdgeProbeTimeout bounds one probe request.
	EdgeProbeTimeout = 10 * time.Second
	// edgeProbeFirstDelay caps the wait before the very first probe, so a
	// short interval in tests is not stretched by the production delay.
	edgeProbeFirstDelay = 3 * time.Second
)

// edgeLostThreshold is how many consecutive "tunnel unknown" answers from the
// edge close the tunnel. Two tolerates one in-flight cluster hand-off.
// Package-level so tests can shorten the window.
var edgeLostThreshold = 2

// edgeProbeFailLogEvery bounds how often a persistently unreachable edge is
// reported after the first transition line.
var edgeProbeFailLogEvery = 5 * time.Minute

// EdgeState is what the last edge probe established about the public hostname.
type EdgeState int32

const (
	// EdgeUnknown: no probe has completed yet (fresh tunnel, or probes disabled).
	EdgeUnknown EdgeState = iota
	// EdgeOK: the edge answered for this tunnel's hostname.
	EdgeOK
	// EdgeUnreachable: the probe did not reach an etunnel edge from this host
	// (offline, DNS, captive portal, proxy). Visitors may still be fine - the
	// tunnel stays up.
	EdgeUnreachable
)

// String implements fmt.Stringer.
func (s EdgeState) String() string {
	switch s {
	case EdgeOK:
		return "ok"
	case EdgeUnreachable:
		return "unreachable"
	default:
		return "unknown"
	}
}

// EdgeState returns the result of the most recent edge probe.
func (t *Tunnel) EdgeState() EdgeState { return EdgeState(t.edgeState.Load()) }

// EdgeState proxies to the current tunnel (EdgeUnknown while reconnecting).
func (r *ReconnectingTunnel) EdgeState() EdgeState {
	if cur := r.Tunnel(); cur != nil {
		return cur.EdgeState()
	}
	return EdgeUnknown
}

// edgeProbeURL resolves the probe target: Options.EdgeProbeURL when set,
// otherwise the public URL the server handed out.
func (t *Tunnel) edgeProbeURL() string {
	if base, _ := t.edgeProbeBase.Load().(string); base != "" {
		return base + EdgeHealthPath
	}
	return t.url + EdgeHealthPath
}

// edgeProbeLoop runs until the tunnel closes.
func (t *Tunnel) edgeProbeLoop(interval time.Duration) {
	delay := interval
	if delay > edgeProbeFirstDelay {
		delay = edgeProbeFirstDelay
	}
	lost := 0
	var lastFailLog time.Time
	for {
		select {
		case <-t.closed:
			return
		case <-time.After(delay):
		}
		delay = interval
		state, tunnelLost, err := t.probeEdge()
		if tunnelLost {
			lost++
		} else {
			lost = 0
		}
		if prev := t.EdgeState(); state != prev {
			t.edgeState.Store(int32(state))
			switch state {
			case EdgeOK:
				t.logf("edge reachable: %s routes to this tunnel", t.hostname)
			case EdgeUnreachable:
				t.logf("edge unreachable: %v (the public URL may not work from this host; tunnel kept)", err)
				lastFailLog = time.Now()
			}
		} else if state == EdgeUnreachable && time.Since(lastFailLog) >= edgeProbeFailLogEvery {
			t.logf("edge still unreachable: %v", err)
			lastFailLog = time.Now()
		}
		if lost >= edgeLostThreshold {
			t.logf("edge does not know this tunnel (%d consecutive probes): closing so a reconnect re-lands it", lost)
			t.Close("edge lost tunnel")
			return
		}
	}
}

// probeEdge performs one probe and classifies the answer. tunnelLost is true
// only for a marked 404 from the edge; every other failure is unreachable.
func (t *Tunnel) probeEdge() (state EdgeState, tunnelLost bool, err error) {
	state = EdgeUnreachable
	ctx, cancel := context.WithTimeout(t.ctx, EdgeProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.edgeProbeURL(), nil)
	if err != nil {
		return state, false, fmt.Errorf("etunnel: edge probe: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-store")
	req.Header.Set("User-Agent", "etunnel-edge-probe/"+Version)
	if override, _ := t.edgeProbeBase.Load().(string); override != "" {
		// Dial the override, but ask for the tunnel's own hostname: the edge
		// routes (and vouches) by Host, not by IP.
		req.Host = t.hostname
	}
	resp, err := t.edgeClient.Do(req)
	if err != nil {
		return state, false, fmt.Errorf("etunnel: edge probe: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.Header.Get(edgeHeader) == "" {
		return state, false, fmt.Errorf("etunnel: edge probe: %s answered %d without %s (not an etunnel edge)", t.hostname, resp.StatusCode, edgeHeader)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return EdgeOK, false, nil
	case http.StatusNotFound:
		return EdgeUnknown, true, fmt.Errorf("etunnel: edge probe: %s: edge reports no tunnel for this hostname", t.hostname)
	default:
		return state, false, fmt.Errorf("etunnel: edge probe: %s: unexpected status %d", t.hostname, resp.StatusCode)
	}
}
