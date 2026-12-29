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
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// paidByAnotherSQL is true for a payment (table name or alias) while ANOTHER
// arena payment pays for the tickets of its checkout: the one the checkout
// names as the payment that completed it, or, in an old checkout that names
// none of its payments, a succeeded one of which no ticket money was returned.
// checkout_sessions.payment_intent_id is text; empty, or anything that is not
// a payment of the checkout, names none.
func paidByAnotherSQL(payment string) string {
	return otherPaymentSQL(payment, "")
}

// A provider call with no response yet cannot back another ticket refund.
// This stricter check applies only at the door and before contacting a provider.
// Settlement still counts only accepted returns.
func otherPaymentAtGateSQL(payment string) string {
	return otherPaymentSQL(payment, " OR (pr.state IN ('provider_pending','manual_review') AND pr.provider_attempts > 0)")
}

func otherPaymentSQL(payment, uncertain string) string {
	return `(EXISTS (SELECT 1 FROM checkout_sessions pcs
		JOIN payment_intents ppi ON ppi.checkout_session_id = pcs.id AND ppi.id::text = btrim(pcs.payment_intent_id)
		WHERE pcs.id = ` + payment + `.checkout_session_id AND ppi.id <> ` + payment + `.id)
	OR EXISTS (SELECT 1 FROM payment_intents ppi
		WHERE ppi.checkout_session_id = ` + payment + `.checkout_session_id AND ppi.id <> ` + payment + `.id AND ppi.state = 'succeeded'
		  AND NOT EXISTS (SELECT 1 FROM checkout_sessions pcs
		      JOIN payment_intents npi ON npi.checkout_session_id = pcs.id AND npi.id::text = btrim(pcs.payment_intent_id)
		      WHERE pcs.id = ppi.checkout_session_id)
		  AND NOT EXISTS (SELECT 1 FROM refunds pr
		      WHERE pr.payment_intent_id = ppi.id AND pr.settlement = 'provider' AND pr.shop_order_id IS NULL
		        AND pr.origin <> '` + OriginReferralCashback + `'
		        AND (pr.state = 'succeeded' OR (pr.state = 'provider_pending' AND pr.provider_refund_id IS NOT NULL)` + uncertain + `))))`
}

// OrderRefundTotals sums successful returns for a ticket order. Prefer the
// explicit order, then the ticket, and only then the paying checkout. A
// dashboard refund of an extra payment deliberately has no order.
func OrderRefundTotals(ctx context.Context, db gen.DBTX, orderID, orgID uuid.UUID) (refunded, cashback int64, err error) {
	err = db.QueryRow(ctx, `-- name: OrderRefundTotals :one
SELECT COALESCE(sum(r.amount) FILTER (WHERE r.origin <> $3), 0)::bigint,
       COALESCE(sum(r.amount) FILTER (WHERE r.origin = $3), 0)::bigint
FROM   orders o
JOIN   refunds r ON r.org_id = o.org_id AND r.currency = o.currency
WHERE  o.id = $1 AND o.org_id = $2
  AND  r.state = 'succeeded'
  AND  r.shop_order_id IS NULL
  AND  o.id = COALESCE(
           r.order_id,
           (SELECT t.order_id FROM tickets t WHERE t.id = r.ticket_id),
           (SELECT po.id FROM payment_intents pi
            JOIN   orders po ON po.checkout_session_id = pi.checkout_session_id
            WHERE  pi.id = r.payment_intent_id AND NOT `+paidByAnotherSQL("pi")+`
            ORDER  BY po.created_at, po.id
            LIMIT  1))`, orderID, orgID, OriginReferralCashback).Scan(&refunded, &cashback)
	return
}

// PaidByAnotherPaymentTx reports whether another payment pays for the tickets
// of the payment's checkout (paidByAnotherSQL): a refund of this one then never touches the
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
func PaidCheckoutPaymentsTx(ctx context.Context, tx gen.DBTX, checkoutID uuid.UUID) ([]uuid.UUID, error) {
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
	// AllReturned: nothing of the ticket money is left.
	AllReturned bool
	// Any: some of the ticket money is back.
	Any bool
	// ByUnnamed: AllReturned, and a refund that names no ticket is part of
	// that sum. Only then do the refunds together decide about the tickets.
	ByUnnamed bool
	// Unallocated are the refunds that name no ticket and no goods. In a cart
	// with goods some of them may be the goods' money.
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
// payment. A referral cashback refunds no ticket, but it is money of the
// payment: once the whole payment is back, so is the ticket money. It counts
// only when it SUCCEEDED: a pending one may still fail weeks later, and nobody
// is told about that (cashbackOnly), so it must not have cancelled a ticket.
// Its settle after the success applies the rule again. In a cart
// with goods a refund made in the provider's dashboard counts as ticket money
// only when its amount says so (dashboardAllocation). The caller holds
// LockPayment.
func TicketMoneyReturnedTx(ctx context.Context, tx gen.DBTX, paymentID uuid.UUID) (ReturnedTicketMoney, error) {
	var out ReturnedTicketMoney
	pay, err := getPayment(ctx, tx, paymentID)
	if err != nil {
		return out, err
	}
	if pay.TicketAmount() <= 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+refundColumns+` FROM refunds
		WHERE payment_intent_id = $1 AND settlement = 'provider'
		  AND state IN ('succeeded', 'provider_pending')
		ORDER BY created_at, id`, paymentID)
	if err != nil {
		return out, err
	}
	refunds, err := scanRefunds(rows)
	if err != nil {
		return out, err
	}
	var total, tickets, unnamed int64
	for _, r := range refunds {
		if !r.Accepted() || (r.Origin == OriginReferralCashback && r.State != StateSucceeded) {
			continue
		}
		total += r.Amount
		if r.ShopOrderID != nil || r.Origin == OriginReferralCashback {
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
		if !named {
			unnamed += r.Amount
		}
	}
	out.Any = tickets > 0 || len(out.Unallocated) > 0
	switch {
	case tickets >= pay.TicketAmount():
		out.AllReturned, out.ByUnnamed = true, unnamed > 0
	case total >= pay.Amount:
		out.AllReturned, out.ByUnnamed = true, len(out.Unallocated) > 0
	}
	return out, nil
}

// CheckoutTicketMoneyTx is the ONE rule of what is left of the ticket money of
// a checkout, before and after its tickets are issued. payments are its paying
// payments (PaidCheckoutPaymentsTx), normally one. Of several, the tickets are
// paid by one of which nothing was returned; when there is none, by the first
// that lost only a part; when all were returned in full, by nobody
// (AllReturned, Unallocated of all of them).
func CheckoutTicketMoneyTx(ctx context.Context, tx gen.DBTX, payments []uuid.UUID) (ReturnedTicketMoney, error) {
	all := ReturnedTicketMoney{AllReturned: len(payments) > 0}
	var part *ReturnedTicketMoney
	for _, id := range payments {
		m, err := TicketMoneyReturnedTx(ctx, tx, id)
		if err != nil {
			return ReturnedTicketMoney{}, err
		}
		switch {
		case m.AllReturned:
			all.Any = true
			all.ByUnnamed = all.ByUnnamed || m.ByUnnamed
			all.Unallocated = append(all.Unallocated, m.Unallocated...)
		case !m.Any:
			return m, nil
		case part == nil:
			part = &m
		}
	}
	if part != nil {
		return *part, nil
	}
	return all, nil
}

// PaymentCheckoutMoneyTx is CheckoutTicketMoneyTx of the payment's checkout.
// several: the checkout has more than one payment that may have paid it.
func PaymentCheckoutMoneyTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, checkoutID *uuid.UUID) (money ReturnedTicketMoney, several bool, err error) {
	payments := []uuid.UUID{paymentID}
	if checkoutID != nil {
		ids, err := PaidCheckoutPaymentsTx(ctx, tx, *checkoutID)
		if err != nil {
			return money, false, err
		}
		if slices.Contains(ids, paymentID) {
			payments = ids
		}
	}
	money, err = CheckoutTicketMoneyTx(ctx, tx, payments)
	return money, len(payments) > 1, err
}

// usedTicketHoldPrefix starts the review-hold text of a ticket that was used
// at the gate although its money went back.
const usedTicketHoldPrefix = "the whole ticket money was returned"

// UsedTicketHoldReason is the review-hold text of a used ticket; how says what
// returned the money: the last refund, a lost dispute.
func UsedTicketHoldReason(how string) string {
	return usedTicketHoldPrefix + " (" + how + "), but this ticket was already used at the gate: it was not cancelled and keeps its place"
}

func refundHoldReason(refundID uuid.UUID) string {
	return UsedTicketHoldReason("last refund " + refundID.String())
}

// HoldUsedTicketsTx puts the review hold on those of the tickets that are
// active and were used at the gate, and returns them. The caller locked the
// ticket rows before: this later statement then sees every scan that came
// first. A ticket that carries such a hold already is returned and not written
// again, whatever returned the money. reason is a UsedTicketHoldReason.
func HoldUsedTicketsTx(ctx context.Context, tx pgx.Tx, ids []uuid.UUID, reason string) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT t.id FROM tickets t WHERE t.id = ANY($1::uuid[]) AND t.status = 'active' AND `+ticketScannedSQL+` ORDER BY t.id`, ids)
	if err != nil {
		return nil, err
	}
	used, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(used) == 0 {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE tickets SET review_hold = true, review_hold_reason = $2, updated_at = now()
		WHERE id = ANY($1::uuid[]) AND NOT (review_hold AND starts_with(COALESCE(review_hold_reason, ''), $3))`, used, reason, usedTicketHoldPrefix)
	return used, err
}

// KeepUsedTicketsTx locks the sessions and the tickets of the checkout and
// puts the used tickets on review hold (HoldUsedTicketsTx): a refund of the
// whole payment made outside arena's per-ticket routes cancels every other
// ticket, never these. An error must roll the caller's transaction back.
func KeepUsedTicketsTx(ctx context.Context, tx pgx.Tx, checkoutID, refundID uuid.UUID) ([]uuid.UUID, error) {
	if err := LockCheckoutTicketsTx(ctx, tx, checkoutID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, checkoutID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return HoldUsedTicketsTx(ctx, tx, ids, refundHoldReason(refundID))
}

// LockPaymentGroupTx takes LockPayment on the payment and on every succeeded
// payment of its checkout, in id order. A decision about tickets that several
// payments may have paid needs all of them, or two refunds at once would each
// miss the other. It must be the first payment lock of the transaction.
func LockPaymentGroupTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID) error {
	rows, err := tx.Query(ctx, `SELECT o.id FROM payment_intents pi
		JOIN payment_intents o ON o.id = pi.id OR (o.checkout_session_id = pi.checkout_session_id AND o.state = 'succeeded')
		WHERE pi.id = $1 ORDER BY o.id`, paymentID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := LockPayment(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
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
