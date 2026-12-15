// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: delivery_jobs.sql (ClaimPendingDeliveryJobsForOrder,
// GetDeliveryPaymentSummaryByTicketID)

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// ─────────────────────────────────────────────────────────────────────────────
// ClaimPendingDeliveryJobsForOrder
// ─────────────────────────────────────────────────────────────────────────────

const claimPendingDeliveryJobsForOrder = `-- name: ClaimPendingDeliveryJobsForOrder :many
UPDATE delivery_jobs dj
SET    status        = 'processing',
       processing_at = now(),
       email_letter_id = NULL,
       provider_message_id = NULL,
       updated_at    = now()
FROM   delivery_jobs own
LEFT JOIN tickets own_t ON own_t.id = own.ticket_id
WHERE  own.ticket_id = $1
  AND  (own.status = 'pending' OR (own.status = 'processing' AND NOT EXISTS (
          SELECT 1 FROM email_letters l WHERE l.id = own.email_letter_id
            AND l.status <> 'sending'
            AND l.sent_at >= COALESCE(own.processing_at, own.queued_at))))
  AND  (dj.status = 'pending' OR (dj.status = 'processing' AND NOT EXISTS (
          SELECT 1 FROM email_letters l WHERE l.id = dj.email_letter_id
            AND l.status <> 'sending'
            AND l.sent_at >= COALESCE(dj.processing_at, dj.queued_at))))
  AND  ( dj.ticket_id = own.ticket_id
         OR ( own.recipient_email IS NOT NULL
              AND dj.recipient_email = own.recipient_email
              AND own_t.order_id IS NOT NULL
              AND dj.ticket_id IN (SELECT id FROM tickets WHERE order_id = own_t.order_id AND status = 'active') ) )
RETURNING dj.id, dj.ticket_id, dj.recipient_email, dj.status, dj.attempts, dj.last_error,
          dj.queued_at, dj.sent_at, dj.processing_at, dj.created_at, dj.updated_at`

// ClaimPendingDeliveryJobsForOrder claims the ticket and its order and
// recipient peers in one statement. The caller holds the order's delivery
// lock. A processing job is eligible until the current letter is confirmed.
func (q *Queries) ClaimPendingDeliveryJobsForOrder(
	ctx context.Context,
	ticketID uuid.UUID,
) ([]DeliveryJobRow, error) {
	rows, err := q.db.Query(ctx, claimPendingDeliveryJobsForOrder, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []DeliveryJobRow
	for rows.Next() {
		r, err := scanDeliveryJobRow(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, r)
	}
	return jobs, rows.Err()
}

// ─────────────────────────────────────────────────────────────────────────────
// GetDeliveryPaymentSummaryByTicketID
// ─────────────────────────────────────────────────────────────────────────────

// DeliveryPaymentSummary is what the ticket e-mail's payment block says about
// the purchase a ticket belongs to. All amounts are minor units in Currency.
// The order columns are nil when the checkout has no order row.
type DeliveryPaymentSummary struct {
	OrderNumber     *int64
	OrderStatus     *string
	OrderSource     *string
	PaidAt          *time.Time
	Currency        string
	Subtotal        int64
	Discount        int64
	PlatformFee     int64
	Total           int64
	PaymentProvider *string
	HasPaidGoods    bool
	// TicketCount is how many tickets the checkout issued, whatever their
	// status. The payment block is printed only when the e-mail carries all of
	// them, so a resend of one ticket never shows the whole order's money.
	TicketCount int64
}

const getDeliveryPaymentSummaryByTicketID = `-- name: GetDeliveryPaymentSummaryByTicketID :one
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
LIMIT  1`

// GetDeliveryPaymentSummaryByTicketID reads the money of the purchase a ticket
// was issued for, for the "Payment" block of the ticket e-mail. Returns
// pgx.ErrNoRows when the ticket has no checkout session.
func (q *Queries) GetDeliveryPaymentSummaryByTicketID(
	ctx context.Context,
	ticketID uuid.UUID,
) (DeliveryPaymentSummary, error) {
	var r DeliveryPaymentSummary
	err := q.db.QueryRow(ctx, getDeliveryPaymentSummaryByTicketID, ticketID).Scan(
		&r.OrderNumber,
		&r.OrderStatus,
		&r.OrderSource,
		&r.PaidAt,
		&r.Currency,
		&r.Subtotal,
		&r.Discount,
		&r.PlatformFee,
		&r.Total,
		&r.PaymentProvider,
		&r.HasPaidGoods,
		&r.TicketCount,
	)
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// GetTicketSellerCountries
// ─────────────────────────────────────────────────────────────────────────────

const getTicketSellerCountries = `-- name: GetTicketSellerCountries :one
SELECT o.legal_address_country, o.country
FROM   tickets t
JOIN   sessions s      ON s.id = t.session_id
JOIN   events e        ON e.id = s.event_id
JOIN   organizations o ON o.id = e.org_id
WHERE  t.id = $1
  AND  t.complimentary_issuance_id IS NULL`

// GetTicketSellerCountries returns the two country columns of the organization
// that sells the event a ticket belongs to (legal-address country and plain
// country), the inputs of the withdrawal-notice rule printed in the ticket
// e-mail. Returns pgx.ErrNoRows when the ticket has no session AND for a
// ticket issued as an operator invitation (complimentary_issuance_id set):
// those are gifts, not purchases, so no withdrawal sentence applies.
func (q *Queries) GetTicketSellerCountries(ctx context.Context, ticketID uuid.UUID) (SellerCountriesRow, error) {
	var r SellerCountriesRow
	err := q.db.QueryRow(ctx, getTicketSellerCountries, ticketID).Scan(&r.LegalAddressCountry, &r.Country)
	return r, err
}
