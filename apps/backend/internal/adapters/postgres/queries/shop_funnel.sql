-- shop_funnel.sql: the sales funnel of an organization's merchandise shop.
-- Table shop_funnel_daily comes from migration 0270.
--
-- The storefront beacon writes counter rows without any visitor data; the
-- organizer's read adds order_created, payment_open and paid straight from
-- shop_orders. The numbers are an organizer's guide, not proof for an ad
-- account.

-- name: GetShopFunnelProductID :one
-- GetShopFunnelProductID finds the product a storefront beacon names: live,
-- active and of organization $1.
SELECT id FROM shop_products
WHERE  org_id = $1 AND slug = $2 AND status = 'active' AND deleted_at IS NULL;

-- name: RecordShopFunnelHit :exec
-- RecordShopFunnelHit adds one hit ($6 hits, $7 suspect hits: exactly one of
-- them is 1) to the funnel row of the step (product_id NULL, when $9) and to the
-- row of product $10 (when it is not NULL), in one statement. A utm pair that is
-- new for the shop on that day is kept only while the day holds fewer than $8
-- different pairs; past that the hit is counted under empty utm values, so a
-- caller inventing campaigns cannot grow the table. The cap is approximate under
-- concurrency: a bound, not a quota.
WITH pair AS (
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
       suspect_hits = shop_funnel_daily.suspect_hits + EXCLUDED.suspect_hits;

-- name: GetShopFunnelSince :one
-- GetShopFunnelSince is the first day the shop has any browser counter, NULL
-- when it never had one.
SELECT min(day) FROM shop_funnel_daily WHERE org_id = $1;

-- name: ListShopFunnelClientRows :many
-- ListShopFunnelClientRows sums the browser steps of the shop over [$2, $3], one
-- row per (step, utm pair). Only the product_id NULL rows are steps of the
-- funnel; the rows with a product are the products' own counters.
SELECT step, utm_source, utm_campaign, sum(hits)::bigint, sum(suspect_hits)::bigint
FROM   shop_funnel_daily
WHERE  org_id = $1 AND day BETWEEN $2 AND $3 AND product_id IS NULL
GROUP BY step, utm_source, utm_campaign;

-- name: ListShopFunnelServerRows :many
-- ListShopFunnelServerRows counts the server steps of the storefront orders
-- (origin 'shop', source 'web': no Shopify import, no subscription charge, no
-- goods sold with tickets) created in [$2, $3] by the clock of zone $4, one row
-- per (utm pair, currency). The steps count BUYERS per day, not attempts: a buyer
-- is the customer of the order, else its e-mail, else the order itself.
--   started       an order was placed
--   payment_open  the order has a payment page (payment_intent_id is written only
--                 after the provider opened one), or was paid without one (free)
--   paid          the order is paid, shipped or refunded (one parked in manual_review
--                 is not counted, as in the ads report)
--   paid_orders   the paid orders themselves, a buyer's second one included
--   revenue       total - refunded_minor of the paid orders, minor units
-- The labels follow the read-time rule of metaconnect.orderGroupsSQL (eff): a
-- bare fbclid last touch gives way to a Meta campaign first touch at most 90 days
-- older. The created_at bounds are slack by a day each way so shop_orders_org_idx
-- can be used; the zone-aware date test is the exact one.
WITH x AS (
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
GROUP BY 1, 2, 3;

-- name: GetShopFunnelServerTotals :one
-- GetShopFunnelServerTotals is the same buyers as ListShopFunnelServerRows
-- counted ONCE over the whole window: summing the grouped rows would count a
-- buyer again for every source and currency they appear under.
WITH x AS (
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
FROM   x;

-- name: ListShopFunnelProducts :many
-- ListShopFunnelProducts lists at most $5 products that were viewed, put in a
-- cart or bought in the window, the most viewed first: the browser counters of
-- the product and the distinct paid orders that contain it (any variant). A
-- deleted product keeps its row, so it is named here too.
WITH seen AS (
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
LIMIT  $5;
