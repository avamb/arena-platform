package handoverlist

const sessionScopeSQL = `
SELECT s.id
FROM sessions s
JOIN events e ON e.id = s.event_id
WHERE e.org_id = $1 AND e.id = $2 AND s.id = $3
  AND e.deleted_at IS NULL AND s.deleted_at IS NULL`

const pickupOrderScopeSQL = `
FROM shop_orders so
WHERE so.org_id = $1 AND so.pickup_session_id = $3
  AND so.delivery_kind = 'pickup'
  AND so.status IN ('paid', 'shipped', 'partially_refunded')
  AND EXISTS (` + sessionScopeSQL + `)`

// Use the stored step, with the same fallback as shop.CurrentStep for older rows.
const listSQL = `
WITH pickup_orders AS (
    SELECT so.*,
           COALESCE(NULLIF(so.fulfillment_step, ''),
                    CASE WHEN so.shipped_at IS NULL THEN 'waiting' ELSE 'handed_over' END) AS pickup_step
    ` + pickupOrderScopeSQL + `
),
entries AS (
    SELECT 'shop_order'::text AS source, so.id AS target_id, i.id AS line_id,
           so.buyer_name, so.buyer_email,
           CASE WHEN so.metadata->>'phone_hidden' = 'true'
                     OR o.metadata->>'phone_hidden' = 'true' THEN NULL
                ELSE NULLIF(btrim(so.buyer_phone), '') END AS buyer_phone,
           so.number AS order_number, i.product_title AS product_name,
           i.variant_title AS variant_name, i.qty AS quantity,
           so.pickup_step AS fulfillment_step, so.pickup_step = 'handed_over' AS handed_over,
           CASE WHEN so.pickup_step = 'handed_over' THEN COALESCE(h.created_at, so.shipped_at) END AS handed_at,
           CASE WHEN so.pickup_step = 'handed_over' THEN h.actor_user_id END AS handed_by,
           CASE WHEN so.pickup_step = 'handed_over' THEN NULLIF(h.actor_name, '') END AS handed_by_name
    FROM pickup_orders so
    JOIN shop_order_items i ON i.order_id = so.id AND i.product_kind = 'physical'
    LEFT JOIN orders o ON o.id = so.ticket_order_id AND o.org_id = so.org_id
    LEFT JOIN LATERAL (
        SELECT e.created_at, e.actor_user_id, e.actor_name FROM shop_order_events e
        WHERE e.order_id = so.id AND e.org_id = so.org_id AND e.step = 'handed_over'
        ORDER BY e.created_at DESC, e.id DESC LIMIT 1
    ) h ON true
    UNION ALL
    SELECT 'goods_ticket', t.id, t.id,
           COALESCE(NULLIF(btrim(o.buyer_name), ''), NULLIF(btrim(t.holder_name), ''), ''),
           COALESCE(NULLIF(btrim(o.buyer_email), ''), NULLIF(btrim(t.holder_email), ''), ''),
           CASE WHEN o.metadata->>'phone_hidden' = 'true' THEN NULL
                ELSE NULLIF(btrim(o.buyer_phone), '') END,
           o.system_id, tt.name, '', 1,
           CASE WHEN h.ticket_id IS NULL THEN 'waiting' ELSE 'handed_over' END,
           h.ticket_id IS NOT NULL, h.handed_at, h.handed_by,
           NULLIF(btrim(concat_ws(' ', u.first_name, u.last_name)), '')
    FROM tickets t
    JOIN ticket_tiers tt ON tt.id = t.tier_id AND tt.session_id = t.session_id
    LEFT JOIN orders o ON o.id = t.order_id AND o.org_id = $1
    LEFT JOIN goods_handovers h ON h.ticket_id = t.id AND h.org_id = $1
    LEFT JOIN users u ON u.id = h.handed_by
    WHERE t.session_id = $3 AND t.status = 'active' AND NOT tt.admits
      AND EXISTS (` + sessionScopeSQL + `)
)
SELECT source, target_id, line_id, buyer_name, buyer_email, buyer_phone,
       order_number, product_name, variant_name, quantity, fulfillment_step,
       handed_over, handed_at, handed_by, handed_by_name
FROM entries
WHERE $4 = '' OR strpos(lower(buyer_name), lower($4)) > 0
              OR strpos(lower(buyer_email), lower($4)) > 0
              OR strpos(order_number::text, $4) > 0
ORDER BY lower(buyer_name), order_number, source, target_id, line_id
LIMIT $5 OFFSET $6`

const shopPaymentSQL = `SELECT so.payment_intent_id ` + pickupOrderScopeSQL + ` AND so.id = $4`

const lockShopOrderSQL = shopPaymentSQL + ` FOR UPDATE OF so`

const actorNameSQL = `
SELECT COALESCE(NULLIF(btrim(concat_ws(' ', first_name, last_name)), ''), email)
FROM users WHERE id = $1 AND deactivated_at IS NULL`
