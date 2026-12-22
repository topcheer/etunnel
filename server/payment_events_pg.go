package server

// Durable payment-event dedupe. The in-memory claim is enough for one process,
// but a restart (or a second node behind the LB) forgets it: a replayed signed
// webhook could activate or roll back twice. With ETUNNEL_PG_DSN the claim,
// mark and release go to a small table in the same Postgres the accounts use,
// so the decision is atomic cluster-wide and survives restarts.

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PaymentEventStore is the cross-process event claim used by the billing
// webhooks. Claim atomically takes processing ownership; Mark records success
// for the retention window; Release returns an in-flight claim after a
// failure so the provider's retry can apply it.
type PaymentEventStore interface {
	Claim(ctx context.Context, id string) (done, claimed bool, err error)
	Mark(ctx context.Context, id string) error
	Release(ctx context.Context, id string) error
}

type pgPaymentEvents struct {
	pool *pgxpool.Pool
}

const paymentEventsSchema = `
CREATE TABLE IF NOT EXISTS payment_events (
	id         TEXT PRIMARY KEY,
	state      TEXT NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL
)`

// newPGPaymentEvents creates the table on the account store's pool (no extra
// connections) and drops rows whose retention window has passed.
func newPGPaymentEvents(ctx context.Context, pool *pgxpool.Pool) (*pgPaymentEvents, error) {
	if _, err := pool.Exec(ctx, paymentEventsSchema); err != nil {
		return nil, err
	}
	_, _ = pool.Exec(ctx, `DELETE FROM payment_events WHERE expires_at < now()`)
	return &pgPaymentEvents{pool: pool}, nil
}

// Claim takes the event for processing. An in-flight claim older than 10
// minutes is treated as abandoned (the process died mid-apply) and can be
// retried; a done event is never reprocessed.
func (p *pgPaymentEvents) Claim(ctx context.Context, id string) (done, claimed bool, err error) {
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO payment_events (id, state, expires_at)
		VALUES ($1, 'inflight', now() + interval '10 minutes')
		ON CONFLICT (id) DO UPDATE
		  SET state = 'inflight', expires_at = now() + interval '10 minutes'
		  WHERE payment_events.state = 'inflight' AND payment_events.expires_at < now()`, id)
	if err != nil {
		return false, false, err
	}
	if tag.RowsAffected() == 1 {
		return false, true, nil
	}
	return true, false, nil
}

func (p *pgPaymentEvents) Mark(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO payment_events (id, state, expires_at)
		VALUES ($1, 'done', now() + interval '7 days')
		ON CONFLICT (id) DO UPDATE
		  SET state = 'done', expires_at = excluded.expires_at`, id)
	return err
}

func (p *pgPaymentEvents) Release(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM payment_events WHERE id = $1 AND state = 'inflight'`, id)
	return err
}

// reapLoop removes expired done rows once an hour; the table stays tiny.
func (p *pgPaymentEvents) reapLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = p.pool.Exec(rctx, `DELETE FROM payment_events WHERE expires_at < now()`)
			cancel()
		}
	}
}
