// recovered_payment.go — a payment that finds its checkout on ANOTHER hold.
//
// POST /v1/public/checkout/{token}/recover gives an expired checkout a new
// hold at today's prices. The notice of a payment made on the old page can
// still arrive. The money is then compared with what the checkout costs now:
//
//   - equal, and the new hold is live: that hold is completed, the tickets go
//     out (outcome reacquired);
//   - anything else: the usual late-payment refund, and the new hold is given
//     back in the same transaction, so nothing blocks the places.
//
// The same two answers settle an order that expired before its hold did (the
// order sweep ran first). A second hold is never taken next to a live one.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
)

// errLiveHoldNotClosed: the money goes back, but the live hold could not be
// given back. Nothing of the event may be committed.
var errLiveHoldNotClosed = errors.New("hcheckout: the live hold could not be closed")

// liveHold is the hold an unfinished checkout owns when its payment arrives.
type liveHold struct {
	// open: the checkout is neither finished nor closed and its reservation
	// still holds places.
	open bool
	// shared: another checkout that is not closed uses the same reservation,
	// so this payment may neither complete nor release it.
	shared        bool
	reservationID uuid.UUID
	expiresAt     time.Time
	// newerThanPayment: the hold was taken after this payment was started,
	// so the payment was for an earlier hold of the checkout.
	newerThanPayment bool
}

// loadLiveHold reads the hold of cs. The caller holds the checkout and
// reservation locks (applyPlanTx).
func loadLiveHold(ctx context.Context, tx pgx.Tx, q *gen.Queries, pi gen.PaymentIntentRow, cs gen.CheckoutSessionRow) (liveHold, error) {
	switch cs.State {
	case "created", "pricing_confirmed", "payment_started":
	default:
		return liveHold{}, nil
	}
	res, err := q.GetReservationByID(ctx, cs.ReservationID)
	if err != nil {
		return liveHold{}, fmt.Errorf("load the live hold: %w", err)
	}
	if res.State != "draft" && res.State != "active" {
		return liveHold{}, nil
	}
	out := liveHold{
		open: true, reservationID: res.ID, expiresAt: res.ExpiresAt,
		newerThanPayment: res.CreatedAt.After(pi.CreatedAt),
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM checkout_sessions
		WHERE reservation_id = $1 AND id <> $2 AND state NOT IN ('expired', 'abandoned'))`,
		res.ID, cs.ID).Scan(&out.shared); err != nil {
		return liveHold{}, fmt.Errorf("look for another checkout of the hold: %w", err)
	}
	return out, nil
}

// completeOnLiveHoldTx completes the checkout on the hold it owns now when
// the payment equals its current ticket amount.
func completeOnLiveHoldTx(ctx context.Context, sp pgx.Tx, pi gen.PaymentIntentRow, cs gen.CheckoutSessionRow, ord gen.OrderRow, live liveHold) error {
	if live.shared {
		return errors.New("late payment: another checkout uses the hold")
	}
	if cs.State != "pricing_confirmed" || cs.Total == nil || cs.Currency == nil {
		return errors.New("late payment: the checkout has no confirmed price")
	}
	if ord.ReservationID != live.reservationID {
		return errors.New("late payment: the order is not on the live hold")
	}
	if err := validateLatePaymentTicketAmount(*cs.Total, pi); err != nil {
		return err
	}
	if err := validateLatePaymentTicketAmount(ord.Total, pi); err != nil {
		return err
	}
	if !sameCurrency(*cs.Currency, pi.Currency) {
		return errLateAmountMismatch
	}
	// A cancelled date never gets here (date_gone.go); one that is over is not
	// sold by a payment that comes late.
	if err := lockDateStillOnTx(ctx, sp, ord.SessionID); err != nil {
		return err
	}
	if ord.Status == ordering.StatusExpired {
		if err := ReopenExpiredOrderTx(ctx, sp, ord, live.reservationID); err != nil {
			return err
		}
	} else if ord.Status != ordering.StatusPendingPayment {
		return fmt.Errorf("late payment: order in status %s", ord.Status)
	}
	if _, err := gen.New(sp).CompleteCheckoutSession(ctx, cs.ID, pi.ID.String(), pi.Provider); err != nil {
		return fmt.Errorf("complete checkout: %w", err)
	}
	return nil
}

// ReopenExpiredOrderTx moves an expired order back to pending_payment on the
// reservation that holds its places again. A customer has at most one open
// order per session (orders_one_pending_per_customer_session_uq): when the
// buyer has started another one meanwhile, that one is left alone and this
// order waits without its customer link, like a second open order of
// checkout/start. The link is kept on the reservation, from which a paid order
// takes it back (FulfillCompletedCheckoutTx).
func ReopenExpiredOrderTx(ctx context.Context, tx pgx.Tx, order gen.OrderRow, reservationID uuid.UUID) error {
	reopen := func(sp pgx.Tx) error {
		ok, err := gen.New(sp).ReopenExpiredOrderForLatePayment(ctx, order.ID)
		if err != nil {
			return fmt.Errorf("re-open order: %w", err)
		}
		if !ok {
			return errors.New("re-open order: it is not expired any more")
		}
		return nil
	}
	err := savepoint(ctx, tx, reopen)
	var pgErr *pgconn.PgError
	if err == nil || order.CustomerID == nil || !errors.As(err, &pgErr) || pgErr.Code != pgUniqueViolation {
		return err
	}
	return savepoint(ctx, tx, func(sp pgx.Tx) error {
		if err := gen.New(sp).UpdateReservationCustomer(ctx, reservationID, *order.CustomerID); err != nil {
			return fmt.Errorf("keep the customer on the hold: %w", err)
		}
		if _, err := sp.Exec(ctx, `UPDATE orders SET customer_id = NULL WHERE id = $1`, order.ID); err != nil {
			return fmt.Errorf("re-open order without its customer: %w", err)
		}
		return reopen(sp)
	})
}

// CopyHoldCustomerTx gives a replacement reservation the customer of the
// ended one, or else of the order (nil: there is none).
func CopyHoldCustomerTx(ctx context.Context, q *gen.Queries, newID, oldID uuid.UUID, orderID *uuid.UUID) error {
	if _, err := q.DB().Exec(ctx, `UPDATE reservations SET customer_id = COALESCE(
			(SELECT customer_id FROM reservations WHERE id = $2),
			(SELECT customer_id FROM orders WHERE id = $3))
		WHERE id = $1`, newID, oldID, orderID); err != nil {
		return fmt.Errorf("copy the customer of the hold: %w", err)
	}
	return nil
}

// closeLiveHoldTx gives the places of the live hold back and closes the
// checkout and its order as expired, the state the refund path starts from.
// A hold another checkout uses is left to that checkout.
func closeLiveHoldTx(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow, ord *gen.OrderRow, live liveHold) error {
	if !live.shared {
		if _, err := releaseHoldTx(ctx, q, live.reservationID); err != nil {
			return fmt.Errorf("release the live hold: %w", err)
		}
	}
	if _, err := q.ExpireCheckoutSession(ctx, cs.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("expire checkout: %w", err)
	}
	if ord != nil {
		if _, _, err := ordering.ExpireIfStillPending(ctx, q, ordering.ExpireIfStillPendingInput{
			OrderID: ord.ID, Actor: ordering.ActorSystem,
		}); err != nil {
			return err
		}
	}
	return nil
}
