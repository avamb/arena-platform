package delivery

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
)

// Only the buyer's delivery job carries the order, once per letter. Match
// the session as well as the checkout because a tour can have several dates.
func loadEventPickup(ctx context.Context, q *gen.Queries, jobID uuid.UUID) (*templates.EventPickup, error) {
	var id, org uuid.UUID
	var location string
	// Offers in migration 0239 have no pickup_text yet. A missing key
	// leaves the localized default in the template.
	err := q.DB().QueryRow(ctx, `
 SELECT so.id, so.org_id, COALESCE((
   SELECT NULLIF(btrim(to_jsonb(offer)->>'pickup_text'), '')
   FROM shop_order_items i
   JOIN shop_variants v ON v.id=i.variant_id
   JOIN event_shop_offers offer ON offer.product_id=v.product_id
     AND offer.event_id=s.event_id AND offer.org_id=so.org_id
   WHERE i.order_id=so.id AND NULLIF(btrim(to_jsonb(offer)->>'pickup_text'), '') IS NOT NULL
   ORDER BY i.ordinal LIMIT 1
 ), '')
 FROM delivery_jobs j
 JOIN tickets t ON t.id=j.ticket_id
 JOIN sessions s ON s.id=t.session_id
 JOIN shop_orders so ON so.checkout_session_id=t.checkout_session_id
   AND so.pickup_session_id=t.session_id AND so.ticket_order_id=t.order_id
 WHERE j.id=$1 AND so.origin='ticket_cart' AND so.status='paid'
   AND lower(so.buyer_email)=lower(COALESCE(NULLIF(j.recipient_email,''),t.holder_email))`, jobID).Scan(&id, &org, &location)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o, err := q.GetShopOrder(ctx, id, org)
	if err != nil {
		return nil, err
	}
	items, err := q.ListShopOrderItems(ctx, []uuid.UUID{id})
	if err != nil {
		return nil, err
	}
	data := buildShopOrderData(o, items, "")
	if data.LetterLines, err = shopLetterLines(ctx, q, org); err != nil {
		return nil, err
	}
	return &templates.EventPickup{Order: data, Location: location,
		TotalMinor: o.Total, Currency: o.Currency}, nil
}
