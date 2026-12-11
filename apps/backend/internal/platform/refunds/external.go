// external.go — money returned OUTSIDE arena (settlement 'external': the
// external-refund route, the Bil24 gateway's REFUND_TICKET) and the refunds
// arena drives through the provider must see each other, or the same money
// goes back twice (task 19).
//
//   - Every payment budget adds the external rows of the payment's order
//     (externalOnPaymentSQL): an external row names its order and ticket,
//     never the payment (migration 0102).
//   - The external-refund route refuses while a provider refund of the
//     ticket, or of the whole payment, is not finished (LiveProviderRefundTx).
//   - The gateway books the site's refund anyway (the money is already gone)
//     and stops arena's refunds of that money that were never sent
//     (StopUnsentForExternalTx); a SENT one is reported by the ops watchdog
//     check external_refund_overlap.
package refunds

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// CodeInFlight: a refund arena sent or will send through the provider is not
// finished for this ticket or payment; money returned outside arena cannot
// be booked over it until an operator has settled it.
const CodeInFlight = "refund.in_flight"

// FailureExternalOverlap is the failure_code of a provider refund stopped
// before it was sent because the money was returned outside arena.
const FailureExternalOverlap = "external_refund_overlap"

const reasonExternalOverlap = "The money was returned outside arena (the selling site or the organizer said so) " +
	"for the same ticket or payment before this refund was sent, so it was stopped and never sent. " +
	"Check whether the buyer is still owed anything before refunding again."

// externalOnPaymentSQL sums the external refunds of the order the payment
// paid (the order of the payment's checkout, in the payment's organization).
// payment is the SQL expression of the payment id ($1, r.payment_intent_id).
// The same text is in gen.SumNonFailedRefundsByIntent
// (budget_predicate_test.go compares them).
func externalOnPaymentSQL(payment string) string {
	return externalOnPaymentHead + payment + externalOnPaymentTail
}

const (
	externalOnPaymentHead = `COALESCE((SELECT SUM(x.amount) FROM refunds x
		JOIN orders xo ON xo.id = x.order_id
		JOIN payment_intents xp ON xp.checkout_session_id = xo.checkout_session_id AND xp.org_id = xo.org_id
		WHERE xp.id = `
	externalOnPaymentTail = ` AND x.settlement = 'external' AND x.state NOT IN ('failed', 'rejected')), 0)`
	// externalOnPaymentListSQL is externalOnPaymentSQL for the payment of a
	// refunds row aliased r (the queue's retry verdict, list.go).
	externalOnPaymentListSQL = externalOnPaymentHead + `r.payment_intent_id` + externalOnPaymentTail
)

// overlapScopeSQL selects the provider refunds that may return the same money
// as an external refund of ticket $1: refunds of that ticket (named, or the
// ticket-cancel route's marker) and refunds of a payment in $2 that name no
// ticket. A refund of ANOTHER ticket of the order is bounded by that
// ticket's price and is not the same money.
const overlapScopeSQL = `settlement = 'provider'
	AND (ticket_id = $1 OR cancelled_ticket_id = $1
	     OR (ticket_id IS NULL AND cancelled_ticket_id IS NULL AND payment_intent_id = ANY($2::uuid[])))`

// LockCheckoutPaymentsTx takes LockPayment on every succeeded payment of the
// checkout in the organization, in id order (the order every refund writer
// uses, so two callers never wait on each other crosswise), and returns
// their ids. It must come before the sessions or ticket rows are locked.
func LockCheckoutPaymentsTx(ctx context.Context, tx pgx.Tx, checkoutSessionID, orgID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		SELECT id FROM payment_intents
		WHERE  checkout_session_id = $1 AND org_id = $2 AND state = 'succeeded'
		ORDER  BY id`, checkoutSessionID, orgID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if err := LockPayment(ctx, tx, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// LiveProviderRefundTx returns the oldest provider refund that is not
// finished (requested, approved, provider_pending, manual_review) for the
// ticket, or for one of the payments as a whole, or nil. The caller holds
// LockPayment on those payments.
func LiveProviderRefundTx(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID, payments []uuid.UUID) (*uuid.UUID, error) {
	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM refunds
		WHERE  `+overlapScopeSQL+`
		  AND  state IN ('requested', 'approved', 'provider_pending', 'manual_review')
		ORDER  BY created_at, id LIMIT 1`, ticketID, payments).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// StopUnsentForExternalTx moves the provider refunds of the ticket, or of
// one of the payments as a whole, that were never sent (requested, approved,
// or provider_pending without any provider attempt) to manual_review with
// FailureExternalOverlap and an ops alert owed (reviewAlertSQL). A row
// without a provider takes its payment's, so the sweep alerts it and, never
// sent, it stops counting against the budget like any refund parked before
// a call. cancel_ticket is cleared: such a refund returns no money and must
// block nothing. Refunds that were sent are left alone (the watchdog reports
// them). The caller holds LockPayment on those payments, so no claim can
// start a call meanwhile.
func StopUnsentForExternalTx(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID, payments []uuid.UUID) ([]Refund, error) {
	rows, err := tx.Query(ctx, `
		UPDATE refunds r SET state = 'manual_review',
		       provider = COALESCE(r.provider, (SELECT lower(btrim(pi.provider)) FROM payment_intents pi WHERE pi.id = r.payment_intent_id)),
		       failure_code = $3, failure_reason = $4, cancel_ticket = false,
		       `+reviewAlertSQL+`, updated_at = now()
		WHERE  `+overlapScopeSQL+`
		  AND  (state IN ('requested', 'approved')
		        OR (state = 'provider_pending' AND provider_attempts = 0 AND provider_refund_id IS NULL
		            AND provider_attempted_at IS NULL))
		RETURNING `+refundColumns, ticketID, payments, FailureExternalOverlap, reasonExternalOverlap)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Refund
	for rows.Next() {
		r, err := scanRefund(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TicketPriceLeftTx reports the ticket's price (order_items.total, the line's
// share of the service charge included; ok false when the ticket has no order
// line) less the refunds of the ticket that still count against it (the
// budget rule every engine sum uses): those that name the ticket (ticket_id)
// and the ticket-cancel route's own refunds (cancelled_ticket_id). A row
// never carries both (refunds_cancelled_ticket_id_check).
func TicketPriceLeftTx(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID) (left int64, ok bool, err error) {
	var price *int64
	var used int64
	err = tx.QueryRow(ctx, `SELECT
		(SELECT oi.total FROM order_items oi WHERE oi.ticket_id = $1 ORDER BY oi.id DESC LIMIT 1),
		(SELECT COALESCE(SUM(amount), 0)::bigint FROM refunds
		  WHERE (ticket_id = $1 OR cancelled_ticket_id = $1)
		    AND state NOT IN ('failed', 'rejected') AND `+countsAgainstBudgetSQL+`)`,
		ticketID).Scan(&price, &used)
	if err != nil || price == nil {
		return 0, false, err
	}
	return *price - used, true, nil
}
