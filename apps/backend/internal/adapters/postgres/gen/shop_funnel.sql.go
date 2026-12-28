// Hand-maintained typed query wrappers; follow sqlc output conventions.
// source: shop_funnel.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

const getShopFunnelProductID = `SELECT id FROM shop_products
WHERE  org_id = $1 AND slug = $2 AND status = 'active' AND deleted_at IS NULL`

// GetShopFunnelProductID finds the live, active product of the organization a
// storefront beacon names. pgx.ErrNoRows means there is none.
func (q *Queries) GetShopFunnelProductID(ctx context.Context, orgID uuid.UUID, slug string) (uuid.UUID, error) {
	var id uuid.UUID
	err := q.db.QueryRow(ctx, getShopFunnelProductID, orgID, slug).Scan(&id)
	return id, err
}

const recordShopFunnelHit = `WITH pair AS (
    SELECT (
               ($4::text = '' AND $5::text = '')
               OR EXISTS (
                   SELECT 1 FROM shop_funnel_daily
                   WHERE org_id = $1 AND day = $2 AND utm_source = $4::text AND utm_campaign = $5::text
               )
               OR (
                   SELECT count(DISTINCT (utm_source, utm_campaign))
                   FROM   shop_funnel_daily
                   WHERE  org_id = $1 AND day = $2
                     AND (utm_source <> '' OR utm_campaign <> '')
               ) < $8::bigint
           ) AS keep
), target AS (
    SELECT NULL::uuid AS product_id WHERE $9::boolean
    UNION ALL
    SELECT $10::uuid WHERE $10::uuid IS NOT NULL
)
INSERT INTO shop_funnel_daily (org_id, product_id, day, step, utm_source, utm_campaign, hits, suspect_hits)
SELECT $1, target.product_id, $2, $3::text,
       CASE WHEN keep THEN $4::text ELSE '' END,
       CASE WHEN keep THEN $5::text ELSE '' END,
       $6::bigint, $7::bigint
FROM   pair CROSS JOIN target
ON CONFLICT (org_id, day, step, product_key, utm_source, utm_campaign) DO UPDATE
   SET hits         = shop_funnel_daily.hits         + EXCLUDED.hits,
       suspect_hits = shop_funnel_daily.suspect_hits + EXCLUDED.suspect_hits`

// RecordShopFunnelHitParams is one storefront beacon. Funnel counts the step
// itself (the row without a product); ProductID, when set, counts the product's
// own row. Suspect puts the hit in suspect_hits instead of hits. MaxUTMPairs
// bounds the different utm pairs one shop keeps per day.
type RecordShopFunnelHitParams struct {
	OrgID       uuid.UUID
	Day         time.Time
	Step        string
	UTMSource   string
	UTMCampaign string
	Suspect     bool
	MaxUTMPairs int64
	Funnel      bool
	ProductID   *uuid.UUID
}

// RecordShopFunnelHit adds one hit to the shop's counters of the day, both rows
// in one statement.
func (q *Queries) RecordShopFunnelHit(ctx context.Context, p RecordShopFunnelHitParams) error {
	var hits, suspect int64 = 1, 0
	if p.Suspect {
		hits, suspect = 0, 1
	}
	_, err := q.db.Exec(ctx, recordShopFunnelHit,
		p.OrgID, p.Day, p.Step, p.UTMSource, p.UTMCampaign,
		hits, suspect, p.MaxUTMPairs, p.Funnel, p.ProductID)
	return err
}

const getShopFunnelSince = `SELECT min(day) FROM shop_funnel_daily WHERE org_id = $1`

// GetShopFunnelSince is the first day the shop has any browser counter, nil
// when it never had one.
func (q *Queries) GetShopFunnelSince(ctx context.Context, orgID uuid.UUID) (*time.Time, error) {
	var day *time.Time
	err := q.db.QueryRow(ctx, getShopFunnelSince, orgID).Scan(&day)
	return day, err
}

const listShopFunnelClientRows = `SELECT step, utm_source, utm_campaign, sum(hits)::bigint, sum(suspect_hits)::bigint
FROM   shop_funnel_daily
WHERE  org_id = $1 AND day BETWEEN $2 AND $3 AND product_id IS NULL
GROUP BY step, utm_source, utm_campaign`

// ListShopFunnelClientRows sums the browser steps of the shop over [from, to],
// one row per (step, utm pair), without the products' own counters.
func (q *Queries) ListShopFunnelClientRows(ctx context.Context, orgID uuid.UUID, from, to time.Time) ([]SalesFunnelClientRow, error) {
	rows, err := q.db.Query(ctx, listShopFunnelClientRows, orgID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SalesFunnelClientRow
	for rows.Next() {
		var r SalesFunnelClientRow
		if err := rows.Scan(&r.Step, &r.UTMSource, &r.UTMCampaign, &r.Hits, &r.SuspectHits); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const listShopFunnelServerRows = `WITH x AS (
    SELECT COALESCE(eff.a ->> 'utm_source', '')   AS utm_source,
           COALESCE(eff.a ->> 'utm_campaign', '') AS utm_campaign,
           o.currency::text AS currency,
           COALESCE(o.customer_id::text, NULLIF(lower(btrim(o.buyer_email)), ''), o.id::text)
               || '|' || ((o.created_at AT TIME ZONE $4::text)::date)::text AS buyer,
           (o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded')) AS paid,
           o.payment_intent_id IS NOT NULL AS has_intent,
           o.total - o.refunded_minor AS net
    FROM   shop_orders o
    CROSS JOIN LATERAL (
        SELECT CASE WHEN o.attribution ->> 'utm_medium' = 'fbclid'
                     AND COALESCE(o.attribution ->> 'utm_campaign', '') = ''
                     AND COALESCE(o.attribution #>> '{first,utm_campaign}', '') <> ''
                     AND lower(btrim(o.attribution #>> '{first,utm_source}')) IN
                         ('facebook', 'fb', 'instagram', 'ig', 'meta', 'facebook_ads', 'instagram_ads', 'an', 'msg')
                     AND (o.attribution #>> '{first,landed_at}')::timestamptz
                         >= (o.attribution ->> 'landed_at')::timestamptz - interval '2160 hours'
                    THEN o.attribution -> 'first' ELSE o.attribution END AS a
    ) eff
    WHERE  o.org_id = $1
      AND  o.origin = 'shop' AND o.source = 'web'
      AND  o.created_at >= $2::date - 1 AND o.created_at < $3::date + 2
      AND  (o.created_at AT TIME ZONE $4::text)::date BETWEEN $2 AND $3
)
SELECT utm_source, utm_campaign, currency,
       count(DISTINCT buyer)::bigint                                       AS started,
       (count(DISTINCT buyer) FILTER (WHERE paid OR has_intent))::bigint   AS payment_open,
       (count(DISTINCT buyer) FILTER (WHERE paid))::bigint                 AS paid,
       (count(*) FILTER (WHERE paid))::bigint                              AS paid_orders,
       COALESCE(sum(net) FILTER (WHERE paid), 0)::bigint                   AS revenue
FROM   x
GROUP BY 1, 2, 3`

// ShopFunnelServerRow is the order side of the shop funnel for one utm pair and
// currency. Started, PaymentOpen and Paid count buyers per day, PaidOrders
// counts orders.
type ShopFunnelServerRow struct {
	UTMSource   string
	UTMCampaign string
	Currency    string
	Started     int64
	PaymentOpen int64
	Paid        int64
	PaidOrders  int64
	Revenue     int64
}

// ListShopFunnelServerRows counts the storefront orders created in [from, to]
// by the clock of zone.
func (q *Queries) ListShopFunnelServerRows(ctx context.Context, orgID uuid.UUID, from, to time.Time, zone string) ([]ShopFunnelServerRow, error) {
	rows, err := q.db.Query(ctx, listShopFunnelServerRows, orgID, from, to, zone)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopFunnelServerRow
	for rows.Next() {
		var r ShopFunnelServerRow
		if err := rows.Scan(&r.UTMSource, &r.UTMCampaign, &r.Currency, &r.Started, &r.PaymentOpen,
			&r.Paid, &r.PaidOrders, &r.Revenue); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const getShopFunnelServerTotals = `WITH x AS (
    SELECT COALESCE(o.customer_id::text, NULLIF(lower(btrim(o.buyer_email)), ''), o.id::text)
               || '|' || ((o.created_at AT TIME ZONE $4::text)::date)::text AS buyer,
           (o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded')) AS paid,
           o.payment_intent_id IS NOT NULL AS has_intent
    FROM   shop_orders o
    WHERE  o.org_id = $1
      AND  o.origin = 'shop' AND o.source = 'web'
      AND  o.created_at >= $2::date - 1 AND o.created_at < $3::date + 2
      AND  (o.created_at AT TIME ZONE $4::text)::date BETWEEN $2 AND $3
)
SELECT count(DISTINCT buyer)::bigint,
       (count(DISTINCT buyer) FILTER (WHERE paid OR has_intent))::bigint,
       (count(DISTINCT buyer) FILTER (WHERE paid))::bigint
FROM   x`

// ShopFunnelServerTotals are the buyers of the whole window, each counted once
// a day.
type ShopFunnelServerTotals struct {
	Started     int64
	PaymentOpen int64
	Paid        int64
}

// GetShopFunnelServerTotals counts the buyers of the window once, whatever
// sources and currencies they appear under.
func (q *Queries) GetShopFunnelServerTotals(ctx context.Context, orgID uuid.UUID, from, to time.Time, zone string) (ShopFunnelServerTotals, error) {
	var t ShopFunnelServerTotals
	err := q.db.QueryRow(ctx, getShopFunnelServerTotals, orgID, from, to, zone).Scan(&t.Started, &t.PaymentOpen, &t.Paid)
	return t, err
}

const listShopFunnelProducts = `WITH seen AS (
    SELECT product_id,
           COALESCE(sum(hits) FILTER (WHERE step = 'product_view'), 0)::bigint AS views,
           COALESCE(sum(hits) FILTER (WHERE step = 'add_to_cart'), 0)::bigint  AS carts
    FROM   shop_funnel_daily
    WHERE  org_id = $1 AND day BETWEEN $2 AND $3 AND product_id IS NOT NULL
    GROUP BY product_id
), sold AS (
    SELECT v.product_id, count(DISTINCT o.id)::bigint AS paid
    FROM   shop_orders o
    JOIN   shop_order_items i ON i.order_id = o.id
    JOIN   shop_variants v    ON v.id = i.variant_id
    WHERE  o.org_id = $1
      AND  o.origin = 'shop' AND o.source = 'web'
      AND  o.created_at >= $2::date - 1 AND o.created_at < $3::date + 2
      AND  (o.created_at AT TIME ZONE $4::text)::date BETWEEN $2 AND $3
      AND  o.status IN ('paid', 'shipped', 'partially_refunded', 'refunded')
    GROUP BY v.product_id
)
SELECT p.id, p.slug, p.title,
       COALESCE(seen.views, 0)::bigint AS views,
       COALESCE(seen.carts, 0)::bigint AS carts,
       COALESCE(sold.paid, 0)::bigint  AS paid
FROM   shop_products p
LEFT JOIN seen ON seen.product_id = p.id
LEFT JOIN sold ON sold.product_id = p.id
WHERE  p.org_id = $1
  AND  (seen.views > 0 OR seen.carts > 0 OR sold.paid > 0)
ORDER BY 4 DESC, 5 DESC, 6 DESC, p.title, p.id
LIMIT  $5`

// ShopFunnelProductRow is what one product did in the window.
type ShopFunnelProductRow struct {
	ProductID uuid.UUID
	Slug      string
	Title     string
	Views     int64
	Carts     int64
	Paid      int64
}

// ListShopFunnelProducts lists at most limit products viewed, put in a cart or
// bought in [from, to], the most viewed first, deleted ones included.
func (q *Queries) ListShopFunnelProducts(ctx context.Context, orgID uuid.UUID, from, to time.Time, zone string, limit int32) ([]ShopFunnelProductRow, error) {
	rows, err := q.db.Query(ctx, listShopFunnelProducts, orgID, from, to, zone, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShopFunnelProductRow
	for rows.Next() {
		var r ShopFunnelProductRow
		if err := rows.Scan(&r.ProductID, &r.Slug, &r.Title, &r.Views, &r.Carts, &r.Paid); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
