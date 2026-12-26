// unissued.go: refunding an order that is paid and has no tickets, because its
// payment arrived after the date was cancelled (package dategone).
//
// The organizer uses the same screen and the same routes as for any order.
// There is no ticket to name, so the whole ticket money of the order is ONE
// refundable unit: its id is the order's id and its status StatusNotIssued.
// The refund row names the order and no ticket, cancels nothing, and once all
// of the money is back the order reads refunded.
package refunds

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
)

// StatusNotIssued is TicketOption.Status of that unit.
const StatusNotIssued = "not_issued"

// unissuedOrderSQL is true for such an order; order is an SQL expression.
func unissuedOrderSQL(order string) string {
	return `(EXISTS (SELECT 1 FROM late_payments ulp
		WHERE ulp.order_id = ` + order + ` AND ulp.outcome = '` + latepayment.OutcomeOrganizerDecides + `')
	AND NOT EXISTS (SELECT 1 FROM tickets ut WHERE ut.order_id = ` + order + `))`
}

// IsUnissuedOrder reports whether the order is paid and will never have
// tickets, because its payment came after the date was cancelled.
func IsUnissuedOrder(ctx context.Context, tx pgx.Tx, orderID uuid.UUID) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT `+unissuedOrderSQL("$1::uuid"), orderID).Scan(&ok)
	return ok, err
}

// unissuedOption is the one unit of an order without tickets. paymentLeft is
// what is left of its ticket money, withoutLost the same before a lost dispute
// is subtracted (Options). A dispute shows as the reason, like on a ticket.
func unissuedOption(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, pay Payment, paymentLeft, withoutLost int64, hold DisputeHold) (*TicketOption, error) {
	ok, err := IsUnissuedOrder(ctx, tx, orderID)
	if err != nil || !ok {
		return nil, err
	}
	paid := pay.TicketAmount()
	t := &TicketOption{TicketID: orderID, Status: StatusNotIssued, Paid: &paid, Refunded: paid - withoutLost, Refundable: paymentLeft}
	if (hold.Open && paymentLeft > 0) || (paymentLeft <= 0 && withoutLost > 0) {
		t.Refundable, t.NotRefundableReason = 0, FailurePaymentDisputed
	}
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM refunds
		WHERE order_id = $1 AND ticket_id IS NULL AND shop_order_id IS NULL AND settlement = 'provider'
		  AND state IN ('requested', 'approved', 'provider_pending'))`, orderID).Scan(&t.InProgress)
	return t, err
}

// wholeOrder reports whether the batch refunds an order without tickets: its
// only item names the order itself.
func wholeOrder(in BatchInput) bool {
	return len(in.Items) == 1 && in.Items[0].TicketID == in.OrderID
}

// planWholeOrder is planBatch's part for an order without tickets. remaining
// is what is left of the order's ticket money.
func planWholeOrder(ctx context.Context, tx pgx.Tx, in BatchInput, remaining int64) ([]plannedRefund, error) {
	ok, err := IsUnissuedOrder(ctx, tx, in.OrderID)
	if err != nil {
		return nil, err
	}
	details := map[string]any{"ticket_id": in.OrderID.String()}
	if !ok {
		details["reason"] = "not_in_order"
		return nil, refusal(http.StatusConflict, CodeTicketNotRefundable, "the ticket cannot be refunded: not_in_order", details)
	}
	if remaining <= 0 {
		return nil, refusal(http.StatusConflict, CodeNothingToRefund, "nothing is left to refund on this order", details)
	}
	amount := remaining
	if in.Items[0].Amount != nil {
		amount = *in.Items[0].Amount
	}
	if amount > remaining {
		details["requested"], details["remaining"] = amount, remaining
		return nil, refusal(http.StatusConflict, CodeAmountExceeds, "the amount exceeds what is left to refund on this order", details)
	}
	return []plannedRefund{{Amount: amount}}, nil
}

// refundUnit is the id that names what the refund returned: its ticket, or
// the order for the whole of an order without tickets.
func (r Refund) refundUnit() *uuid.UUID {
	if r.TicketID != nil {
		return r.TicketID
	}
	if r.wholeOrder() {
		return r.OrderID
	}
	return nil
}

// wholeOrder: the refund was made for an order without tickets. Only an
// operation (a batch) of the engine writes such a row.
func (r Refund) wholeOrder() bool {
	return r.TicketID == nil && r.CancelledTicketID == nil && r.ShopOrderID == nil && r.OrderID != nil && r.BatchID != nil
}
