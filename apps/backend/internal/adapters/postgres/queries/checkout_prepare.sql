-- checkout_prepare.sql — the early (prepared) widget order of spec 65: the
-- order, the hold and the embedded Stripe session are created when the order
-- sheet opens, without the buyer; the buyer is attached later
-- (POST /v1/public/checkout/{checkout_token}/buyer).

-- name: GetCheckoutFeedContext :one
-- GetCheckoutFeedContext names an active feed token of the checkout's sales
-- channel that publishes the order's event, with the order's event id. The
-- attach route reads the channel's buyer-field flags and the consent texts
-- through it, exactly as checkout/start does through the token in its path.
-- Every token of one channel carries the same flags; the oldest one is taken
-- so the answer is stable.
SELECT ft.token, o.event_id
FROM   checkout_sessions cs
JOIN   orders o              ON o.checkout_session_id = cs.id
JOIN   agent_feed_tokens ft  ON ft.sales_channel_id = cs.channel_id
JOIN   event_publications ep ON ep.feed_token_id = ft.id AND ep.event_id = o.event_id
WHERE  cs.id = $1
  AND  ft.is_active = true
ORDER  BY ft.created_at, ft.id
LIMIT  1;

-- name: AttachOrderBuyer :one
WITH attached AS (
    UPDATE orders
    SET buyer_email = $2, buyer_name = COALESCE($3, buyer_name),
        buyer_phone = COALESCE($4, buyer_phone), customer_id = COALESCE($5, customer_id),
        updated_at = now()
    WHERE id = $1 AND buyer_email IS NULL
    RETURNING id, checkout_session_id, org_id, buyer_name, buyer_email, buyer_phone
), linked AS (
    SELECT so.id
    FROM shop_orders so JOIN attached a ON a.checkout_session_id = so.checkout_session_id AND a.org_id = so.org_id
    WHERE so.origin = 'ticket_cart' AND so.status = 'pending_payment'
    ORDER BY so.id FOR UPDATE OF so
), copied AS (
    UPDATE shop_orders so
    SET buyer_name = COALESCE(a.buyer_name, ''), buyer_email = a.buyer_email,
        buyer_phone = COALESCE(a.buyer_phone, ''), ticket_order_id = a.id, updated_at = now()
    FROM attached a, linked
    WHERE so.id = linked.id
)
SELECT EXISTS (SELECT 1 FROM attached);

-- name: SetCheckoutBuyerLocale :exec
WITH localized AS (
    UPDATE checkout_sessions SET buyer_locale = $2 WHERE id = $1
    RETURNING id, org_id, buyer_locale
), linked AS (
    SELECT so.id
    FROM shop_orders so JOIN localized c ON c.id = so.checkout_session_id AND c.org_id = so.org_id
    WHERE so.origin = 'ticket_cart' AND so.status = 'pending_payment'
    ORDER BY so.id FOR UPDATE OF so
)
UPDATE shop_orders so SET buyer_locale = c.buyer_locale, updated_at = now()
FROM localized c, linked WHERE so.id = linked.id;

-- name: FillOrderBuyerEmail :execrows
-- FillOrderBuyerEmail gives the order of a paid checkout the e-mail address
-- the payment provider collected, when the order has none (a prepared order
-- whose attach never ran). An order that has an address keeps it.
UPDATE orders
SET    buyer_email = $2,
       updated_at  = now()
WHERE  checkout_session_id = $1
  AND  buyer_email IS NULL;
