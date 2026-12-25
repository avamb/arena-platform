// Hand-maintained typed query wrapper; follows sqlc output conventions.
// Run `make sqlc-generate` (requires sqlc >= v1.26) to regenerate from source.
// source: refunds.sql

package gen

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// RefundRow — shared result type for all refunds queries
// ─────────────────────────────────────────────────────────────────────────────

// RefundRow is the result type for all refunds queries.
//
// State machine: requested → approved → provider_pending → succeeded|failed|manual_review.
// requested → rejected (terminal). manual_review → succeeded|failed (admin resolves).
// Terminal states are succeeded, failed, and rejected.
//
// ProviderRefundID is non-nil only after the refund has been submitted to the provider.
// FailureReason is non-nil when the refund transitions to 'failed'.
//
// Settlement (migration 0102) is 'provider' for a refund arena drives through
// its own payment provider — PaymentIntentID is then always set — and
// 'external' for money a selling site already returned itself (gateway
// REFUND_TICKET with a refundPrice): born 'succeeded', no payment intent,
// TicketID always set.
type RefundRow struct {
	ID               uuid.UUID  `json:"id"`
	PaymentIntentID  *uuid.UUID `json:"payment_intent_id"`
	OrgID            uuid.UUID  `json:"org_id"`
	Amount           int64      `json:"amount"`
	Currency         string     `json:"currency"`
	Reason           *string    `json:"reason"`
	RequestedBy      *string    `json:"requested_by"`
	State            string     `json:"state"`
	ProviderRefundID *string    `json:"provider_refund_id"`
	FailureReason    *string    `json:"failure_reason"`
	RequestedAt      time.Time  `json:"requested_at"`
	ApprovedAt       *time.Time `json:"approved_at"`
	SucceededAt      *time.Time `json:"succeeded_at"`
	FailedAt         *time.Time `json:"failed_at"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	Settlement       string     `json:"settlement"`
	OrderID          *uuid.UUID `json:"order_id"`
	TicketID         *uuid.UUID `json:"ticket_id"`
}

// Refund settlement kinds (refunds.settlement, migration 0102).
const (
	RefundSettlementProvider = "provider"
	RefundSettlementExternal = "external"
)

// scanRefundRow scans a single refunds row into a RefundRow.
func scanRefundRow(row interface {
	Scan(dest ...any) error
}) (RefundRow, error) {
	var r RefundRow
	err := row.Scan(
		&r.ID,
		&r.PaymentIntentID,
		&r.OrgID,
		&r.Amount,
		&r.Currency,
		&r.Reason,
		&r.RequestedBy,
		&r.State,
		&r.ProviderRefundID,
		&r.FailureReason,
		&r.RequestedAt,
		&r.ApprovedAt,
		&r.SucceededAt,
		&r.FailedAt,
		&r.CreatedAt,
		&r.UpdatedAt,
		&r.Settlement,
		&r.OrderID,
		&r.TicketID,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// RefundEventRow — result type for refund_events queries
// ─────────────────────────────────────────────────────────────────────────────

// RefundEventRow represents a processed provider webhook event for idempotency.
// The UNIQUE constraint on (provider_refund_id, event_type) ensures each
// event is recorded and processed exactly once.
type RefundEventRow struct {
	ID               uuid.UUID       `json:"id"`
	RefundID         uuid.UUID       `json:"refund_id"`
	ProviderRefundID string          `json:"provider_refund_id"`
	EventType        string          `json:"event_type"`
	EventPayload     json.RawMessage `json:"event_payload"`
	ResultingState   *string         `json:"resulting_state"`
	ProcessedAt      time.Time       `json:"processed_at"`
}

// scanRefundEventRow scans a single refund_events row.
func scanRefundEventRow(row interface {
	Scan(dest ...any) error
}) (RefundEventRow, error) {
	var r RefundEventRow
	err := row.Scan(
		&r.ID,
		&r.RefundID,
		&r.ProviderRefundID,
		&r.EventType,
		&r.EventPayload,
		&r.ResultingState,
		&r.ProcessedAt,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertRefund
// ─────────────────────────────────────────────────────────────────────────────

const insertRefund = `-- name: InsertRefund :one
INSERT INTO refunds (
    payment_intent_id, org_id, amount, currency, reason, requested_by
)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, payment_intent_id, org_id, amount, currency, reason, requested_by,
          state, provider_refund_id, failure_reason,
          requested_at, approved_at, succeeded_at, failed_at,
          created_at, updated_at,
          settlement, order_id, ticket_id`

// InsertRefund creates a new refund request in the 'requested' state.
//
// Pass reason = nil when no reason is provided.
// Pass requestedBy = nil when the actor is anonymous or not tracked.
// The refund starts in 'requested' state and must be approved/rejected explicitly.
func (q *Queries) InsertRefund(
	ctx context.Context,
	paymentIntentID uuid.UUID,
	orgID uuid.UUID,
	amount int64,
	currency string,
	reason *string,
	requestedBy *string,
) (RefundRow, error) {
	row := q.db.QueryRow(ctx, insertRefund,
		paymentIntentID, orgID, amount, currency, reason, requestedBy,
	)
	return scanRefundRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertExternalRefund
// ─────────────────────────────────────────────────────────────────────────────

const insertExternalRefund = `-- name: InsertExternalRefund :one
INSERT INTO refunds (
    settlement, org_id, order_id, ticket_id, amount, currency, reason, requested_by,
    state, approved_at, succeeded_at
)
VALUES ('external', $1, $2, $3, $4, $5, $6, $7, 'succeeded', now(), now())
ON CONFLICT (ticket_id) WHERE settlement = 'external' DO NOTHING
RETURNING id, payment_intent_id, org_id, amount, currency, reason, requested_by,
          state, provider_refund_id, failure_reason,
          requested_at, approved_at, succeeded_at, failed_at,
          created_at, updated_at,
          settlement, order_id, ticket_id`

// InsertExternalRefund records money a selling site has ALREADY returned to
// the buyer for one ticket (settlement 'external', born 'succeeded'). It is
// idempotent per ticket: a replay returns pgx.ErrNoRows and writes nothing.
func (q *Queries) InsertExternalRefund(
	ctx context.Context,
	orgID uuid.UUID,
	orderID *uuid.UUID,
	ticketID uuid.UUID,
	amount int64,
	currency string,
	reason *string,
	requestedBy *string,
) (RefundRow, error) {
	row := q.db.QueryRow(ctx, insertExternalRefund,
		orgID, orderID, ticketID, amount, currency, reason, requestedBy,
	)
	return scanRefundRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// GetRefundByID
// ─────────────────────────────────────────────────────────────────────────────

const getRefundByID = `-- name: GetRefundByID :one
SELECT id, payment_intent_id, org_id, amount, currency, reason, requested_by,
       state, provider_refund_id, failure_reason,
       requested_at, approved_at, succeeded_at, failed_at,
       created_at, updated_at,
       settlement, order_id, ticket_id
FROM   refunds
WHERE  id = $1`

// GetRefundByID fetches a refund by its UUID primary key.
// Returns pgx.ErrNoRows when not found.
func (q *Queries) GetRefundByID(ctx context.Context, id uuid.UUID) (RefundRow, error) {
	row := q.db.QueryRow(ctx, getRefundByID, id)
	return scanRefundRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// ListRefundsByPaymentIntent
// ─────────────────────────────────────────────────────────────────────────────

const listRefundsByPaymentIntent = `-- name: ListRefundsByPaymentIntent :many
SELECT id, payment_intent_id, org_id, amount, currency, reason, requested_by,
       state, provider_refund_id, failure_reason,
       requested_at, approved_at, succeeded_at, failed_at,
       created_at, updated_at,
       settlement, order_id, ticket_id
FROM   refunds
WHERE  payment_intent_id = $1
ORDER BY created_at DESC, id DESC`

// ListRefundsByPaymentIntent returns all refunds linked to the given payment intent,
// newest first. A single payment intent may have multiple refund attempts (e.g.
// partial refunds or retry after failure).
func (q *Queries) ListRefundsByPaymentIntent(ctx context.Context, paymentIntentID uuid.UUID) ([]RefundRow, error) {
	rows, err := q.db.Query(ctx, listRefundsByPaymentIntent, paymentIntentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var refunds []RefundRow
	for rows.Next() {
		r, err := scanRefundRow(rows)
		if err != nil {
			return nil, err
		}
		refunds = append(refunds, r)
	}
	return refunds, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// UpdateRefundState
// ─────────────────────────────────────────────────────────────────────────────

const rejectRequestedRefund = `-- name: RejectRequestedRefund :one
UPDATE refunds
SET    state      = 'rejected',
       updated_at = now(),
       failed_at  = now()
WHERE  id = $1 AND state = 'requested'
RETURNING id, payment_intent_id, org_id, amount, currency, reason, requested_by,
          state, provider_refund_id, failure_reason,
          requested_at, approved_at, succeeded_at, failed_at,
          created_at, updated_at,
          settlement, order_id, ticket_id`

// RejectRequestedRefund rejects a refund only while it is still 'requested'.
// Returns pgx.ErrNoRows when the refund does not exist OR has moved on
// (approved, sent, ...): the caller must not treat it as rejected.
func (q *Queries) RejectRequestedRefund(ctx context.Context, id uuid.UUID) (RefundRow, error) {
	return scanRefundRow(q.db.QueryRow(ctx, rejectRequestedRefund, id))
}

const updateRefundState = `-- name: UpdateRefundState :one
UPDATE refunds
SET    state              = $2,
       updated_at         = now(),
       provider_refund_id = COALESCE($3, provider_refund_id),
       failure_reason     = COALESCE($4, failure_reason),
       approved_at        = CASE WHEN $2 = 'approved'  THEN now() ELSE approved_at  END,
       succeeded_at       = CASE WHEN $2 = 'succeeded' THEN now() ELSE succeeded_at END,
       failed_at          = CASE WHEN $2 IN ('failed', 'rejected') THEN now() ELSE failed_at END
WHERE  id = $1
RETURNING id, payment_intent_id, org_id, amount, currency, reason, requested_by,
          state, provider_refund_id, failure_reason,
          requested_at, approved_at, succeeded_at, failed_at,
          created_at, updated_at,
          settlement, order_id, ticket_id`

// UpdateRefundState advances a refund to a new state.
//
// Optional parameters:
//   - providerRefundID: set when the refund has been submitted to the provider
//   - failureReason:    set when transitioning to 'failed' for human-readable error
//
// Nil values for optional parameters preserve the existing column values.
// Timestamp columns (approved_at, succeeded_at, failed_at) are set automatically
// based on the new state.
// Returns pgx.ErrNoRows when the refund does not exist.
func (q *Queries) UpdateRefundState(
	ctx context.Context,
	id uuid.UUID,
	newState string,
	providerRefundID *string,
	failureReason *string,
) (RefundRow, error) {
	row := q.db.QueryRow(ctx, updateRefundState,
		id, newState, providerRefundID, failureReason,
	)
	return scanRefundRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// InsertRefundEvent
// ─────────────────────────────────────────────────────────────────────────────

const insertRefundEvent = `-- name: InsertRefundEvent :one
INSERT INTO refund_events (
    refund_id, provider_refund_id, event_type, event_payload, resulting_state
)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (provider_refund_id, event_type) DO NOTHING
RETURNING id, refund_id, provider_refund_id, event_type, event_payload,
          resulting_state, processed_at`

// InsertRefundEvent records a processed provider webhook event for idempotency.
// Returns pgx.ErrNoRows (and nil event) when the (provider_refund_id, event_type)
// pair already exists in the table — the caller should treat this as a duplicate
// delivery and return 200/204 without reprocessing the event.
//
// Pass eventPayload = nil when no raw payload needs to be stored.
// Pass resultingState = nil when the event does not trigger a state transition.
func (q *Queries) InsertRefundEvent(
	ctx context.Context,
	refundID uuid.UUID,
	providerRefundID string,
	eventType string,
	eventPayload []byte,
	resultingState *string,
) (RefundEventRow, error) {
	row := q.db.QueryRow(ctx, insertRefundEvent,
		refundID, providerRefundID, eventType, eventPayload, resultingState,
	)
	return scanRefundEventRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// SumNonFailedRefundsByIntent
// ─────────────────────────────────────────────────────────────────────────────

const sumNonFailedRefundsByIntent = `-- name: SumNonFailedRefundsByIntent :one
SELECT (COALESCE(SUM(amount), 0) + COALESCE((SELECT SUM(x.amount) FROM refunds x
		JOIN orders xo ON xo.id = x.order_id
		JOIN payment_intents xp ON xp.checkout_session_id = xo.checkout_session_id AND xp.org_id = xo.org_id
		WHERE xp.id = $1 AND x.settlement = 'external' AND x.state NOT IN ('failed', 'rejected')), 0))::BIGINT
FROM   refunds
WHERE  payment_intent_id = $1
  AND  state NOT IN ('failed', 'rejected')
  AND  NOT (state = 'manual_review' AND provider_attempts = 0 AND provider_refund_id IS NULL
            AND provider IS NOT NULL)
  AND  NOT (state = 'manual_review' AND COALESCE(failure_code, '') IN ('reversed_after_success', 'failed_after_acceptance'))`

// SumNonFailedRefundsByIntent returns the total amount already committed to
// non-failed refunds for the given payment intent. This is used to compute the
// remaining refundable balance:
//
//	remaining = intent.amount - SumNonFailedRefundsByIntent(intent_id)
//
// Non-failed states are: requested, approved, provider_pending, succeeded,
// manual_review. Failed and rejected refunds are excluded because they do not
// represent money that will be (or has been) returned to the customer, and so
// is a refund parked BEFORE any provider call (manual_review, no attempt, no
// provider refund id: held back for its budget, stuck unsent, or refused for a
// broken configuration), and a parked refund the provider confirmed moved no
// money (reversed after success, or failed after it accepted it) —
// the SAME rule as the engine's
// countsAgainstBudgetSQL (internal/platform/refunds/drive.go), so the flat
// routes and the engine never disagree on what is left (PAY-03 fifth review,
// LOW d). Money returned OUTSIDE arena for the payment's order (settlement
// 'external' rows, which name the order and ticket, never the payment) is
// added, so the same money cannot be refunded again through the provider
// (task 19; the engine adds the same text, refunds.externalOnPaymentSQL).
//
// Call inside a transaction that holds a FOR UPDATE lock on the payment_intents
// row (via GetPaymentIntentByIDForUpdate) to ensure a consistent view against
// concurrent refund creation (feature #361).
func (q *Queries) SumNonFailedRefundsByIntent(ctx context.Context, paymentIntentID uuid.UUID) (int64, error) {
	var total int64
	row := q.db.QueryRow(ctx, sumNonFailedRefundsByIntent, paymentIntentID)
	if err := row.Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// GetRefundEvent
// ─────────────────────────────────────────────────────────────────────────────

const getRefundEvent = `-- name: GetRefundEvent :one
SELECT id, refund_id, provider_refund_id, event_type, event_payload,
       resulting_state, processed_at
FROM   refund_events
WHERE  provider_refund_id = $1
  AND  event_type         = $2`

// GetRefundEvent fetches a previously processed webhook event by
// (provider_refund_id, event_type). Returns pgx.ErrNoRows when not found —
// i.e. the event has not been processed yet.
func (q *Queries) GetRefundEvent(
	ctx context.Context,
	providerRefundID string,
	eventType string,
) (RefundEventRow, error) {
	row := q.db.QueryRow(ctx, getRefundEvent, providerRefundID, eventType)
	return scanRefundEventRow(row)
}

// ─────────────────────────────────────────────────────────────────────────────
// CancelTicketsByCheckoutSession
// ─────────────────────────────────────────────────────────────────────────────

const cancelTicketsByCheckoutSession = `-- name: CancelTicketsByCheckoutSession :many
UPDATE tickets
SET    status              = 'cancelled',
       cancelled_at        = now(),
       cancellation_reason = $2,
       refund_mode         = 'automatic',
       refund_id           = $3,
       refund_date         = now(),
       updated_at          = now()
WHERE  checkout_session_id = $1
  AND  status = 'active'
  AND  NOT (id = ANY($4::uuid[]))
RETURNING id, checkout_session_id, session_id, tier_id, holder_email,
          status, issued_at, created_at, updated_at,
          seat_key, seat_sector, seat_row, seat_number, ordinal,
          cancelled_at, cancellation_reason, refund_mode, refund_id,
          refund_date, refund_price, review_hold, review_hold_reason, system_ticket_id`

// CancelTicketsByCheckoutSession cancels every active ticket of an
// order after a FULL inbound provider refund (order-level scope: one
// order = one checkout session). Stamps refund_mode='automatic' plus
// the refunds-row link and returns the cancelled rows so the caller
// can release each ticket's seat / GA unit, restore capacity and
// revoke barcodes in the same transaction (AB-49). Pre-AB-49 this
// updated tickets only. The tickets in keep stay as they are.
func (q *Queries) CancelTicketsByCheckoutSession(ctx context.Context, checkoutSessionID uuid.UUID, reason string, refundID *uuid.UUID, keep ...uuid.UUID) ([]TicketRow, error) {
	if keep == nil {
		keep = []uuid.UUID{} // a NULL array would match no ticket at all
	}
	rows, err := q.db.Query(ctx, cancelTicketsByCheckoutSession, checkoutSessionID, reason, refundID, keep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tickets []TicketRow
	for rows.Next() {
		r, err := scanTicketRow(rows)
		if err != nil {
			return nil, err
		}
		tickets = append(tickets, r)
	}
	return tickets, rows.Err()
}
