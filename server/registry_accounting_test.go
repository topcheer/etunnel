package server

// Regression: AcquireBounded released a dead holder's account counters before
// its quota check. A failed acquire (the account genuinely at its limit) then
// returned with the dead entry still mapped and the counter already lowered,
// so every retry decremented again and could drive the account past
// MaxTunnels. The release now happens only on commit.

import (
	"errors"
	"testing"
)

func deadSession(acct *Account) *Session {
	s := &Session{closed: make(chan struct{}), account: acct}
	close(s.closed)
	return s
}

func liveSession(acct *Account) *Session {
	return &Session{closed: make(chan struct{}), account: acct}
}

func TestRegistryFailedReplaceDoesNotLeakCounters(t *testing.T) {
	r := newRegistry()
	a := &Account{APIKey: "ka", Email: "a@x"}

	// One live tunnel ("live") plus a dead session still mapped under "dead":
	// the account is at MaxTunnels=1 (its live tunnel), and replacing the dead
	// name would make two.
	dead := deadSession(a)
	r.subs["dead"] = dead
	r.subs["live"] = liveSession(a)
	r.acctAll["ka"] = 2

	for i := 0; i < 3; i++ {
		err := r.AcquireBounded("dead", &Session{closed: make(chan struct{})}, a, 1, false, 0)
		if !errors.Is(err, ErrAccountQuota) {
			t.Fatalf("attempt %d: want ErrAccountQuota, got %v", i, err)
		}
		if got := r.acctAll["ka"]; got != 2 {
			t.Fatalf("attempt %d: failed acquire changed the counter to %d, want 2", i, got)
		}
		if _, ok := r.subs["dead"]; !ok {
			t.Fatalf("attempt %d: dead entry disappeared on a failed acquire", i)
		}
	}
}

func TestRegistryReplaceOfDeadHolderFreesExactlyOneSlot(t *testing.T) {
	r := newRegistry()
	a := &Account{APIKey: "ka", Email: "a@x"}
	b := &Account{APIKey: "kb", Email: "b@x"}

	dead := deadSession(a)
	r.subs["dead"] = dead
	r.acctAll["ka"] = 1

	// Same account: the dead holder's slot is reused, the count stays 1.
	next := &Session{closed: make(chan struct{})}
	if err := r.AcquireBounded("dead", next, a, 1, false, 0); err != nil {
		t.Fatalf("same-account replace rejected: %v", err)
	}
	if got := r.acctAll["ka"]; got != 1 {
		t.Fatalf("same-account replace counter = %d, want 1", got)
	}

	// Another account takes the still-dead name: A's count goes to zero and
	// B's becomes one.
	dead2 := deadSession(a)
	r.subs["dead2"] = dead2
	r.acctAll["ka"] = 1
	newcomer := &Session{closed: make(chan struct{}), account: b}
	if err := r.AcquireBounded("dead2", newcomer, b, 1, false, 0); err != nil {
		t.Fatalf("cross-account replace rejected: %v", err)
	}
	if got := r.acctAll["ka"]; got != 0 {
		t.Fatalf("old holder counter = %d, want 0", got)
	}
	if got := r.acctAll["kb"]; got != 1 {
		t.Fatalf("new holder counter = %d, want 1", got)
	}

	r.Release("dead2", newcomer)
	if got := r.acctAll["kb"]; got != 0 {
		t.Fatalf("release left new holder counter at %d", got)
	}
}
