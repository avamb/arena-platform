-- delivery_jobs.sql — SQL queries for ticket email delivery (feature #141).

-- name: InsertDeliveryJob :one
-- InsertDeliveryJob creates a new pending delivery job for a ticket.
-- recipient_email may be NULL when the email address is not yet known at
-- enqueue time; the worker resolves it from ticket.holder_email at delivery time.
--
-- ON CONFLICT DO UPDATE (feature #367): the UNIQUE index on ticket_id means
-- a second insert for the same ticket (e.g. webhook replay) is a no-op that
-- returns the existing row rather than inserting a duplicate.  The DO UPDATE
-- clause is a deliberate no-op (sets status to itself) so that terminal rows
-- (sent/failed/skipped) are preserved unchanged.
INSERT INTO delivery_jobs (ticket_id, recipient_email)
VALUES ($1, $2)
ON CONFLICT (ticket_id) DO UPDATE
    SET ticket_id = EXCLUDED.ticket_id  -- no-op; forces RETURNING to fire
RETURNING id, ticket_id, recipient_email, status, attempts, last_error,
          queued_at, sent_at, processing_at, created_at, updated_at;

-- name: GetDeliveryJobByTicketID :one
-- GetDeliveryJobByTicketID returns the most recent delivery job for a ticket.
SELECT id, ticket_id, recipient_email, status, attempts, last_error,
       queued_at, sent_at, created_at, updated_at
FROM   delivery_jobs
WHERE  ticket_id = $1
ORDER  BY created_at DESC
LIMIT  1;

-- name: UpdateDeliveryJobStatus :one
-- UpdateDeliveryJobStatus transitions a delivery_jobs row to a new status.
-- Increments attempts, stores the last error (or NULL on success), and sets
-- sent_at when status='sent'.
UPDATE delivery_jobs
SET    status     = $2,
       attempts   = attempts + 1,
       last_error = $3,
       sent_at    = CASE WHEN $2 = 'sent' THEN now() ELSE sent_at END,
       updated_at = now()
WHERE  id = $1
RETURNING id, ticket_id, recipient_email, status, attempts, last_error,
          queued_at, sent_at, created_at, updated_at;

-- name: ListPendingDeliveryJobs :many
-- ListPendingDeliveryJobs returns up to $1 pending delivery jobs ordered by
-- enqueue time (oldest first). Used by the worker for batch processing.
SELECT id, ticket_id, recipient_email, status, attempts, last_error,
       queued_at, sent_at, created_at, updated_at
FROM   delivery_jobs
WHERE  status = 'pending'
ORDER  BY queued_at ASC
LIMIT  $1;

-- name: ClaimPendingDeliveryJobsForOrder :many
-- ClaimPendingDeliveryJobsForOrder claims the ticket and its order and
-- recipient peers under the delivery lock. A processing job is eligible
-- until its current letter is confirmed. See gen/delivery_group.sql.go.

-- name: GetDeliveryPaymentSummaryByTicketID :one
-- GetDeliveryPaymentSummaryByTicketID reads the order number, paid-at and the
-- money of the purchase ticket $1 was issued for (the ticket e-mail's payment
-- block). Paid goods can still be awaiting manual review.
SELECT o.system_id, o.status, o.source, o.paid_at,
       COALESCE(cs.currency, ''), COALESCE(cs.subtotal, 0), COALESCE(cs.discount, 0),
       COALESCE(cs.platform_fee, 0), COALESCE(cs.total, 0), cs.payment_provider,
       EXISTS (SELECT 1 FROM shop_orders so
               WHERE so.checkout_session_id = cs.id AND so.origin = 'ticket_cart'
                 AND so.paid_at IS NOT NULL AND so.total > 0),
       (SELECT count(*) FROM tickets x WHERE x.checkout_session_id = t.checkout_session_id)
FROM   tickets t
JOIN   checkout_sessions cs ON cs.id = t.checkout_session_id
LEFT JOIN orders o ON o.checkout_session_id = cs.id
WHERE  t.id = $1
LIMIT  1;

-- name: GetTicketSellerCountries :one
-- GetTicketSellerCountries reads the legal-address country and the plain
-- country of the organization that sells ticket $1's event (the ticket e-mail
-- prints the withdrawal notice for EU/EEA sellers). No row for a ticket
-- issued as an operator invitation (complimentary_issuance_id). See
-- gen/delivery_group.sql.go for the statement.
