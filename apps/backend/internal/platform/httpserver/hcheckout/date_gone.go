// date_gone.go — a payment that arrives after its date was cancelled, or
// after its event or date was deleted (package dategone has the rule).
//
// It covers a payment on time and a late one, a live hold and an ended one,
// numbered seats and general admission, the webhook and a status read back
// from the provider: all of them reach applyPlanTx. An order the buyer
// cancelled himself is not covered, it keeps the refund of late_payment.go.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/dategone"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// dateGoneResult is what settleDateGoneTx did with a succeeded payment.
type dateGoneResult struct {
	// settled: the rule applied, everything is written on the transaction.
	settled bool
	// paidBefore: the date is cancelled, but the payment was made before that
	// and its hold is live: it completes as usual.
	paidBefore bool
}

// settleDateGoneTx applies the rule to payment pi of checkout cs when its date
// does not take place any more. The caller holds the payment, the checkout,
// the reservation and the order; this takes the sessions row.
//
// The order becomes paid and the checkout completed, by this payment, so a
// second payment of the same cart is recognized as one. The places go back
// once, the audit row says that nothing will be issued, and the late_payments
// row makes the order refundable without tickets.
//
// Goods of the cart are paid for and are settled by the caller.
func (h *Handler) settleDateGoneTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, pi gen.PaymentIntentRow,
	cs gen.CheckoutSessionRow, hold gen.HoldCheckoutRow, paidAt *time.Time, paidPayload map[string]any) (dateGoneResult, error) {
	ord, superseded, ok, err := dateGoneOrder(ctx, q, cs)
	if err != nil || !ok {
		return dateGoneResult{}, err
	}
	state, err := dategone.LoadLocked(ctx, tx, ord.SessionID)
	if err != nil || !state.Gone {
		return dateGoneResult{}, err
	}
	live := hold.State == "draft" || hold.State == "active"
	if live && state.PaidBefore(paidAt) {
		return dateGoneResult{paidBefore: true}, nil
	}

	if live {
		// A reservation another open checkout uses is left to that checkout.
		var shared bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM checkout_sessions
			WHERE reservation_id = $1 AND id <> $2 AND state NOT IN ('expired', 'abandoned'))`,
			hold.ID, cs.ID).Scan(&shared); err != nil {
			return dateGoneResult{}, fmt.Errorf("look for another checkout of the hold: %w", err)
		}
		if !shared {
			if _, err := releaseHoldTx(ctx, q, hold.ID); err != nil {
				return dateGoneResult{}, fmt.Errorf("release the hold: %w", err)
			}
		}
	}
	tag, err := tx.Exec(ctx, `
		UPDATE checkout_sessions
		   SET state = 'completed', payment_intent_id = $2, payment_provider = $3, completed_at = now(), updated_at = now()
		 WHERE id = $1 AND state IN ('pricing_confirmed', 'expired', 'abandoned')`, cs.ID, pi.ID.String(), pi.Provider)
	if err != nil {
		return dateGoneResult{}, fmt.Errorf("complete checkout: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return dateGoneResult{}, errors.New("complete checkout: its state changed")
	}

	markPaid := ordering.MarkPaid
	switch {
	case superseded:
		markPaid = ordering.MarkPaidAfterSupersede
	case ord.Status == ordering.StatusExpired:
		if err := ReopenExpiredOrderTx(ctx, tx, ord, cs.ReservationID); err != nil {
			return dateGoneResult{}, err
		}
	}
	payload := map[string]any{"tickets_not_issued": dategone.VoidReason}
	for k, v := range paidPayload {
		payload[k] = v
	}
	if _, err := markPaid(ctx, q, ordering.PaidInput{OrderID: ord.ID, OrgID: ord.OrgID, Actor: ordering.ActorSystem, Payload: payload}); err != nil {
		return dateGoneResult{}, fmt.Errorf("mark order paid: %w", err)
	}
	restoreOrderCustomerTx(ctx, tx, ord.ID)

	if err := audit.NewPGWriter(nil).WriteTx(ctx, tx, audit.Event{
		OccurredAt: time.Now().UTC(), ActorType: "system", Action: refunds.AuditIssuanceVoided,
		ResourceType: "checkout_session", ResourceID: cs.ID.String(),
		Metadata: map[string]any{
			"reason": dategone.VoidReason, "order_id": ord.ID.String(), "org_id": ord.OrgID.String(),
			"reservation_id": hold.ID.String(), "reservation_state": hold.State, "payment_intent_id": pi.ID.String(),
		},
	}); err != nil {
		return dateGoneResult{}, fmt.Errorf("audit: %w", err)
	}
	if err := dategone.RecordTx(ctx, tx, dategone.Payment{
		ID: pi.ID, OrgID: pi.OrgID, CheckoutID: cs.ID, OrderID: ord.ID, Amount: pi.Amount, Currency: pi.Currency,
	}); err != nil {
		return dateGoneResult{}, err
	}
	h.logger.Warn("payment for a cancelled date: recorded, no tickets issued, the organizer decides",
		slog.String("payment_intent_id", pi.ID.String()),
		slog.String("order_id", ord.ID.String()),
		slog.String("session_id", ord.SessionID.String()))
	return dateGoneResult{settled: true}, nil
}

// dateGoneAfterFailureTx reports whether settleDateGoneTx will settle payment
// pi, which an earlier event had failed. It takes the same locks in the same
// order and the caller keeps them, so the answer holds until that call. A
// payment made before the cancellation, its hold still live, is not covered:
// it would get tickets, and after a failure only a person decides on those.
// Nor is a payment an operator closed.
func dateGoneAfterFailureTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, pi gen.PaymentIntentRow, route WebhookRoute) (bool, error) {
	// A person closed the payment as failed: the money may be back already,
	// so only a person says what this notice means.
	var decided bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intent_events
		WHERE payment_intent_id = $1 AND event_type LIKE 'operator.%')`, pi.ID).Scan(&decided); err != nil {
		return false, fmt.Errorf("look for an operator's decision: %w", err)
	}
	if decided {
		return false, nil
	}
	cs, err := q.LockCheckoutSessionForPayment(ctx, *pi.CheckoutSessionID)
	if err != nil {
		return false, fmt.Errorf("lock checkout: %w", err)
	}
	hold, err := q.LockHoldAfterCheckout(ctx, cs.ReservationID)
	if err != nil {
		return false, fmt.Errorf("lock hold: %w", err)
	}
	// Locks the order; its answer is for another question.
	if _, err := orderClosedForPayment(ctx, q, pi, cs, hold); err != nil {
		return false, err
	}
	ord, _, ok, err := dateGoneOrder(ctx, q, cs)
	if err != nil || !ok {
		return false, err
	}
	state, err := dategone.LoadLocked(ctx, tx, ord.SessionID)
	if err != nil || !state.Gone {
		return false, err
	}
	live := hold.State == "draft" || hold.State == "active"
	return !live || route.Event == nil || !state.PaidBefore(route.Event.PaidAt), nil
}

// dateGoneOrder returns the order of cs when the rule may apply to it: one
// that waited for the payment, has expired, or was closed only because the
// buyer started a new checkout. ok is false for an order the buyer cancelled,
// one a person is looking at, one that is paid, and a checkout without an
// order.
func dateGoneOrder(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow) (ord gen.OrderRow, superseded, ok bool, err error) {
	switch cs.State {
	case "pricing_confirmed", "expired", "abandoned":
	default:
		return ord, false, false, nil
	}
	ord, err = q.GetOrderByCheckoutSession(ctx, cs.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ord, false, false, nil
	}
	if err != nil {
		return ord, false, false, fmt.Errorf("load order: %w", err)
	}
	switch ord.Status {
	case ordering.StatusPendingPayment, ordering.StatusExpired:
		return ord, false, cs.State != "abandoned", nil
	case ordering.StatusCancelled:
		events, err := q.ListOrderEventsByOrder(ctx, ord.ID)
		if err != nil {
			return ord, false, false, fmt.Errorf("order events: %w", err)
		}
		superseded = ordering.LastCancelReason(events) == ordering.ReasonSupersededByNewCheckout
		return ord, superseded, superseded, nil
	}
	return ord, false, false, nil
}

// restoreOrderCustomerTx gives a paid order without a customer the one of its
// hold: a second open order of one customer is minted without customer_id
// (hfeed supersedeOpenOrder). Best effort, behind a savepoint.
func restoreOrderCustomerTx(ctx context.Context, tx pgx.Tx, orderID uuid.UUID) {
	_ = savepoint(ctx, tx, func(sp pgx.Tx) error {
		_, err := sp.Exec(ctx, `UPDATE orders o SET customer_id = r.customer_id
			FROM reservations r
			WHERE o.id = $1 AND o.customer_id IS NULL
			  AND r.id = o.reservation_id AND r.customer_id IS NOT NULL`, orderID)
		return err
	})
}
