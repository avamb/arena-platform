-- +goose Up
-- Where the buyer of a shop order came from: the utm labels and ad ids of the
-- visit, cleaned by the attribution package exactly like
-- orders.attribution. The shop stores no sales-link ref. '{}' means no
-- attribution, and a broken object from the storefront is stored as '{}':
-- a purchase never fails over a label.
--
-- No buyer data.
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_orders ADD COLUMN IF NOT EXISTS attribution jsonb NOT NULL DEFAULT '{}'::jsonb;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_orders DROP COLUMN IF EXISTS attribution;
