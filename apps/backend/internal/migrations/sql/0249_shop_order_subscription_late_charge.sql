-- 0249_shop_order_subscription_late_charge.sql — a third cause of a shop
-- order parked in manual_review (spec 08_architecture/73 §5.5, stage S4).
--
-- subscription_late_charge: money arrived for the order of a shop
-- subscription attempt that could no longer pay its cycle (the attempt was
-- already closed, or the subscription was cancelled, paused or resumed
-- before the payment could count). The order is reopened from expired or
-- cancelled (or parked from pending) with paid_at set and its stock left
-- alone; nothing ships until an operator decides through the subscription
-- (refund, or credit the cycle when the goods are there). The shop's own
-- resolve (fulfil / refund_and_cancel) keeps acting on late_payment_no_stock
-- only.
--
-- Down refuses while such orders wait: dropping the value would break the
-- constraint on real rows.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_orders
    DROP CONSTRAINT shop_orders_review_reason_check,
    ADD CONSTRAINT shop_orders_review_reason_check
        CHECK (review_reason IS NULL OR review_reason IN
               ('late_payment_no_stock', 'payment_unconfirmed', 'subscription_late_charge'));

COMMENT ON COLUMN shop_orders.review_reason IS
    'Why a manual_review order waits for a person: late_payment_no_stock (money taken, goods gone), payment_unconfirmed (the payment itself is not confirmed) or subscription_late_charge (money of a shop subscription attempt that could no longer pay its cycle). NULL otherwise.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM shop_orders WHERE review_reason = 'subscription_late_charge') THEN
        RAISE EXCEPTION '0249 down refused: shop orders parked as subscription_late_charge exist; resolve them first';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE shop_orders
    DROP CONSTRAINT shop_orders_review_reason_check,
    ADD CONSTRAINT shop_orders_review_reason_check
        CHECK (review_reason IS NULL OR review_reason IN ('late_payment_no_stock', 'payment_unconfirmed'));

COMMENT ON COLUMN shop_orders.review_reason IS
    'Why a manual_review order waits for a person: late_payment_no_stock (money taken, goods gone) or payment_unconfirmed (the payment itself is not confirmed). NULL otherwise.';
