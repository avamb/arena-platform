package disputes

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// sharedShopOrder joins a product order to the exact attempt that paid for it.
// A checkout can have several attempts or several pickup sessions.
const sharedShopOrder = `so.payment_intent_id = pi.id AND so.org_id = pi.org_id
	AND so.checkout_session_id = pi.checkout_session_id AND so.origin = 'ticket_cart'
	AND pi.provider = 'allpay' AND pi.shop_amount > 0`

type ShopOrderFacts struct {
	ID                            uuid.UUID
	Number                        int64
	Status, Currency, Fulfillment string
	Total, Refunded               int64
	PickupAt                      time.Time
	PickupTimezone                string
	HandedOverAt                  *time.Time
	Lines                         []ShopLineFacts
}

type ShopLineFacts struct {
	Product, Variant string
	Quantity         int
	Total            int64
}

func collectShopOrders(ctx context.Context, q querier, d Dispute, f *Facts) error {
	err := collectRows(ctx, q, `SELECT so.id, so.number, so.status, so.currency, so.total, so.refunded_minor,
			COALESCE(so.fulfillment_step, ''), so.shipped_at, s.start_at, COALESCE(v.timezone, '')
		FROM payment_intents pi
		JOIN shop_orders so ON `+sharedShopOrder+`
		JOIN sessions s ON s.id = so.pickup_session_id
		LEFT JOIN venues v ON v.id = s.venue_id
		WHERE pi.id = $1 AND pi.org_id = $2
		ORDER BY so.number`, []any{*d.PaymentIntentID, d.OrgID}, func(rows pgx.Rows) error {
		var so ShopOrderFacts
		if err := rows.Scan(&so.ID, &so.Number, &so.Status, &so.Currency, &so.Total, &so.Refunded,
			&so.Fulfillment, &so.HandedOverAt, &so.PickupAt, &so.PickupTimezone); err != nil {
			return err
		}
		f.ShopOrders = append(f.ShopOrders, so)
		return nil
	})
	if err != nil {
		return fmt.Errorf("disputes: product orders: %w", err)
	}
	for i := range f.ShopOrders {
		so := &f.ShopOrders[i]
		err := collectRows(ctx, q, `SELECT product_title, variant_title, qty, total_minor
			FROM shop_order_items WHERE order_id = $1 ORDER BY ordinal`, []any{so.ID}, func(rows pgx.Rows) error {
			var line ShopLineFacts
			if err := rows.Scan(&line.Product, &line.Variant, &line.Quantity, &line.Total); err != nil {
				return err
			}
			so.Lines = append(so.Lines, line)
			return nil
		})
		if err != nil {
			return fmt.Errorf("disputes: product order lines: %w", err)
		}
	}
	return nil
}

func writeShopOrders(r *report, f Facts) {
	for _, so := range f.ShopOrders {
		l := r.lbl
		r.heading(fmt.Sprintf(l.get("shop_order"), so.Number))
		r.kv([][2]string{
			{l.get("order_status"), so.Status},
			{l.get("total"), money(so.Total, so.Currency)},
			{l.get("shop_refunded"), money(so.Refunded, so.Currency)},
			{l.get("shop_pickup"), fmtTime(so.PickupAt, so.PickupTimezone) + tzSuffix(so.PickupTimezone)},
			{l.get("shop_fulfillment"), so.Fulfillment},
			{l.get("shop_handed_over"), fmtTimePtr(so.HandedOverAt, so.PickupTimezone)},
		})
		var lines [][]string
		for _, line := range so.Lines {
			lines = append(lines, []string{
				strings.Join(nonEmpty(line.Product, line.Variant), " / "),
				fmt.Sprint(line.Quantity), money(line.Total, so.Currency),
			})
		}
		if len(lines) > 0 {
			r.table([]string{l.get("shop_product"), l.get("shop_quantity"), l.get("total")},
				[]float64{0.55, 0.18, 0.27}, lines)
		}
	}
}
