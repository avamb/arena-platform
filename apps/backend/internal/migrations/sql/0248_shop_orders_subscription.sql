-- 0248_shop_orders_subscription.sql — a shop order per payment attempt of a
-- subscription cycle (spec 08_architecture/73 §3.2, §3.7, stage S1).
--
-- Every attempt to pay a cycle is an ordinary shop order of origin
-- 'subscription' that names its cycle (subscription_cycle_id); stock, delivery
-- steps, letters and refunds then work as for any shop order. Such an order
-- has no checkout session, no pickup session and no ticket order; every other
-- origin has no cycle. At most one LIVE order (pending, paid or shipped) per
-- cycle (shop_orders_subscription_cycle_live_uq): an expired attempt's order
-- frees the slot for the next attempt.
--
-- shop_order_items.is_gift marks the free gift line of a first cycle (price 0).
--
-- Down refuses while subscription orders exist: they are real orders with real
-- money and cannot become storefront orders.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_orders
    ADD COLUMN subscription_cycle_id uuid NULL REFERENCES shop_subscription_cycles(id),
    DROP CONSTRAINT shop_orders_origin_link_check,
    DROP CONSTRAINT shop_orders_origin_check,
    ADD CONSTRAINT shop_orders_origin_check CHECK (origin IN ('shop', 'ticket_cart', 'ticket_topup', 'subscription')),
    ADD CONSTRAINT shop_orders_origin_link_check CHECK (
        (origin = 'shop' AND checkout_session_id IS NULL AND pickup_session_id IS NULL
         AND subscription_cycle_id IS NULL)
     OR (origin = 'ticket_cart' AND checkout_session_id IS NOT NULL AND pickup_session_id IS NOT NULL
         AND delivery_kind = 'pickup' AND subscription_cycle_id IS NULL)
     OR (origin = 'ticket_topup' AND ticket_order_id IS NOT NULL AND pickup_session_id IS NOT NULL
         AND checkout_session_id IS NULL AND delivery_kind = 'pickup' AND subscription_cycle_id IS NULL)
     OR (origin = 'subscription' AND subscription_cycle_id IS NOT NULL
         AND checkout_session_id IS NULL AND pickup_session_id IS NULL AND ticket_order_id IS NULL));

CREATE UNIQUE INDEX shop_orders_subscription_cycle_live_uq ON shop_orders (subscription_cycle_id)
    WHERE subscription_cycle_id IS NOT NULL AND status IN ('pending_payment','paid','shipped');

ALTER TABLE shop_order_items ADD COLUMN is_gift boolean NOT NULL DEFAULT false;

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM shop_orders WHERE origin = 'subscription') THEN
        RAISE EXCEPTION '0248 down refused: shop orders of origin subscription exist; they are real orders with real money. Export and remove them by hand first';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE shop_order_items DROP COLUMN is_gift;

DROP INDEX shop_orders_subscription_cycle_live_uq;

ALTER TABLE shop_orders
    DROP CONSTRAINT shop_orders_origin_link_check,
    DROP CONSTRAINT shop_orders_origin_check,
    ADD CONSTRAINT shop_orders_origin_check CHECK (origin IN ('shop', 'ticket_cart', 'ticket_topup')),
    ADD CONSTRAINT shop_orders_origin_link_check CHECK (
        (origin = 'shop' AND checkout_session_id IS NULL AND pickup_session_id IS NULL)
     OR (origin = 'ticket_cart' AND checkout_session_id IS NOT NULL AND pickup_session_id IS NOT NULL
         AND delivery_kind = 'pickup')
     OR (origin = 'ticket_topup' AND ticket_order_id IS NOT NULL AND pickup_session_id IS NOT NULL
         AND checkout_session_id IS NULL AND delivery_kind = 'pickup')),
    DROP COLUMN subscription_cycle_id;
