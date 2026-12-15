package horders

// goods.go — the goods bought with the tickets of an order (spec 71): the
// linked shop orders of a ticket cart and the later top-ups. The organizer's
// card and list show them beside the tickets. Ticket amounts are not touched:
// goods carry their own total and their own refunded sum.

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
)

// listOrderGoodsSQL names one row per linked shop order. A cart order is part
// of the purchase while its payment is open; anything else only once it was
// paid (it stays listed after a refund). The pickup text comes from the event
// offer of the first line that has one; to_jsonb keeps the query valid while
// event_shop_offers has no pickup_text column.
const listOrderGoodsSQL = `
WITH linked AS (
    SELECT o.id AS ticket_order, so.id
    FROM orders o
    JOIN shop_orders so ON so.checkout_session_id = o.checkout_session_id
         AND so.org_id = o.org_id AND so.origin = 'ticket_cart'
    WHERE o.id = ANY($1) AND o.org_id = $2
      AND (so.paid_at IS NOT NULL OR so.status IN ('pending_payment', 'manual_review'))
    UNION ALL
    SELECT o.id, so.id
    FROM orders o
    JOIN shop_orders so ON so.ticket_order_id = o.id
         AND so.org_id = o.org_id AND so.origin = 'ticket_topup'
    WHERE o.id = ANY($1) AND o.org_id = $2 AND so.paid_at IS NOT NULL
)
SELECT l.ticket_order, so.id, so.number, so.status, so.currency, so.total, so.refunded_minor,
       COALESCE((
           SELECT NULLIF(btrim(to_jsonb(offer)->>'pickup_text'), '')
           FROM shop_order_items i
           JOIN shop_variants v ON v.id = i.variant_id
           JOIN sessions s ON s.id = so.pickup_session_id
           JOIN event_shop_offers offer ON offer.product_id = v.product_id
                AND offer.event_id = s.event_id AND offer.org_id = so.org_id
           WHERE i.order_id = so.id AND NULLIF(btrim(to_jsonb(offer)->>'pickup_text'), '') IS NOT NULL
           ORDER BY i.ordinal LIMIT 1
       ), '')
FROM linked l
JOIN shop_orders so ON so.id = l.id
ORDER BY so.number`

// orderGoods returns, per ticket order id, the `goods` array of the order.
// Every requested order has an entry (empty when nothing was bought with it).
// A failed lookup leaves the arrays empty and is logged: the card still renders.
func (h *Handler) orderGoods(ctx context.Context, orgID uuid.UUID, ids []uuid.UUID) map[uuid.UUID][]map[string]any {
	out := make(map[uuid.UUID][]map[string]any, len(ids))
	for _, id := range ids {
		out[id] = []map[string]any{}
	}
	db := h.queries.DB()
	if db == nil || len(ids) == 0 {
		return out
	}
	fail := func(err error) map[uuid.UUID][]map[string]any {
		h.logger.Warn("horders: order goods lookup failed", slog.Any("error", err))
		for _, id := range ids {
			out[id] = []map[string]any{}
		}
		return out
	}

	rows, err := db.Query(ctx, listOrderGoodsSQL, ids, orgID)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	type link struct {
		ticketOrder, shopOrder uuid.UUID
		entry                  map[string]any
	}
	var links []link
	for rows.Next() {
		var (
			ticketOrder, shopOrder   uuid.UUID
			number, total, refunded  int64
			status, currency, pickup string
		)
		if err := rows.Scan(&ticketOrder, &shopOrder, &number, &status, &currency, &total, &refunded, &pickup); err != nil {
			return fail(err)
		}
		links = append(links, link{ticketOrder, shopOrder, map[string]any{
			"id":             shopOrder.String(),
			"number":         number,
			"status":         status,
			"currency":       currency,
			"total":          total,
			"refunded_minor": refunded,
			"pickup_text":    pickup,
			"items":          []map[string]any{},
		}})
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if len(links) == 0 {
		return out
	}

	shopIDs := make([]uuid.UUID, len(links))
	for i, l := range links {
		shopIDs[i] = l.shopOrder
	}
	items, err := h.queries.ListShopOrderItems(ctx, shopIDs)
	if err != nil {
		return fail(err)
	}
	lines := map[uuid.UUID][]map[string]any{}
	for _, it := range items {
		lines[it.OrderID] = append(lines[it.OrderID], map[string]any{
			"product_title": it.ProductTitle,
			"variant_title": it.VariantTitle,
			"qty":           it.Qty,
			"unit_price":    it.UnitPriceMinor,
			"total":         it.TotalMinor,
		})
	}
	for _, l := range links {
		if found := lines[l.shopOrder]; found != nil {
			l.entry["items"] = found
		}
		out[l.ticketOrder] = append(out[l.ticketOrder], l.entry)
	}
	return out
}
