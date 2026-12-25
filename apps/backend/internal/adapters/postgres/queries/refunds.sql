-- refunds.sql — sqlc source queries for the refund state machine (feature #138).
--
-- This file is the sqlc input; the generated output lives in
-- ../gen/refunds.sql.go. Regenerate with: make sqlc-generate.

-- name: InsertRefund :one
INSERT INTO refunds (
    payment_intent_id, org_id, amount, currency, reason, requested_by
)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id, payment_intent_id, org_id, amount, currency, reason, requested_by,
          state, provider_refund_id, failure_reason,
          requested_at, approved_at, succeeded_at, failed_at,
          created_at, updated_at,
          settlement, order_id, ticket_id;

-- name: GetRefundByID :one
SELECT id, payment_intent_id, org_id, amount, currency, reason, requested_by,
       state, provider_refund_id, failure_reason,
       requested_at, approved_at, succeeded_at, failed_at,
       created_at, updated_at,
       settlement, order_id, ticket_id
FROM   refunds
WHERE  id = $1;

-- name: ListRefundsByPaymentIntent :many
SELECT id, payment_intent_id, org_id, amount, currency, reason, requested_by,
       state, provider_refund_id, failure_reason,
       requested_at, approved_at, succeeded_at, failed_at,
       created_at, updated_at,
       settlement, order_id, ticket_id
FROM   refunds
WHERE  payment_intent_id = $1
ORDER BY created_at DESC, id DESC;

-- name: RejectRequestedRefund :one
-- Rejects a refund only while it is still requested: a refund the engine or
-- an approval moved on meanwhile is left alone (no row comes back).
UPDATE refunds
SET    state      = 'rejected',
       updated_at = now(),
       failed_at  = now()
WHERE  id = $1 AND state = 'requested'
RETURNING id, payment_intent_id, org_id, amount, currency, reason, requested_by,
          state, provider_refund_id, failure_reason,
          requested_at, approved_at, succeeded_at, failed_at,
          created_at, updated_at,
          settlement, order_id, ticket_id;

-- name: UpdateRefundState :one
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
          settlement, order_id, ticket_id;

-- name: InsertRefundEvent :one
INSERT INTO refund_events (
    refund_id, provider_refund_id, event_type, event_payload, resulting_state
)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (provider_refund_id, event_type) DO NOTHING
RETURNING id, refund_id, provider_refund_id, event_type, event_payload,
          resulting_state, processed_at;

-- name: GetRefundEvent :one
SELECT id, refund_id, provider_refund_id, event_type, event_payload,
       resulting_state, processed_at
FROM   refund_events
WHERE  provider_refund_id = $1
  AND  event_type         = $2;

-- name: CancelTicketsByCheckoutSession :many
-- AB-49: order-level cancellation driven by a FULL inbound provider
-- refund (a refund initiated directly in Stripe is ORDER-level; one
-- order = one checkout session — scope decision 7). Moves every active
-- ticket of the order to cancelled, stamps the refund linkage
-- (refund_mode='automatic', refund_id, refund_date), and RETURNS the
-- cancelled rows so the caller can release each ticket's seat / GA
-- unit, restore capacity and revoke barcodes in the same transaction.
-- Pre-AB-49 this query updated tickets only and released nothing.
-- $4: tickets that stay as they are (used at the gate).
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
          refund_date, refund_price, review_hold, review_hold_reason;

-- name: InsertExternalRefund :one
-- Records money a selling site already returned for one ticket (migration 0102).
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
          settlement, order_id, ticket_id;
