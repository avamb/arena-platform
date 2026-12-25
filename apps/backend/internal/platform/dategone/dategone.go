// Package dategone is the ONE rule for a payment that arrives after its date
// or its whole event was cancelled, or after its event or date was deleted (owner decision
// 2026-12-25):
//
//   - the payment is recorded as received: the order is paid;
//   - no ticket is issued and none is sent;
//   - arena returns nothing by itself, the organizer decides on the refund.
//
// The payment webhook applies it (hcheckout/date_gone.go) under the lock of
// the sessions row, which every cancellation (of a date or of the event) and
// deletion takes too, so a
// payment and a cancellation that run together end in exactly one of two
// states: the order is paid before the cancellation and the cancellation sees
// it, or the payment sees the cancellation. Ticket issuance asks again
// (htickets/issue_date_gone.go) as the last line of defence.
package dategone

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// VoidReason is the reason in the audit row that says no ticket will ever be
// issued for the order (refunds.AuditIssuanceVoided).
const VoidReason = "date_cancelled"

// PaidBeforeKey marks the order's 'paid' event of a payment that was made
// before the cancellation although its notice came after it.
const PaidBeforeKey = "paid_before_cancellation"

// State says whether a date still takes place.
type State struct {
	// Gone: the date or its event is cancelled or deleted. An event archived
	// after its cancellation still counts, one that was only archived does not.
	Gone bool
	// ChangeID is the journaled cancellation or deletion of the date
	// (session_changes), which has a letter to the buyers; uuid.Nil without one.
	// An event cancelled as a whole writes no journal row and no letter.
	ChangeID uuid.UUID
	// At is the EARLIEST known cancellation: of the date (ChangeID) or of the
	// event (events.cancelled_at). Zero when nobody can say when: the event was
	// only deleted, or it was cancelled before the column or the journal
	// existed, or by an older image.
	At time.Time
}

// PaidBefore reports whether a payment the provider dates paidAt was made
// before the cancellation. An unknown time of the payment is the time of its
// processing, which is never before; with an unknown time of the cancellation
// no payment is before it.
func (s State) PaidBefore(paidAt *time.Time) bool {
	return !s.At.IsZero() && paidAt != nil && paidAt.Before(s.At)
}

// LoadLocked locks the sessions row and then reads the state. The lock is the
// one a cancellation, an event deletion and every hold take first. The caller
// holds the checkout, the reservation and the order. The state is read by a
// second statement: a deletion of the event changes no session row, so the
// statement that waited for the lock would still see the event as it was.
func LoadLocked(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) (State, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 FOR NO KEY UPDATE`, sessionID); err != nil {
		return State{}, fmt.Errorf("dategone: lock the date: %w", err)
	}
	return Load(ctx, tx, sessionID)
}

// Load reads the state without a lock.
func Load(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sessionID uuid.UUID) (State, error) {
	var (
		dateGone, eventGone bool
		change              *uuid.UUID
		at, eventAt         *time.Time
	)
	if err := db.QueryRow(ctx, `
		SELECT s.status = 'cancelled' OR s.deleted_at IS NOT NULL, e.deleted_at IS NOT NULL OR e.status = 'cancelled' OR (e.status = 'archived' AND e.cancelled_at IS NOT NULL),
		       c.id, c.created_at, CASE WHEN e.status IN ('cancelled', 'archived') THEN e.cancelled_at END
		  FROM sessions s
		  JOIN events e ON e.id = s.event_id
		  LEFT JOIN LATERAL (
		        SELECT id, created_at FROM session_changes
		         WHERE session_id = s.id AND 'cancelled' = ANY (kinds)
		         ORDER BY created_at DESC, id DESC LIMIT 1) c ON true
		 WHERE s.id = $1`, sessionID).Scan(&dateGone, &eventGone, &change, &at, &eventAt); err != nil {
		return State{}, fmt.Errorf("dategone: read the date: %w", err)
	}
	st := State{Gone: dateGone || eventGone}
	if dateGone && change != nil && at != nil {
		st.ChangeID, st.At = *change, *at
	}
	if eventAt != nil && (st.At.IsZero() || eventAt.Before(st.At)) {
		st.At = *eventAt
	}
	return st, nil
}

// Payment is the payment RecordTx writes down.
type Payment struct {
	ID         uuid.UUID
	OrgID      uuid.UUID
	CheckoutID uuid.UUID
	OrderID    uuid.UUID
	Amount     int64
	Currency   string
}

// RecordTx writes the late_payments row and queues the buyer's letter and the
// organizer's notice, all once per payment. A payment that was parked for a
// person before keeps its row, which moves to this case.
func RecordTx(ctx context.Context, tx pgx.Tx, p Payment) error {
	tag, err := tx.Exec(ctx, `
		INSERT INTO late_payments (payment_intent_id, org_id, checkout_session_id, order_id,
		                           late_case, outcome, amount, currency)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (payment_intent_id) DO UPDATE
		   SET late_case = EXCLUDED.late_case, outcome = EXCLUDED.outcome, order_id = EXCLUDED.order_id,
		       buyer_notified_at = NULL
		 WHERE late_payments.outcome = $9`,
		p.ID, p.OrgID, p.CheckoutID, p.OrderID,
		latepayment.CaseDateCancelled, latepayment.OutcomeOrganizerDecides, p.Amount, p.Currency,
		latepayment.OutcomeOperatorReview)
	if err != nil {
		return fmt.Errorf("dategone: record the payment: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	for _, job := range []string{latepayment.JobTypeDateCancelledEmail, latepayment.JobTypeOrganizerNotice} {
		if _, err := worker.EnqueueInTx(ctx, tx, job, latepayment.JobPayload{PaymentIntentID: p.ID.String()}, worker.LetterMaxAttempts); err != nil {
			return fmt.Errorf("dategone: queue %s: %w", job, err)
		}
	}
	return nil
}
