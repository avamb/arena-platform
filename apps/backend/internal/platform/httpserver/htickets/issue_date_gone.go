// issue_date_gone.go: ticket issuance of an order whose date was cancelled or
// deleted (package dategone has the rule).
//
//   - Paid after the cancellation: no ticket is issued and the organizer
//     decides. With an unknown time of the cancellation an order that got
//     here was completed by the webhook, under the lock of the date, so it was
//     paid before. The payment webhook applies this before the order gets here, so
//     this is the last line of defence (a payment confirmed by an operator).
//   - Paid before it and not issued yet: the tickets are issued, so the order
//     is refunded like any other order of the cancelled date, but the buyer
//     gets the letter about the cancellation instead of the tickets. A
//     cancelled event has no such letter: the tickets go out as usual.
//
// Gateway orders are left alone: the selling site writes to its own buyers and
// its refunds go through the gateway protocol.
package htickets

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/dategone"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

const orderSourceGateway = "bil24_gateway"

// dateGoneIssuance is what issuance does with an order of a cancelled date.
type dateGoneIssuance struct {
	// payment is set when the order was paid after the cancellation: nothing
	// is issued and this payment is recorded.
	payment *dategone.Payment
	// tellInstead: the tickets are issued without their letter, the buyer is
	// told about the cancellation.
	tellInstead bool
	state       dategone.State
}

func decideDateGoneTx(ctx context.Context, tx pgx.Tx, order *gen.OrderRow, payments []uuid.UUID) (dateGoneIssuance, error) {
	var d dateGoneIssuance
	if order == nil || order.Source == orderSourceGateway {
		return d, nil
	}
	state, err := dategone.Load(ctx, tx, order.SessionID)
	if err != nil || !state.Gone {
		return d, err
	}
	d.state = state
	after := false
	if len(payments) > 0 && order.PaidAt != nil && !state.At.IsZero() && !state.PaidBefore(order.PaidAt) {
		// The cancellation that found the order paid wrote it a notice, and the
		// webhook marks a payment the provider dates before it. paid_at is the
		// clock of the application, the cancellation that of the database:
		// completed_at, written with the payment by the database, settles two
		// that ran one right after the other.
		if err := tx.QueryRow(ctx, `SELECT
			NOT EXISTS (SELECT 1 FROM session_change_notices WHERE change_id = $1 AND order_id = $2)
			AND NOT EXISTS (SELECT 1 FROM order_events WHERE order_id = $2 AND type = 'paid' AND payload ? $3)
			AND NOT EXISTS (SELECT 1 FROM checkout_sessions WHERE id = $4 AND completed_at < $5)`,
			state.ChangeID, order.ID, dategone.PaidBeforeKey, order.CheckoutSessionID, state.At).Scan(&after); err != nil {
			return d, fmt.Errorf("compare the payment with the cancellation: %w", err)
		}
	}
	if !after {
		d.tellInstead = state.ChangeID != uuid.Nil
		return d, nil
	}
	p := dategone.Payment{ID: payments[0], OrgID: order.OrgID, CheckoutID: order.CheckoutSessionID, OrderID: order.ID}
	if err := tx.QueryRow(ctx, `SELECT amount, currency FROM payment_intents WHERE id = $1`, p.ID).Scan(&p.Amount, &p.Currency); err != nil {
		return d, fmt.Errorf("read the payment: %w", err)
	}
	d.payment = &p
	return d, nil
}

// tellAboutCancellationTx queues the cancellation letter of the order, once.
func tellAboutCancellationTx(ctx context.Context, tx pgx.Tx, state dategone.State, orderID uuid.UUID) error {
	return sessionchange.TellOrderTx(ctx, tx, state.ChangeID, orderID)
}
