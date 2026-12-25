// paid_checkout.go: what a payment's refunds mean for the tickets of its
// checkout.
//
//   - Only the payment that completed the checkout bought its tickets. A
//     refund of another payment of the same checkout (an extra payment parked
//     for an operator) returns money and touches nothing else
//     (PaidByAnother).
//   - Ticket issuance runs after the payment, so money may be returned before
//     any ticket exists (TicketMoneyReturnedTx).
//   - A decision about a ticket's money locks the ticket row before it reads
//     the scan state (LockTicketTx, lockTicketsTx), so it never overlaps with
//     a scan that is being written.
package refunds

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// paidByAnotherSQL is true for a payment (table name or alias) whose checkout
// names ANOTHER arena payment of that checkout as the one that completed it.
// checkout_sessions.payment_intent_id is text: when it is empty, or holds
// something that is not a payment of the checkout, nothing is known and the
// payment is treated as the one that paid.
func paidByAnotherSQL(payment string) string {
	return `EXISTS (SELECT 1 FROM checkout_sessions pcs
		JOIN payment_intents ppi ON ppi.checkout_session_id = pcs.id AND ppi.id::text = btrim(pcs.payment_intent_id)
		WHERE pcs.id = ` + payment + `.checkout_session_id AND ppi.id <> ` + payment + `.id)`
}

// PaidByAnotherPaymentTx reports whether the checkout of the payment was
// completed by another payment: a refund of this one then never touches the
// tickets, the holds or the order.
func PaidByAnotherPaymentTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID) (bool, error) {
	var other bool
	err := tx.QueryRow(ctx, `SELECT `+paidByAnotherSQL("pi")+` FROM payment_intents pi WHERE pi.id = $1`, paymentID).Scan(&other)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return other, err
}

// CompletingPaymentTx returns the payment that completed the checkout: the one
// the checkout names, else its only succeeded payment, else nil (a free or
// complimentary order, an order paid on the seller's site, or an old checkout
// that names none of its several payments: PaidCheckoutPaymentsTx).
func CompletingPaymentTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID) (*uuid.UUID, error) {
	ids, err := PaidCheckoutPaymentsTx(ctx, tx, checkoutID)
	if err != nil || len(ids) != 1 {
		return nil, err
	}
	return &ids[0], nil
}

// PaidCheckoutPaymentsTx returns the payments that may have paid the
// checkout, in id order: the one the checkout names, else every succeeded
// payment of it. More than one is an old row that does not say which payment
// bought the tickets. Empty: no money was taken through arena.
func PaidCheckoutPaymentsTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `WITH named AS (
			SELECT pi.id FROM checkout_sessions cs
			JOIN payment_intents pi ON pi.checkout_session_id = cs.id AND pi.id::text = btrim(cs.payment_intent_id)
			WHERE cs.id = $1)
		SELECT id FROM named
		UNION ALL
		SELECT pi.id FROM payment_intents pi
		WHERE pi.checkout_session_id = $1 AND pi.state = 'succeeded' AND NOT EXISTS (SELECT 1 FROM named)
		ORDER BY id`, checkoutID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// AuditIssuanceVoided is the audit action (resource_type checkout_session) of
// an order whose tickets will never be issued because its money went back or
// it was cancelled. Issuance writes it once and reads it as its marker.
const AuditIssuanceVoided = "v1.ticket.issuance_voided"

// ReturnedPart is one accepted refund of ticket money that names no ticket.
type ReturnedPart struct {
	RefundID uuid.UUID
	Amount   int64
	Currency string
}

// ReturnedTicketMoney is what the provider accepted to give back of a payment.
type ReturnedTicketMoney struct {
	// Total is everything the provider accepted to give back, goods included.
	Total int64
	// AllReturned: nothing of the ticket money is left.
	AllReturned bool
	// Any: some of the ticket money is back.
	Any bool
	// Unallocated are the refunds that name no ticket and no goods.
	Unallocated []ReturnedPart
}

// HoldReason is the review-hold text for tickets issued after a part of their
// money went back.
func (m ReturnedTicketMoney) HoldReason() string {
	parts := make([]string, 0, len(m.Unallocated))
	for _, p := range m.Unallocated {
		parts = append(parts, p.RefundID.String()+" ("+strconv.FormatInt(p.Amount, 10)+" "+p.Currency+")")
	}
	return "unallocated inbound refund " + strings.Join(parts, ", ") + " - attribute to specific tickets"
}

// TicketMoneyReturnedTx sums the accepted refunds (Refund.Accepted) of the
// payment. A referral cashback refunds no ticket. In a cart with goods a
// refund made in the provider's dashboard counts as ticket money only when
// its amount says so (dashboardAllocation). The caller holds LockPayment.
func TicketMoneyReturnedTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID) (ReturnedTicketMoney, error) {
	var out ReturnedTicketMoney
	pay, err := getPayment(ctx, tx, paymentID)
	if err != nil {
		return out, err
	}
	if pay.TicketAmount() <= 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+refundColumns+` FROM refunds
		WHERE payment_intent_id = $1 AND settlement = 'provider' AND origin <> '`+OriginReferralCashback+`'
		  AND state IN ('succeeded', 'provider_pending')
		ORDER BY created_at, id`, paymentID)
	if err != nil {
		return out, err
	}
	refunds, err := scanRefunds(rows)
	if err != nil {
		return out, err
	}
	var total, tickets int64
	for _, r := range refunds {
		if !r.Accepted() {
			continue
		}
		total += r.Amount
		if r.ShopOrderID != nil {
			continue
		}
		named := r.TicketID != nil || r.CancelledTicketID != nil
		if !named {
			out.Unallocated = append(out.Unallocated, ReturnedPart{RefundID: r.ID, Amount: r.Amount, Currency: r.Currency})
		}
		if !named && pay.ShopAmount > 0 && r.Origin == originProviderDashboard &&
			(r.Amount != pay.TicketAmount() || r.Amount == pay.ShopAmount) {
			continue // it may be the goods' money
		}
		tickets += r.Amount
	}
	out.Total = total
	out.Any = tickets > 0 || len(out.Unallocated) > 0
	out.AllReturned = tickets >= pay.TicketAmount() || total >= pay.Amount
	return out, nil
}

// originProviderDashboard is refunds.origin of a refund made in the
// provider's own dashboard (dashboard.go).
const originProviderDashboard = "provider_dashboard"

// LockTicketTx locks the ticket row until the caller's transaction ends. The
// scan state must be read by a LATER statement, which then sees every scan
// committed before the lock was granted. Lock order: the payment, the
// sessions row, then tickets.
func LockTicketTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	return lockTicketsTx(ctx, tx, []uuid.UUID{id})
}

// lockTicketsTx is LockTicketTx for several tickets, in id order.
func lockTicketsTx(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM tickets WHERE id = ANY($1::uuid[]) ORDER BY id FOR NO KEY UPDATE`, ids)
	return err
}

// LockCheckoutTicketsTx locks the sessions rows of the checkout's tickets and
// then the tickets, in the order a single ticket's cancellation takes them.
func LockCheckoutTicketsTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions
		WHERE id IN (SELECT session_id FROM tickets WHERE checkout_session_id = $1)
		ORDER BY id FOR NO KEY UPDATE`, checkoutID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM tickets WHERE checkout_session_id = $1 ORDER BY id FOR NO KEY UPDATE`, checkoutID)
	return err
}
