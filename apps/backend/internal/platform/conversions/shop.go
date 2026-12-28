package conversions

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
)

// EventShopOrderPaid is the outbox event of a paid merchandise shop order
// (shop.EventOrderPaid; the aggregate is the shop order).
const EventShopOrderPaid = "v1.shop.order.paid"

// ShopOrderData is a paid shop order as its Purchase needs it. Products carry
// the product slug as ID, the id the storefront's browser pixel sends.
type ShopOrderData struct {
	OrderData
	// Consent is the buyer's tracking answer: nil when the storefront sent
	// none. Contacts leave the platform only with an explicit yes; an explicit
	// no stops the conversion.
	Consent *bool
}

// ShopEventID is the event id of a shop order's Purchase. The storefront's
// pixel sends exactly this eventID (apps/shop-page/src/lib/pixel.ts), so Meta
// counts the two copies once.
func ShopEventID(number string) string { return "order-" + number }

// EnqueueShop queues the one Meta delivery of a paid storefront order. Nothing
// is queued for an order that is not a web order of the shop itself (goods
// bought with tickets are inside the ticket order's Purchase; subscriptions,
// top-ups and imported orders are not sent), for a free order, without a stored
// buyer context or while Meta is not ready (the rule of Enqueue). Idempotent.
func (s *PGStore) EnqueueShop(ctx context.Context, shopOrderID uuid.UUID) error {
	_, err := s.pool.Exec(ctx, enqueueShopSQL, shopOrderID, s.connectionOn())
	return err
}

// enqueueShopSQL takes the shop order and whether the Meta connection is read.
const enqueueShopSQL = `
		INSERT INTO conversion_deliveries (shop_order_id, org_id, provider, kind)
		SELECT o.id, o.org_id, 'meta', 'purchase'
		  FROM shop_orders o
		  JOIN shop_order_buyer_contexts bc ON bc.order_id = o.id AND bc.context <> '{}'::jsonb
		  LEFT JOIN org_conversion_settings st ON st.org_id = o.org_id
		 WHERE o.id = $1
		   AND o.origin = 'shop' AND o.source = 'web'
		   AND o.total > 0 AND o.paid_at IS NOT NULL
		   AND ((COALESCE(st.meta_pixel_id, '') <> '' AND COALESCE(st.meta_capi_token, '') <> '')
		        OR ($2::boolean AND EXISTS (
		              SELECT 1
		                FROM org_meta_connections c
		                JOIN org_meta_assets a ON a.org_id = c.org_id AND a.kind = 'dataset' AND a.selected AND NOT a.hidden
		               WHERE c.org_id = o.org_id AND c.status = 'active' AND c.access_token_enc IS NOT NULL)))
		ON CONFLICT (shop_order_id, provider, kind) WHERE shop_order_id IS NOT NULL DO NOTHING`

// ShopOrder loads the paid shop order, its lines and its stored buyer context.
// The amounts are those of the purchase, whatever was refunded since.
func (s *PGStore) ShopOrder(ctx context.Context, shopOrderID uuid.UUID) (ShopOrderData, error) {
	var od ShopOrderData
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT o.number::text, o.total, o.currency, o.buyer_email, o.buyer_phone, o.buyer_name,
		       COALESCE(bc.context, '{}'::jsonb), bc.tracking_consent
		  FROM shop_orders o
		  LEFT JOIN shop_order_buyer_contexts bc ON bc.order_id = o.id
		 WHERE o.id = $1`, shopOrderID).
		Scan(&od.Number, &od.Total, &od.Currency, &od.Email, &od.Phone, &od.Name, &raw, &od.Consent)
	if err != nil {
		return ShopOrderData{}, err
	}
	_ = json.Unmarshal(raw, &od.Context)
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(p.slug, i.variant_id::text, i.id::text), i.product_title, i.qty,
		       i.unit_price_minor, i.total_minor
		  FROM shop_order_items i
		  LEFT JOIN shop_variants v ON v.id = i.variant_id
		  LEFT JOIN shop_products p ON p.id = v.product_id
		 WHERE i.order_id = $1
		 ORDER BY i.ordinal`, shopOrderID)
	if err != nil {
		return ShopOrderData{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var line OrderProduct
		if err := rows.Scan(&line.ID, &line.Title, &line.Quantity, &line.UnitPrice, &line.Total); err != nil {
			return ShopOrderData{}, err
		}
		// Not addProduct: the order's total already holds its lines.
		od.Products = append(od.Products, line)
	}
	return od, rows.Err()
}

// forgetShopContextSQL is forgetContextSQL for a shop order's delivery.
const forgetShopContextSQL = `
	UPDATE shop_order_buyer_contexts bc
	   SET context = '{}'::jsonb
	 WHERE bc.order_id = (SELECT shop_order_id FROM conversion_deliveries WHERE id = $1)
	   AND bc.context <> '{}'::jsonb
	   AND NOT EXISTS (SELECT 1 FROM conversion_deliveries d
	                    WHERE d.shop_order_id = bc.order_id AND d.status = 'pending')`

// shopPurchase builds the Purchase of a shop order. The buyer's contacts are
// in it only with an explicit yes to tracking; what the browser itself showed
// (fbp, fbc, IP, User-Agent) always is, as in the pixel's own request.
func shopPurchase(d Delivery, od ShopOrderData) Purchase {
	p := Purchase{
		OrderID:     ShopEventID(od.Number),
		OrderNumber: od.Number,
		Value:       money.MajorScale(od.Total, money.ScaleFor(od.Currency)),
		Currency:    od.Currency,
		EventTime:   d.CreatedAt,
		Context:     od.Context,
		Items:       purchaseItems(od.OrderData),
	}
	if od.Consent != nil && *od.Consent {
		p.Email, p.Phone, p.Name = od.Email, od.Phone, od.Name
	}
	return p
}

// handleShopOrder sends the Purchase of one shop order to Meta. It is a real
// order, so the settings' Meta test event code is never used.
func handleShopOrder(ctx context.Context, store Store, senders Senders, logger *slog.Logger, d Delivery, st Settings,
	skip func(string), retry func(string, bool), sent func()) {
	if d.Provider != "meta" {
		skip("unknown_provider")
		return
	}
	od, err := store.ShopOrder(ctx, *d.ShopOrderID)
	if err != nil {
		retry("shop order: "+err.Error(), false)
		return
	}
	if od.Consent != nil && !*od.Consent {
		skip("no_consent")
		return
	}
	if od.Context == (BuyerContext{}) {
		skip("no_context") // emptied since (retention, an erased buyer): nothing to match on
		return
	}
	if st.MetaErr != nil {
		retry("settings: "+st.MetaErr.Error(), false)
		return
	}
	if !st.MetaReady() {
		skip("not_configured")
		return
	}
	if err := senders.Meta.Send(ctx, st.MetaPixelID, st.MetaCAPIToken, "", shopPurchase(d, od)); err != nil {
		permanent := IsPermanent(err)
		if st.MetaTokenSource == TokenSourceConnection {
			permanent = reportConnectionError(ctx, store, logger, d, err) || permanent
		}
		retry(err.Error(), permanent)
		return
	}
	sent()
}
