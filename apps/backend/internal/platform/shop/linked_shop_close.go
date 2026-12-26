package shop

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

type linkedShopRelease struct {
	id, orgID uuid.UUID
}

// linkedPaymentsOfStockSQL finds the payments that keep a cart's goods
// (gen.LinkedPaymentHoldsStockSQL).
const linkedPaymentsOfStockSQL = `
	SELECT 1 FROM payment_intents pi
	WHERE pi.checkout_session_id = %s
	  AND ` + gen.LinkedPaymentHoldsStockSQL

const linkedPaymentOwnsStockSQL = `EXISTS (` + linkedPaymentsOfStockSQL + `
)`

// LinkedCheckoutPaymentOwnsStock reports whether an in-flight or accepted
// payment still owns the stock of this checkout.
func LinkedCheckoutPaymentOwnsStock(ctx context.Context, q *gen.Queries, checkoutID uuid.UUID) (bool, error) {
	var owns bool
	err := q.DB().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM shop_orders o
			WHERE o.checkout_session_id = $1 AND o.origin = 'ticket_cart' AND o.status = 'pending_payment'
			  AND `+fmt.Sprintf(linkedPaymentOwnsStockSQL, "o.checkout_session_id")+`
		)`, checkoutID).Scan(&owns)
	return owns, err
}

// LinkedHoldPaymentOwnsStock is the corresponding check for a reservation
// whose checkouts are already locked by the hold expiry path.
func LinkedHoldPaymentOwnsStock(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) (bool, error) {
	var owns bool
	err := q.DB().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM checkout_sessions cs JOIN shop_orders o ON o.checkout_session_id = cs.id
			WHERE cs.reservation_id = $1 AND o.origin = 'ticket_cart' AND o.status = 'pending_payment'
			  AND `+fmt.Sprintf(linkedPaymentOwnsStockSQL, "cs.id")+`
		)`, reservationID).Scan(&owns)
	return owns, err
}

// CloseLinkedShopOrderTx closes one checkout's pending shop orders. Callers
// finish ticket, hold and payment writes before calling it.
func CloseLinkedShopOrderTx(ctx context.Context, q *gen.Queries, checkoutID uuid.UUID, status string) error {
	if checkoutID == uuid.Nil {
		return nil
	}
	_, err := closeLinkedShopOrdersTx(ctx, q, []uuid.UUID{checkoutID}, uuid.Nil, status)
	return err
}

// CloseRefusedLinkedShopOrderTx is CloseLinkedShopOrderTx for a checkout whose
// payment page the provider definitively refused: the attempt refusedPayment,
// while it is still 'created', does not keep the goods. Any other payment of
// the checkout does.
func CloseRefusedLinkedShopOrderTx(ctx context.Context, q *gen.Queries, checkoutID, refusedPayment uuid.UUID, status string) error {
	if checkoutID == uuid.Nil {
		return nil
	}
	_, err := closeLinkedShopOrdersTx(ctx, q, []uuid.UUID{checkoutID}, refusedPayment, status)
	return err
}

// CloseLinkedShopOrdersOfHoldTx closes the orders of the checkout sessions
// attached to the locked reservation. It takes no ticket row locks.
func CloseLinkedShopOrdersOfHoldTx(ctx context.Context, q *gen.Queries, reservationID uuid.UUID, status string) error {
	rows, err := q.DB().Query(ctx, `SELECT id FROM checkout_sessions WHERE reservation_id = $1`, reservationID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	_, err = closeLinkedShopOrdersTx(ctx, q, ids, uuid.Nil, status)
	return err
}

func closeLinkedShopOrdersTx(ctx context.Context, q *gen.Queries, checkoutIDs []uuid.UUID, refusedPayment uuid.UUID, status string) (int, error) {
	orders, err := lockLinkedShopReleases(ctx, q, checkoutIDs, refusedPayment)
	if err != nil || len(orders) == 0 {
		return 0, err
	}
	ids := make([]uuid.UUID, len(orders))
	for i, order := range orders {
		ids[i] = order.id
	}
	if err := q.LockShopOrdersVariants(ctx, ids); err != nil {
		return 0, err
	}
	return len(orders), writeLinkedShopReleases(ctx, q, orders, status)
}

func lockLinkedShopReleases(ctx context.Context, q *gen.Queries, checkoutIDs []uuid.UUID, refusedPayment uuid.UUID) ([]linkedShopRelease, error) {
	if len(checkoutIDs) == 0 {
		return nil, nil
	}
	rows, err := q.DB().Query(ctx, `
		SELECT o.id, o.org_id
		FROM shop_orders o
		WHERE o.checkout_session_id = ANY($1::uuid[])
		  AND o.origin = 'ticket_cart' AND o.status = 'pending_payment'
		  AND NOT EXISTS (`+fmt.Sprintf(linkedPaymentsOfStockSQL, "o.checkout_session_id")+`
	  AND NOT (pi.id = $2 AND pi.state = 'created')
)
		ORDER BY o.id FOR UPDATE OF o`, checkoutIDs, refusedPayment)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (linkedShopRelease, error) {
		var order linkedShopRelease
		err := row.Scan(&order.id, &order.orgID)
		return order, err
	})
}

func writeLinkedShopReleases(ctx context.Context, q *gen.Queries, orders []linkedShopRelease, status string) error {
	for _, order := range orders {
		if _, err := q.SetShopOrderStatus(ctx, order.id, status, nil, nil); err != nil {
			return err
		}
		if err := q.JournalShopOrderHold(ctx, order.id, order.orgID, MoveRelease); err != nil {
			return err
		}
	}
	return nil
}

func appendLinkedReleaseVariants(ctx context.Context, q *gen.Queries, orders []linkedShopRelease, variantIDs []uuid.UUID, ownHold map[uuid.UUID]int) ([]uuid.UUID, error) {
	if len(orders) == 0 {
		return variantIDs, nil
	}
	ids := make([]uuid.UUID, len(orders))
	for i, order := range orders {
		ids[i] = order.id
	}
	lines, err := q.ListShopOrderItems(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, line := range lines {
		if line.VariantID != nil {
			variantIDs = append(variantIDs, *line.VariantID)
			ownHold[*line.VariantID] += int(line.Qty)
		}
	}
	return variantIDs, nil
}

// HoldHasOpenLinkedShopOrder reports whether goods bought together with the
// hold still wait for payment, so a failed release of the hold must be retried.
func HoldHasOpenLinkedShopOrder(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) (bool, error) {
	var open bool
	err := q.DB().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM shop_orders o
			JOIN checkout_sessions cs ON cs.id = o.checkout_session_id
			WHERE cs.reservation_id = $1
			  AND o.origin = 'ticket_cart' AND o.status = 'pending_payment')`, reservationID).Scan(&open)
	return open, err
}
