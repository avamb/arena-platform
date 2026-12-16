package mytickets

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// GoodsOrder is a paid shop order bought for a ticket order, in the cart or
// as a later top-up.
type GoodsOrder struct {
	ID uuid.UUID
	// Status is the shop order's money status; Step its fulfillment step
	// ("" when none).
	Status, Step string
	Total        int64
	Currency     string
	// PickupLocation is the organizer's pickup text of the offer, "" for the
	// default (collect at the session).
	PickupLocation string
	Items          []gen.ShopOrderItemRow
}

// attachGoods fills Goods of the listed orders. Only shop orders of the
// session's organization and buyer address that hang on those ticket orders
// are read.
func (s *Service) attachGoods(ctx context.Context, sess Session, pattern string, orders []Order) error {
	ids := make([]uuid.UUID, len(orders))
	for i := range orders {
		ids[i] = orders[i].ID
	}
	// to_jsonb: event_shop_offers has no pickup_text column yet (as in the
	// ticket e-mail).
	rows, err := s.pool.Query(ctx, `
		SELECT so.ticket_order_id, so.id, so.status, COALESCE(so.fulfillment_step, ''), so.total, so.currency,
		       COALESCE((
		           SELECT NULLIF(btrim(to_jsonb(offer)->>'pickup_text'), '')
		           FROM   shop_order_items i
		           JOIN   shop_variants v ON v.id = i.variant_id
		           JOIN   sessions ps ON ps.id = so.pickup_session_id
		           JOIN   event_shop_offers offer ON offer.product_id = v.product_id
		             AND  offer.event_id = ps.event_id AND offer.org_id = so.org_id
		           WHERE  i.order_id = so.id AND NULLIF(btrim(to_jsonb(offer)->>'pickup_text'), '') IS NOT NULL
		           ORDER  BY i.ordinal LIMIT 1
		       ), '')
		FROM   shop_orders so
		WHERE  so.ticket_order_id = ANY($1) AND so.org_id = $2 AND so.buyer_email ILIKE $3
		  AND  so.origin IN ('ticket_cart', 'ticket_topup') AND so.paid_at IS NOT NULL
		ORDER  BY so.paid_at, so.id`, ids, sess.OrgID, pattern)
	if err != nil {
		return err
	}
	defer rows.Close()
	byOrder := map[uuid.UUID][]GoodsOrder{}
	var goodsIDs []uuid.UUID
	for rows.Next() {
		var orderID uuid.UUID
		var g GoodsOrder
		if err := rows.Scan(&orderID, &g.ID, &g.Status, &g.Step, &g.Total, &g.Currency, &g.PickupLocation); err != nil {
			return err
		}
		byOrder[orderID] = append(byOrder[orderID], g)
		goodsIDs = append(goodsIDs, g.ID)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	if len(goodsIDs) == 0 {
		return nil
	}
	items, err := gen.New(s.pool).ListShopOrderItems(ctx, goodsIDs)
	if err != nil {
		return err
	}
	byGoods := map[uuid.UUID][]gen.ShopOrderItemRow{}
	for _, it := range items {
		byGoods[it.OrderID] = append(byGoods[it.OrderID], it)
	}
	for i := range orders {
		orders[i].Goods = byOrder[orders[i].ID]
		for j := range orders[i].Goods {
			orders[i].Goods[j].Items = byGoods[orders[i].Goods[j].ID]
		}
	}
	return nil
}
