package server

// Live test against a real Postgres; skipped when ET_PG_TEST_DSN is unset.
// The DSN must point at a throwaway database (the account live tests drop
// their own table).

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestPGPaymentEventsClaimMarkRelease(t *testing.T) {
	dsn := os.Getenv("ET_PG_TEST_DSN")
	if dsn == "" {
		t.Skip("ET_PG_TEST_DSN not set")
	}
	store, err := newPgAccountStore(dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	ctx := context.Background()
	id := "test:event-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		store.pool.Exec(ctx, `DELETE FROM payment_events WHERE id = $1`, id)
		store.Close()
	})

	pe, err := newPGPaymentEvents(ctx, store.pool)
	if err != nil {
		t.Fatalf("schema: %v", err)
	}

	if done, claimed, err := pe.Claim(ctx, id); err != nil || done || !claimed {
		t.Fatalf("first claim: done=%v claimed=%v err=%v", done, claimed, err)
	}
	if done, claimed, err := pe.Claim(ctx, id); err != nil || !done || claimed {
		t.Fatalf("duplicate claim: done=%v claimed=%v err=%v", done, claimed, err)
	}
	if err := pe.Release(ctx, id); err != nil {
		t.Fatalf("release: %v", err)
	}
	if done, claimed, err := pe.Claim(ctx, id); err != nil || done || !claimed {
		t.Fatalf("claim after release: done=%v claimed=%v err=%v", done, claimed, err)
	}
	if err := pe.Mark(ctx, id); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if done, claimed, err := pe.Claim(ctx, id); err != nil || !done || claimed {
		t.Fatalf("claim after mark: done=%v claimed=%v err=%v", done, claimed, err)
	}
}
