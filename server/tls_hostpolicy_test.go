package server

import (
	"context"
	"testing"
)

// On-demand TLS must not issue for arbitrary SNI labels: only the base domain,
// live tunnels (anonymous random names) and account-registered names qualify.
func TestHostPolicyOnlyServesKnownNames(t *testing.T) {
	store, err := NewAccountStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create("owner@x.com", "free"); err != nil {
		t.Fatal(err)
	}
	if !store.TryClaimDomain("owner@x.com", "owned", nil) {
		t.Fatal("claim failed")
	}
	s := &Server{cfg: Config{Domain: "t.test"}, reg: newRegistry(), accounts: store}

	ctx := context.Background()
	if err := s.hostPolicy(ctx, "t.test"); err != nil {
		t.Fatalf("base domain rejected: %v", err)
	}
	if err := s.hostPolicy(ctx, "owned.t.test"); err != nil {
		t.Fatalf("registered name rejected: %v", err)
	}
	if err := s.hostPolicy(ctx, "random-name.t.test"); err == nil {
		t.Fatal("arbitrary name accepted: autocert would request a certificate for it")
	}

	// A live anonymous tunnel is legitimate even though no account owns it.
	live := &Session{closed: make(chan struct{})}
	if err := s.reg.Acquire("live-one", live); err != nil {
		t.Fatal(err)
	}
	if err := s.hostPolicy(ctx, "live-one.t.test"); err != nil {
		t.Fatalf("live tunnel rejected: %v", err)
	}

	// Multiple labels and invalid labels stay rejected.
	for _, h := range []string{"a.b.t.test", "-bad.t.test", "UPPER.t.test"} {
		if err := s.hostPolicy(ctx, h); err == nil {
			t.Fatalf("%q accepted", h)
		}
	}
}
