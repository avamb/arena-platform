-- 0254_shop_promo_batch_min_order.sql — a loss guard for a batch of one-time
-- promo codes for goods (migration 0251).
--
-- shop_promo_batches.min_order_after_discount_minor  the smallest goods
--     subtotal (minor units, the shop's currency) an order may have AFTER the
--     batch code's discount. The discount is taken from the price the buyer
--     pays now (a running sale's price included); the delivery fee is not
--     counted. An order below it is refused with 422 promo.below_minimum and
--     the code stays free. NULL: no threshold. The shop catalog has no cost
--     or minimum price of a product, so the batch carries the threshold.
--
-- No permission is seeded: the batch routes keep shop.read / shop.manage.

-- +goose Up

SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_promo_batches
    ADD COLUMN min_order_after_discount_minor bigint NULL
        CONSTRAINT shop_promo_batches_min_order_check
        CHECK (min_order_after_discount_minor IS NULL
               OR min_order_after_discount_minor BETWEEN 1 AND 100000000000);

-- +goose Down

SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_promo_batches
    DROP COLUMN min_order_after_discount_minor;
