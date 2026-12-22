package server

// Duplicate webhook deliveries used to race: both observed "not seen" and both
// ran activate(). beginPaymentEvent claims an id atomically; abort releases it
// so a provider retry can still apply after a failure (#198).

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestPaymentEventClaimIsAtomic(t *testing.T) {
	resetPaymentEventDedup()
	const id = "test:claim-1"

	if done, claimed := beginPaymentEvent(id); done || !claimed {
		t.Fatalf("first claim: done=%v claimed=%v", done, claimed)
	}
	if done, claimed := beginPaymentEvent(id); !done || claimed {
		t.Fatalf("second claim while in flight: done=%v claimed=%v", done, claimed)
	}

	// A failed apply releases the claim; the provider's retry must run.
	abortPaymentEvent(id)
	if done, claimed := beginPaymentEvent(id); done || !claimed {
		t.Fatalf("claim after abort: done=%v claimed=%v", done, claimed)
	}
	markPaymentEvent(id)
	if done, claimed := beginPaymentEvent(id); !done || claimed {
		t.Fatalf("claim after mark: done=%v claimed=%v", done, claimed)
	}
}

func TestPaymentEventClaimConcurrent(t *testing.T) {
	resetPaymentEventDedup()
	const id = "test:claim-concurrent"
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if done, ok := beginPaymentEvent(id); !done && ok {
				claimed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := claimed.Load(); got != 1 {
		t.Fatalf("%d goroutines claimed one event, want exactly 1", got)
	}
	// Leave no in-flight state behind for the next test.
	abortPaymentEvent(id)
}
