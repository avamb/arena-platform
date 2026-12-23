-- session_summary.sql — read-only aggregates behind the one-screen session
-- overview (GET /v1/organizations/{org_id}/sessions/{session_id}/summary) and
-- the event overview (GET .../events/{event_id}/summary, EC-06).
--
-- Every aggregate takes the SET of session ids it runs over — one id for the
-- session summary, every session of the event for the event summary — and
-- tags each row with its session_id. horders folds the rows with ONE
-- assembly for both screens, so the two can never drift. No query returns
-- buyer data.

-- name: GetSessionSummaryHeader :one
SELECT s.id, s.event_id, e.org_id, e.name AS event_name, s.start_at,
       s.status, s.capacity_total, s.seating_plan_version_id,
       v.name AS venue_name, v.timezone AS venue_timezone
FROM      sessions s
JOIN      events   e ON e.id = s.event_id
LEFT JOIN venues   v ON v.id = s.venue_id
WHERE  s.id = $1
  AND  e.org_id = $2
  AND  s.deleted_at IS NULL
  AND  e.deleted_at IS NULL;

-- name: GetEventSummaryHeader :one
SELECT e.id, e.org_id, e.name, e.status, e.first_session_at, e.last_session_at
FROM   events e
WHERE  e.id = $1
  AND  e.org_id = $2
  AND  e.deleted_at IS NULL;

-- name: ListEventSummarySessions :many
-- Every session of the event that still exists, cancelled ones included: a
-- cancelled session may carry refunded orders the event total must show.
SELECT s.id, s.start_at, s.end_at, s.status, s.capacity_total,
       s.seating_plan_version_id, v.name AS venue_name, v.timezone AS venue_timezone
FROM      sessions s
LEFT JOIN venues   v ON v.id = s.venue_id
WHERE  s.event_id = $1
  AND  s.deleted_at IS NULL
ORDER  BY s.start_at, s.id;

-- name: ListEventSummaryHeaders :many
-- The batch form of GetEventSummaryHeader: the events of the list that exist
-- in the organization. An id of another organization or an unknown one is
-- simply absent from the result.
SELECT e.id, e.org_id, e.name, e.status, e.first_session_at, e.last_session_at
FROM   events e
WHERE  e.id = ANY($1::uuid[])
  AND  e.org_id = $2
  AND  e.deleted_at IS NULL;

-- name: ListEventSummarySessionIDs :many
-- (event, session) pairs for a batch of events, the same sessions
-- ListEventSummarySessions returns for one: every non-deleted one, cancelled
-- included. The organization is checked again here so the batch can never
-- widen past it.
SELECT s.event_id, s.id
FROM   sessions s
JOIN   events   e ON e.id = s.event_id
WHERE  s.event_id = ANY($1::uuid[])
  AND  e.org_id = $2
  AND  e.deleted_at IS NULL
  AND  s.deleted_at IS NULL
ORDER  BY s.event_id, s.start_at, s.id;

-- name: ListSessionSummaryPlaces :many
-- One row per (session, category, kind). sold_upstream is the part of `sold`
-- that was sold in the system the session was imported from: a 'sold' row
-- with no reservation behind it has no ticket and no order in arena.
SELECT ss.session_id, ss.tier_id, ss.kind,
       count(*) FILTER (WHERE ss.status = 'available')   AS available,
       count(*) FILTER (WHERE ss.status = 'held')        AS held,
       count(*) FILTER (WHERE ss.status = 'sold')        AS sold,
       count(*) FILTER (WHERE ss.status = 'sold' AND ss.reservation_id IS NULL) AS sold_upstream,
       count(*) FILTER (WHERE ss.status = 'unavailable') AS unavailable
FROM   session_seats ss
WHERE  ss.session_id = ANY($1::uuid[])
GROUP  BY ss.session_id, ss.tier_id, ss.kind;

-- name: ListSessionSummaryTiers :many
-- Money per category comes from order_items.total — what the buyer paid for
-- that unit after its share of the discount and of the service charge —
-- never from today's list price.
SELECT tt.session_id, tt.id, tt.name, tt.price_amount, tt.currency, tt.capacity,
       tt.is_open, tt.sort_order,
       COALESCE(sales.items, 0)   AS paid_items,
       COALESCE(sales.revenue, 0)::bigint AS paid_revenue
FROM   ticket_tiers tt
LEFT JOIN (
    SELECT oi.tier_id, count(*) AS items, sum(oi.total) AS revenue
    FROM   order_items oi
    JOIN   orders o ON o.id = oi.order_id
    WHERE  o.session_id = ANY($1::uuid[])
      AND  o.status IN ('paid', 'partially_refunded', 'refunded')
      AND  NOT o.is_test
    GROUP  BY oi.tier_id
) sales ON sales.tier_id = tt.id
WHERE  tt.session_id = ANY($1::uuid[])
  AND  tt.deleted_at IS NULL
ORDER  BY tt.session_id, tt.sort_order, tt.name;

-- name: ListSessionSummaryOrders :many
SELECT o.session_id, o.status, o.source, o.currency,
       count(*)                     AS orders,
       COALESCE(sum(o.subtotal), 0)::bigint AS subtotal,
       COALESCE(sum(o.discount), 0)::bigint AS discount,
       COALESCE(sum(o.charge), 0)::bigint   AS charge,
       COALESCE(sum(o.total), 0)::bigint    AS total
FROM   orders o
WHERE  o.session_id = ANY($1::uuid[])
  AND  NOT o.is_test
  AND  NOT (o.source = 'public_feed' AND o.buyer_email IS NULL
            AND o.status IN ('pending_payment', 'expired', 'cancelled', 'abandoned'))
GROUP  BY o.session_id, o.status, o.source, o.currency;

-- name: ListSessionSummaryTickets :many
-- A session without tickets has no row; the assembly reads zeros for it.
SELECT t.session_id,
       count(*) FILTER (WHERE t.status = 'active')      AS active,
       count(*) FILTER (WHERE t.status = 'cancelled')   AS cancelled,
       count(*) FILTER (WHERE t.status = 'transferred') AS transferred,
       count(*) FILTER (WHERE t.status = 'active' AND t.used_at IS NOT NULL) AS used,
       count(*) FILTER (WHERE t.status = 'active' AND t.complimentary_issuance_id IS NOT NULL) AS complimentary
FROM   tickets t
WHERE  t.session_id = ANY($1::uuid[])
GROUP  BY t.session_id;

-- name: ListSessionSummaryRefunds :many
-- A refund reaches its session through the order it names, the ticket it
-- names, or — a provider refund older than migration 0102 — the checkout
-- session of its payment intent. `origin` keeps the "Refer a friend" cashback
-- (referral_cashback, spec 52) apart: it is money returned to a referrer, not
-- a refund to a buyer, and the assembly shows it on its own line.
-- Only refunds of orders that were paid count (the rule of
-- ListSessionSummarySources): the late-payment refund of an expired or
-- cancelled order returns money the summary never counted as sold, and
-- counting it would drive the net below zero.
SELECT COALESCE(ro.session_id, rt.session_id, po.session_id) AS session_id,
       r.settlement, r.state, r.currency, r.origin,
       count(*)                   AS refunds,
       COALESCE(sum(r.amount), 0)::bigint AS amount
FROM   refunds r
LEFT JOIN orders          ro ON ro.id = r.order_id
LEFT JOIN tickets         rt ON rt.id = r.ticket_id
LEFT JOIN orders          tro ON tro.id = rt.order_id
LEFT JOIN payment_intents pi ON pi.id = r.payment_intent_id
LEFT JOIN orders          po ON po.checkout_session_id = pi.checkout_session_id
WHERE  COALESCE(ro.session_id, rt.session_id, po.session_id) = ANY($1::uuid[])
  AND  r.shop_order_id IS NULL
  AND  COALESCE(ro.status, tro.status, po.status) IN ('paid', 'partially_refunded', 'refunded')
  AND  r.shop_order_id IS NULL
  AND  NOT COALESCE(ro.is_test, tro.is_test, po.is_test, false)
GROUP  BY COALESCE(ro.session_id, rt.session_id, po.session_id), r.settlement, r.state, r.currency, r.origin;

-- name: ListSessionSummaryPromos :many
-- Which promo codes the paid orders of these sessions used and what they
-- cost. `orders` counts the paid orders carrying the code; `redemptions`
-- counts the promo_code_redemptions rows recorded for them (one per order
-- since migration 0108, so it is at most `orders` — a widget order paid
-- before 2026-09-22 has none).
SELECT o.session_id, p.id AS promo_code_id, p.code, o.currency,
       count(*)::bigint                     AS orders,
       count(r.id)::bigint                  AS redemptions,
       COALESCE(sum(o.discount), 0)::bigint AS discount
FROM   orders o
JOIN   promo_codes p ON p.id = o.promo_code_id
LEFT JOIN promo_code_redemptions r ON r.order_id = o.id AND r.promo_code_id = p.id
WHERE  o.session_id = ANY($1::uuid[])
  AND  o.status IN ('paid', 'partially_refunded', 'refunded')
  AND  NOT o.is_test
GROUP  BY o.session_id, p.id, p.code, o.currency;

-- name: ListSessionSummaryComplimentary :many
-- Invitations, whichever way they were issued: orders written with
-- source='complimentary' (the gateway's CREATE_ORDER_EXT `complimentary`
-- flag) and tickets of the admin complimentary flow
-- (tickets.complimentary_issuance_id). One row per requested session.
SELECT sid.id AS session_id,
       (SELECT count(*)
          FROM   orders o
          WHERE  o.session_id = sid.id
            AND  o.source = 'complimentary'
            AND  o.status IN ('paid', 'partially_refunded', 'refunded')
            AND  NOT o.is_test)::bigint AS orders,
       (SELECT count(*)
          FROM   tickets t
          LEFT JOIN orders o ON o.id = t.order_id
          WHERE  t.session_id = sid.id
            AND  t.status = 'active'
            AND  (t.complimentary_issuance_id IS NOT NULL OR o.source = 'complimentary'))::bigint AS tickets
FROM   unnest($1::uuid[]) AS sid(id);

-- name: ListSessionSummaryAdmissions :many
-- Admissions at the door by who reported them (scan_events.source, migration
-- 0154): `tickets` counts the valid tickets with at least one admitted scan
-- of that source, `scans` every admitted scan row of it (repeat scans and
-- scans of tickets cancelled since included). Only scans recorded for the
-- session's own organization count, the rule refunds/scanned.go uses. A
-- session with no admitted scan has no row. The door-control app (source
-- arena_app, migration 0231) writes scanner_scans instead: `tickets` counts
-- the active tickets of the session whose app state has a first entry,
-- `scans` every entry record that counts as an entry (an admitted entry, and
-- a fact from the queue refused after the fact, a double pass included) and
-- was not taken back by an admitted undo.
SELECT se.session_id, se.source,
       count(DISTINCT se.ticket_id) FILTER (WHERE t.status = 'active')::bigint AS tickets,
       count(*)::bigint AS scans
FROM   scan_events se
JOIN   sessions s ON s.id = se.session_id
JOIN   events   e ON e.id = s.event_id
LEFT JOIN tickets t ON t.id = se.ticket_id
WHERE  se.session_id = ANY($1::uuid[])
  AND  se.result = 'admitted'
  AND  se.org_id = e.org_id
GROUP  BY se.session_id, se.source
UNION ALL
SELECT ss.session_id, 'arena_app' AS source,
       (SELECT count(*) FROM scanner_ticket_states st
        JOIN   tickets x ON x.id = st.ticket_id AND x.status = 'active' AND x.session_id = ss.session_id
        WHERE  st.first_entry_at IS NOT NULL)::bigint AS tickets,
       count(*)::bigint AS scans
FROM   scanner_scans ss
JOIN   sessions s ON s.id = ss.session_id
JOIN   events   e ON e.id = s.event_id
WHERE  ss.session_id = ANY($1::uuid[])
  AND  ss.counts_as_entry
  AND  NOT EXISTS (SELECT 1 FROM scanner_scans u
                   WHERE u.target_id = ss.id AND u.kind = 'undo' AND u.verdict = 'admitted')
  AND  ss.org_id = e.org_id
GROUP  BY ss.session_id;

-- name: ListSessionSummarySources :many
-- The paid orders of one session grouped by where the buyer came from (spec
-- 43 section 4.5): the sales link the order is attributed to; else, for an
-- order without a link, the utm_source and utm_campaign of its attribution
-- when either is set (a campaign-only touch is a touch); else nothing
-- (direct). One row per group and
-- currency: orders and tickets count the orders of that currency, amount is
-- sum(orders.total) minus the SUCCEEDED refunds of those orders in that
-- currency, the "Refer a friend" cashback paid on them included (minor
-- units), so the sources add up to the summary's net. A refund belongs to the order it names, else the
-- order of the ticket it names, else the order of its payment intent's
-- checkout session — the rule of SalesLinkOrdersAggregate.
WITH paid AS (
    SELECT o.id, o.currency, o.total, o.sales_link_id,
           CASE WHEN o.sales_link_id IS NULL
                THEN COALESCE(eff.a->>'utm_source', '') ELSE '' END AS utm_source,
           CASE WHEN o.sales_link_id IS NULL
                THEN COALESCE(eff.a->>'utm_campaign', '') ELSE '' END AS utm_campaign
    FROM   orders o
    -- Read-time rule: a bare fbclid last touch gives way to a Meta campaign
    -- first touch at most 90 days older (sources: metaconnect.metaSources).
    CROSS JOIN LATERAL (
        SELECT CASE WHEN o.attribution->>'utm_medium' = 'fbclid'
                     AND COALESCE(o.attribution->>'utm_campaign', '') = ''
                     AND COALESCE(o.attribution#>>'{first,utm_campaign}', '') <> ''
                     AND lower(btrim(o.attribution#>>'{first,utm_source}')) IN
                         ('facebook', 'fb', 'instagram', 'ig', 'meta', 'facebook_ads', 'instagram_ads', 'an', 'msg')
                     AND (o.attribution#>>'{first,landed_at}')::timestamptz
                         >= (o.attribution->>'landed_at')::timestamptz - interval '2160 hours'
                    THEN o.attribution->'first' ELSE o.attribution END AS a
    ) eff
    WHERE o.session_id = $1
      AND  o.org_id     = $2
      AND  o.status IN ('paid', 'partially_refunded', 'refunded')
      AND  NOT o.is_test
),
refunded AS (
    SELECT p.id AS order_id, r.currency, sum(r.amount)::bigint AS amount
    FROM   refunds r
    JOIN   paid p ON p.id = COALESCE(
               r.order_id,
               (SELECT t.order_id FROM tickets t WHERE t.id = r.ticket_id),
               (SELECT po.id FROM payment_intents pi
                JOIN   orders po ON po.checkout_session_id = pi.checkout_session_id
                WHERE  pi.id = r.payment_intent_id
                ORDER  BY po.created_at, po.id
                LIMIT  1))
    WHERE  r.state  = 'succeeded'
      AND  r.shop_order_id IS NULL
      AND  r.org_id = $2
      AND  r.shop_order_id IS NULL
    GROUP  BY p.id, r.currency
),
lines AS (
    SELECT p.sales_link_id, p.utm_source, p.utm_campaign, p.currency,
           1::bigint AS orders,
           (SELECT count(*) FROM tickets t WHERE t.order_id = p.id)::bigint AS tickets,
           p.total::bigint AS amount
    FROM   paid p
    UNION ALL
    SELECT p.sales_link_id, p.utm_source, p.utm_campaign, rf.currency,
           0::bigint, 0::bigint, -rf.amount
    FROM   refunded rf
    JOIN   paid p ON p.id = rf.order_id
)
SELECT l.sales_link_id, COALESCE(sl.label, '') AS label,
       l.utm_source, l.utm_campaign, l.currency,
       sum(l.orders)::bigint  AS orders,
       sum(l.tickets)::bigint AS tickets,
       sum(l.amount)::bigint  AS amount
FROM   lines l
LEFT JOIN sales_links sl ON sl.id = l.sales_link_id AND sl.org_id = $2
GROUP  BY l.sales_link_id, sl.label, l.utm_source, l.utm_campaign, l.currency
ORDER  BY l.sales_link_id NULLS LAST, l.utm_source, l.utm_campaign, l.currency;

-- name: ListSessionSummaryTestOrders :many
SELECT o.session_id, count(*)::bigint AS orders
FROM   orders o
WHERE  o.session_id = ANY($1::uuid[])
  AND  o.is_test
  AND  o.status IN ('paid', 'partially_refunded', 'refunded')
GROUP  BY o.session_id;
