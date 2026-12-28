-- 0270_shop_funnel_daily.sql: the browser counters of the sales funnel of an
-- organization's merchandise shop.
--
-- The storefront sends an anonymous beacon
-- (POST /v1/public/shop/{org_slug}/funnel) at four steps: the shop was opened
-- (shop_view), a product was opened (product_view), a product was put in the
-- cart (add_to_cart) and the checkout was opened (checkout_open). The row
-- carries NO visitor data: no IP, user agent, country, hour or identifier, only
-- the shop, the day (in the shop's zone, see shop.Timezone), the step, the product
-- and the two cleaned utm values, like sales_funnel_daily (migration 0193). A
-- client that looks like a bot is counted apart in suspect_hits.
--
-- One product_view or add_to_cart beacon counts in TWO rows:
--   * product_id NULL: the step of the funnel. The visitor is counted once a
--     day per utm pair, however many products they looked at;
--   * product_id set: the product's own counter, once a day per product.
-- The steps and the sources of the funnel read ONLY the NULL rows and the
-- product list reads ONLY the others: adding the two up counts a person twice.
--
-- The server steps (order_created, payment_open, paid) are NOT stored here:
-- GET /v1/organizations/{org_id}/shop/funnel counts them from shop_orders.
--
-- A NULL cannot take part in a PRIMARY KEY, so product_key is a STORED
-- generated column (the product, or the all-zero uuid), as session_key in 0193.
-- shop_products has no unique (id, org_id), so the product's organization is
-- not checked by a foreign key: the beacon looks the product up by
-- (org_id, slug).
--
-- Retention: 24 months, like sales_funnel_daily (no purge job yet).
--
-- No permission is seeded: the read uses the existing shop.read.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_funnel_daily (
    org_id       uuid   NOT NULL REFERENCES organizations (id) ON DELETE CASCADE,
    product_id   uuid   REFERENCES shop_products (id) ON DELETE CASCADE,
    product_key  uuid   GENERATED ALWAYS AS
                        (COALESCE(product_id, '00000000-0000-0000-0000-000000000000'::uuid)) STORED,
    day          date   NOT NULL,
    step         text   NOT NULL,
    utm_source   text   NOT NULL DEFAULT '',
    utm_campaign text   NOT NULL DEFAULT '',
    hits         bigint NOT NULL DEFAULT 0,
    suspect_hits bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (org_id, day, step, product_key, utm_source, utm_campaign),
    CONSTRAINT shop_funnel_daily_step_check
        CHECK (step IN ('shop_view', 'product_view', 'add_to_cart', 'checkout_open')),
    CONSTRAINT shop_funnel_daily_product_step_check
        CHECK (product_id IS NULL OR step IN ('product_view', 'add_to_cart')),
    CONSTRAINT shop_funnel_daily_utm_source_check
        CHECK (utm_source ~ '^[A-Za-z0-9._~-]{0,64}$'),
    CONSTRAINT shop_funnel_daily_utm_campaign_check
        CHECK (utm_campaign ~ '^[A-Za-z0-9._~-]{0,64}$'),
    CONSTRAINT shop_funnel_daily_counts_check CHECK (hits >= 0 AND suspect_hits >= 0)
);

-- The cascade from shop_products; the reads use the primary key.
CREATE INDEX shop_funnel_daily_product_idx ON shop_funnel_daily (product_id)
    WHERE product_id IS NOT NULL;

COMMENT ON TABLE shop_funnel_daily IS
    'Per-day browser counters of the merchandise shop funnel, no visitor data. product_id NULL = the funnel step, product_id set = the product''s own counter; never add the two up. hits are people, suspect_hits look like bots.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS shop_funnel_daily;
