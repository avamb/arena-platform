package allpaylinkcancel

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore is the production Store. It writes payment_link_cancellations only.
type PGStore struct{ pool *pgxpool.Pool }

// NewPGStore returns the store.
func NewPGStore(pool *pgxpool.Pool) *PGStore { return &PGStore{pool: pool} }

// overSQL is the condition on payment_intents pi: an unpaid AllPay link whose
// order is over.
//
//   - No order that is paid, refunded, waiting for payment or held for an
//     operator (manual_review) stands behind the checkout.
//   - The checkout is abandoned or expired; one left open counts only when
//     both its order and its hold have ended. An abandoned checkout may have a
//     live hold: the buyer went back to the seat map with the seats kept.
//   - A payment without a checkout belongs to a shop order, and that order is
//     cancelled or expired and was never paid.
//   - A page whose address arena does not know may still be being created: it
//     waits until no request can be running any more.
//   - Never an attempt of a shop subscription: its own sweep closes it.
//
// Literals, not parameters, so that the partial index is used.
const overSQL = `pi.provider = 'allpay'
	AND pi.state IN ('created', 'requires_action', 'processing')
	AND pi.provider_payment_id IS NOT NULL
	AND (pi.hosted_checkout_url IS NOT NULL OR pi.created_at < now() - interval '2 minutes')
	AND NOT EXISTS (SELECT 1 FROM shop_subscription_charges c WHERE c.payment_intent_id = pi.id)
	AND (EXISTS (
		SELECT 1 FROM checkout_sessions cs JOIN reservations r ON r.id = cs.reservation_id
		WHERE cs.id = pi.checkout_session_id
		  AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.checkout_session_id = cs.id
		                  AND o.status NOT IN ('cancelled', 'expired', 'abandoned'))
		  AND (cs.state IN ('abandoned', 'expired')
		       OR (cs.state IN ('created', 'pricing_confirmed', 'payment_started')
		           AND r.state IN ('cancelled', 'expired')
		           AND EXISTS (SELECT 1 FROM orders o WHERE o.checkout_session_id = cs.id))))
	OR (pi.checkout_session_id IS NULL AND EXISTS (
		SELECT 1 FROM shop_orders s WHERE s.payment_intent_id = pi.id
		  AND s.status IN ('cancelled', 'expired') AND s.paid_at IS NULL)))`

// Due implements Store: links of the last 7 days never asked about (the worker
// may have been down), pending ones whose time has come, and links of the last
// 7 days an earlier version of the job left as final although their payment is
// still open: already_paid, given up after two hours, or a page AllPay did not
// know. The longest waiting one of every
// organization goes first, then the second of each, so a long queue of one
// organization never fills a pass.
func (s *PGStore) Due(ctx context.Context, limit, perOrg int) ([]Link, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, provider_payment_id, checkout_session_id IS NULL, hosted_checkout_url IS NOT NULL, attempts FROM (
			SELECT l.*, row_number() OVER (PARTITION BY org_id ORDER BY due_at, id) AS turn FROM (
				SELECT pi.id, pi.org_id, pi.provider_payment_id, pi.checkout_session_id, pi.hosted_checkout_url, 0 AS attempts, pi.created_at AS due_at
				FROM payment_intents pi
				WHERE pi.created_at > now() - interval '7 days'
				  AND NOT EXISTS (SELECT 1 FROM payment_link_cancellations k WHERE k.payment_intent_id = pi.id)
				  AND `+overSQL+`
				UNION ALL
				SELECT pi.id, pi.org_id, pi.provider_payment_id, pi.checkout_session_id, pi.hosted_checkout_url, k.attempts, k.next_attempt_at
				FROM payment_link_cancellations k JOIN payment_intents pi ON pi.id = k.payment_intent_id
				WHERE k.outcome = 'pending' AND k.next_attempt_at <= now()
				  AND `+overSQL+`
				UNION ALL
				SELECT pi.id, pi.org_id, pi.provider_payment_id, pi.checkout_session_id, pi.hosted_checkout_url, k.attempts, k.updated_at
				FROM payment_link_cancellations k JOIN payment_intents pi ON pi.id = k.payment_intent_id
				WHERE pi.created_at > now() - interval '7 days' AND k.attempts < $3
				  AND (k.outcome IN ('already_paid', 'gave_up') OR (k.outcome = 'not_found' AND pi.hosted_checkout_url IS NOT NULL))
				  AND `+overSQL+`
			) l
		) q WHERE turn <= $2 ORDER BY turn, due_at, id LIMIT $1`, limit, perOrg, MaxAttempts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Link, error) {
		var l Link
		err := row.Scan(&l.PaymentID, &l.OrgID, &l.OrderRef, &l.ShopOnly, &l.PageKnown, &l.Attempts)
		return l, err
	})
}

// StillOver implements Store.
func (s *PGStore) StillOver(ctx context.Context, paymentID uuid.UUID) (bool, error) {
	var over bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents pi WHERE pi.id = $1 AND `+overSQL+`)`,
		paymentID).Scan(&over)
	return over, err
}

// Record implements Store.
func (s *PGStore) Record(ctx context.Context, paymentID uuid.UUID, r Result) error {
	var next *time.Time
	if r.Outcome == OutcomePending {
		next = &r.NextAt
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO payment_link_cancellations AS k (payment_intent_id, outcome, next_attempt_at, last_error)
		VALUES ($1, $2, $3, NULLIF($4, ''))
		ON CONFLICT (payment_intent_id) DO UPDATE SET outcome = EXCLUDED.outcome, attempts = k.attempts + 1,
			next_attempt_at = EXCLUDED.next_attempt_at, last_error = EXCLUDED.last_error, updated_at = now()
		WHERE k.outcome NOT IN ('cancelled', 'already_cancelled')`, paymentID, r.Outcome, next, r.LastError)
	if err != nil {
		return fmt.Errorf("allpaylinkcancel: store the outcome: %w", err)
	}
	return nil
}

// PGScheduler queues passes in worker_jobs.
type PGScheduler struct{ pool *pgxpool.Pool }

// NewPGScheduler returns the scheduler.
func NewPGScheduler(pool *pgxpool.Pool) *PGScheduler { return &PGScheduler{pool: pool} }

// ScheduleNext inserts the next pass unless one is already pending, so a
// re-run pass never grows a second chain.
func (s *PGScheduler) ScheduleNext(ctx context.Context, at time.Time) error {
	return enqueue(ctx, s.pool, at, []string{"pending"})
}

// ScheduleInitialJob seeds the first pass at start-up unless one is pending or
// running.
func ScheduleInitialJob(ctx context.Context, pool *pgxpool.Pool) error {
	return enqueue(ctx, pool, time.Now(), []string{"pending", "claimed"})
}

// enqueue inserts one pass unless a job in one of the statuses exists. The
// advisory lock makes check and insert one step for two workers starting at
// the same time.
func enqueue(ctx context.Context, pool *pgxpool.Pool, at time.Time, unless []string) error {
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, JobType); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
			SELECT $1::text, '{}', 3, 'pending', $2::timestamptz
			WHERE NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1::text AND status = ANY($3::text[]))`,
			JobType, at, unless)
		return err
	})
	if err != nil {
		return fmt.Errorf("allpaylinkcancel: enqueue a pass: %w", err)
	}
	return nil
}
