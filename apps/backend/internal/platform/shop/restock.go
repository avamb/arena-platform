package shop

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Restock on refund (owner decision 2026-12-15): when a paid shop order
// becomes fully refunded, the goods its sale took off the shelf go back,
// unless they already left the seller. The rules:
//
//   - only the move into StatusRefunded restocks; a partial refund keeps
//     everything sold (the buyer keeps the goods);
//   - an order whose goods were handed over (a pickup marked handed_over, a
//     parcel given to the courier or delivered: CurrentStep handed_over or
//     delivered, or shipped_at set) restocks nothing, the goods are with the
//     buyer. UndoPickupHandover clears the mark, so a corrected pickup
//     restocks again;
//   - only what a 'sale' move took is returned, so an order that never took
//     stock (late payment parked in manual_review, an imported order)
//     restocks nothing;
//   - once: one 'refund' move per order and variant (migration 0245), so a
//     replayed webhook, a sweep repair or a second projection is a no-op.
//
// It runs on the settle transaction (syncRefundsTx), after the order row
// lock, and locks the variant rows in id order like every other stock writer
// (LockShopOrderVariants), so it adds no new lock order.

// restockQueries is what restockRefundedTx needs; *gen.Queries satisfies it.
type restockQueries interface {
	LockShopOrderVariants(ctx context.Context, orderID uuid.UUID) error
	RestockRefundedShopOrder(ctx context.Context, orderID, orgID uuid.UUID) ([]gen.ShopRestockMove, error)
}

// goodsHandedOver reports whether the order's goods already left the seller.
func goodsHandedOver(o gen.ShopOrderRow) bool {
	if o.ShippedAt != nil {
		return true
	}
	switch CurrentStep(o) {
	case StepHandedOver, StepDelivered:
		return true
	}
	return false
}

// restockDue reports whether the refunded order o puts its goods back.
func restockDue(o gen.ShopOrderRow) bool {
	return o.Status == StatusRefunded && o.Source != OrderSourceShopify && !goodsHandedOver(o)
}

// restockRefundedTx puts a fully refunded order's goods back on the shelf on
// the caller's transaction (see the rules above). o is the order as just
// projected, locked by the caller. A database error fails the settle: the
// stock is part of the money transaction, never a best-effort write.
func (s *Service) restockRefundedTx(ctx context.Context, q restockQueries, o gen.ShopOrderRow) error {
	if !restockDue(o) {
		return nil
	}
	if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
		return fmt.Errorf("shop: lock the refunded order's goods: %w", err)
	}
	moved, err := q.RestockRefundedShopOrder(ctx, o.ID, o.OrgID)
	if err != nil {
		return fmt.Errorf("shop: restock the refunded order: %w", err)
	}
	if len(moved) > 0 && s.logger != nil {
		qty := int64(0)
		for _, m := range moved {
			qty += int64(m.Qty)
		}
		s.logger.Info("shop: refunded order's goods are back on the shelf",
			"order_id", o.ID.String(), "variants", len(moved), "qty", qty)
	}
	return nil
}
