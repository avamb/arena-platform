-- name: LockLinkedShopCheckout :one
SELECT id, org_id, channel_id, reservation_id, user_id,
       state, subtotal, discount, platform_fee, provider_fee, tax, total, currency,
       promo_code_id, payment_intent_id, payment_provider,
       completed_at, abandoned_at, expired_at, created_at, updated_at,
       checkout_token, buyer_locale, attribution
FROM checkout_sessions WHERE id = $1 FOR UPDATE;

-- name: LockLinkedShopTicketOrder :one
SELECT id, system_id, org_id, channel_id, event_id, session_id, customer_id,
       checkout_session_id, reservation_id, external_ref, source, status,
       currency, subtotal, discount, charge, total, charge_percent_bp,
       promo_code_id, buyer_name, buyer_email, buyer_phone, payment_method,
       paid_at, cancelled_at, expires_at, metadata, created_at, updated_at,
       sales_link_id, attribution, is_test
FROM orders WHERE checkout_session_id = $1 FOR KEY SHARE;

-- name: ListLinkedShopOrdersForUpdate :many
SELECT id, org_id, number, order_token, customer_id, status, buyer_name, buyer_email, buyer_phone,
       ship_name, ship_address1, ship_address2, ship_city, ship_postal, ship_country, delivery_kind,
       delivery_note, currency, subtotal, discount, shipping_fee, total, refunded_minor,
       payment_intent_id, provider, buyer_locale, source, external_ref, paid_at, shipped_at,
       cancelled_at, tracking_note, expires_at, metadata, created_at, updated_at,
       staff_note, staff_note_by, staff_note_at, review_reason, promo_code_id, fulfillment_step,
       origin, checkout_session_id, ticket_order_id, pickup_session_id
FROM shop_orders WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'
ORDER BY id FOR UPDATE;

-- name: ListLinkedShopOrders :many
SELECT id, org_id, number, order_token, customer_id, status, buyer_name, buyer_email, buyer_phone,
       ship_name, ship_address1, ship_address2, ship_city, ship_postal, ship_country, delivery_kind,
       delivery_note, currency, subtotal, discount, shipping_fee, total, refunded_minor,
       payment_intent_id, provider, buyer_locale, source, external_ref, paid_at, shipped_at,
       cancelled_at, tracking_note, expires_at, metadata, created_at, updated_at,
       staff_note, staff_note_by, staff_note_at, review_reason, promo_code_id, fulfillment_step,
       origin, checkout_session_id, ticket_order_id, pickup_session_id
FROM shop_orders WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'
ORDER BY id;

-- name: LockLinkedShopSession :one
SELECT s.event_id, s.currency, s.start_at, s.status,
       EXISTS (
           SELECT 1 FROM ticket_tiers t
           WHERE t.session_id = s.id AND t.admits AND (
               EXISTS (SELECT 1 FROM orders o JOIN order_items oi ON oi.order_id = o.id
                       WHERE o.checkout_session_id = cs.id AND o.org_id = cs.org_id AND oi.tier_id = t.id)
               OR (r.session_id = s.id AND r.state = 'active'
                   AND NOT EXISTS (SELECT 1 FROM orders o JOIN order_items oi ON oi.order_id = o.id
                                   WHERE o.checkout_session_id = cs.id AND o.org_id = cs.org_id)
                   AND (
                   r.tier_id = t.id
                   OR EXISTS (SELECT 1 FROM reservation_ga_items ga
                              WHERE ga.reservation_id = r.id AND ga.tier_id = t.id)
                   OR EXISTS (SELECT 1 FROM reservation_seats rs JOIN session_seats ss ON ss.id = rs.session_seat_id
                              WHERE rs.reservation_id = r.id AND ss.session_id = s.id AND ss.tier_id = t.id)
               ))
           )
       )
FROM checkout_sessions cs
JOIN reservations r ON r.id = cs.reservation_id AND r.org_id = cs.org_id
JOIN sessions s ON s.id = $2 AND s.deleted_at IS NULL
JOIN events e ON e.id = s.event_id AND e.org_id = cs.org_id AND e.deleted_at IS NULL
WHERE cs.id = $1
FOR KEY SHARE OF s;

-- name: InsertLinkedShopOrder :one
INSERT INTO shop_orders (org_id, order_token, buyer_name, buyer_email, buyer_phone, buyer_locale, customer_id,
                        origin, delivery_kind, checkout_session_id, pickup_session_id, ticket_order_id,
                        currency, subtotal, total, metadata)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'ticket_cart', 'pickup', $8, $9, $10,
        $11, $12, $12, jsonb_build_object('lines_version', $13::bigint))
RETURNING id, org_id, number, order_token, customer_id, status, buyer_name, buyer_email, buyer_phone,
       ship_name, ship_address1, ship_address2, ship_city, ship_postal, ship_country, delivery_kind,
       delivery_note, currency, subtotal, discount, shipping_fee, total, refunded_minor,
       payment_intent_id, provider, buyer_locale, source, external_ref, paid_at, shipped_at,
       cancelled_at, tracking_note, expires_at, metadata, created_at, updated_at,
       staff_note, staff_note_by, staff_note_at, review_reason, promo_code_id, fulfillment_step,
       origin, checkout_session_id, ticket_order_id, pickup_session_id;

-- name: UpdateLinkedShopOrder :one
UPDATE shop_orders
SET status = $2, subtotal = $3, total = $3,
    cancelled_at = CASE WHEN $2 = 'cancelled' THEN now() END,
    expires_at = NULL, buyer_name = $4, buyer_email = $5, buyer_phone = $6,
    buyer_locale = $7, customer_id = $8, ticket_order_id = $9,
    metadata = metadata || jsonb_build_object('lines_version', $10::bigint), updated_at = now()
WHERE id = $1 AND origin = 'ticket_cart'
RETURNING id, org_id, number, order_token, customer_id, status, buyer_name, buyer_email, buyer_phone,
       ship_name, ship_address1, ship_address2, ship_city, ship_postal, ship_country, delivery_kind,
       delivery_note, currency, subtotal, discount, shipping_fee, total, refunded_minor,
       payment_intent_id, provider, buyer_locale, source, external_ref, paid_at, shipped_at,
       cancelled_at, tracking_note, expires_at, metadata, created_at, updated_at,
       staff_note, staff_note_by, staff_note_at, review_reason, promo_code_id, fulfillment_step,
       origin, checkout_session_id, ticket_order_id, pickup_session_id;

-- name: DeleteLinkedShopOrderItems :exec
DELETE FROM shop_order_items WHERE order_id = $1;
