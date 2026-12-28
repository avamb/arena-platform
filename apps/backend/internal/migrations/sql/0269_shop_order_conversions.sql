-- 0269_shop_order_conversions.sql: a paid order of the merchandise shop sends
-- one Meta CAPI Purchase, deduplicated with the browser pixel of the
-- storefront by the event id order-<number>.
--
--   * shop_order_buyer_contexts: what the storefront sent as buyer_context at
--     checkout (fbp, fbc, page_url) plus the client IP and User-Agent the
--     server saw, written in the order's transaction. Personal data: never
--     logged, returned by no route, emptied ('{}') once the conversion is final
--     and 30 days after the checkout at the latest. tracking_consent is the
--     buyer's explicit answer when the storefront sent one (NULL = not asked).
--   * conversion_deliveries.shop_order_id: the third shape of a delivery, next
--     to a ticket order (order_id) and a site event (event_id). A row without
--     order_id is therefore no longer always a site event.
--
-- No permission is seeded.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_order_buyer_contexts (
    order_id         uuid        PRIMARY KEY REFERENCES shop_orders (id) ON DELETE CASCADE,
    context          jsonb       NOT NULL DEFAULT '{}'::jsonb,
    tracking_consent boolean,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT shop_order_buyer_contexts_object_chk CHECK (jsonb_typeof(context) = 'object')
);
CREATE INDEX shop_order_buyer_contexts_purge_idx
    ON shop_order_buyer_contexts (created_at) WHERE context <> '{}'::jsonb;

ALTER TABLE conversion_deliveries
    ADD COLUMN shop_order_id uuid REFERENCES shop_orders (id) ON DELETE CASCADE;
ALTER TABLE conversion_deliveries DROP CONSTRAINT conversion_deliveries_shape_chk;
ALTER TABLE conversion_deliveries ADD CONSTRAINT conversion_deliveries_shape_chk
    CHECK ((order_id IS NOT NULL AND shop_order_id IS NULL AND event_id IS NULL)
        OR (order_id IS NULL AND shop_order_id IS NOT NULL AND event_id IS NULL AND kind = 'purchase')
        OR (order_id IS NULL AND shop_order_id IS NULL AND event_id IS NOT NULL AND kind <> 'purchase'));
CREATE UNIQUE INDEX conversion_deliveries_shop_order_uq
    ON conversion_deliveries (shop_order_id, provider, kind) WHERE shop_order_id IS NOT NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';

DELETE FROM conversion_deliveries WHERE shop_order_id IS NOT NULL;
DROP INDEX conversion_deliveries_shop_order_uq;
ALTER TABLE conversion_deliveries DROP CONSTRAINT conversion_deliveries_shape_chk;
ALTER TABLE conversion_deliveries DROP COLUMN shop_order_id;
ALTER TABLE conversion_deliveries ADD CONSTRAINT conversion_deliveries_shape_chk
    CHECK ((order_id IS NOT NULL AND event_id IS NULL)
        OR (order_id IS NULL AND event_id IS NOT NULL AND kind <> 'purchase'));
DROP TABLE shop_order_buyer_contexts;
