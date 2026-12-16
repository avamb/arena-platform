-- +goose Up
-- One-time promo codes for goods: an organization generates a batch of codes
-- (name, percent off the goods subtotal, validity), hands them out, and each
-- code pays at most one shop order.
--
-- shop_promo_codes.order_id is the order that holds the code NOW (the checkout
-- locks the code row FOR UPDATE, so two concurrent orders never both take it).
-- shop_promo_code_orders keeps every order that ever took a code, so the link
-- survives when an expired order's code passes to another order. A code is
-- used once any of its orders was paid (paid_at set, or a paid / refunded /
-- parked status) and a refund never gives it back; it is reserved while its
-- holder waits for payment inside the hold. A late payment of an order whose
-- code another order holds or used is parked for the operator
-- (review_reason promo_code_taken), never paid at the discount silently.
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_promo_batches (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 200),
    discount_pct smallint NOT NULL CHECK (discount_pct BETWEEN 1 AND 100),
    code_count integer NOT NULL CHECK (code_count BETWEEN 1 AND 5000),
    valid_from timestamptz,
    valid_until timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'deactivated')),
    deactivated_at timestamptz,
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (valid_from IS NULL OR valid_until IS NULL OR valid_until > valid_from),
    CHECK ((status = 'deactivated') = (deactivated_at IS NOT NULL))
);

CREATE INDEX shop_promo_batches_org_idx ON shop_promo_batches (org_id, created_at DESC);

CREATE TABLE shop_promo_codes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_id uuid NOT NULL REFERENCES shop_promo_batches(id) ON DELETE CASCADE,
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    code text NOT NULL CHECK (code ~ '^[A-Z0-9]{8,32}$'),
    -- The current holder. A deleted order simply frees the code; the history
    -- below keeps the time it was taken.
    order_id uuid REFERENCES shop_orders(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT shop_promo_codes_org_code_uq UNIQUE (org_id, code)
);

CREATE INDEX shop_promo_codes_batch_idx ON shop_promo_codes (batch_id);
CREATE INDEX shop_promo_codes_order_idx ON shop_promo_codes (order_id) WHERE order_id IS NOT NULL;

CREATE TABLE shop_promo_code_orders (
    order_id uuid PRIMARY KEY REFERENCES shop_orders(id) ON DELETE CASCADE,
    code_id uuid NOT NULL REFERENCES shop_promo_codes(id) ON DELETE CASCADE,
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    reserved_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX shop_promo_code_orders_code_idx ON shop_promo_code_orders (code_id);

ALTER TABLE shop_orders
    DROP CONSTRAINT shop_orders_review_reason_check,
    ADD CONSTRAINT shop_orders_review_reason_check
        CHECK (review_reason IS NULL OR review_reason IN
               ('late_payment_no_stock', 'payment_unconfirmed', 'subscription_late_charge', 'promo_code_taken'));

COMMENT ON COLUMN shop_orders.review_reason IS
    'Why a manual_review order waits for a person: late_payment_no_stock (money taken, goods gone), payment_unconfirmed (the payment itself is not confirmed), subscription_late_charge (money of a shop subscription attempt that could no longer pay its cycle) or promo_code_taken (money taken, but its one-time promo code was held or used by another order by then). NULL otherwise.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM shop_orders WHERE review_reason = 'promo_code_taken') THEN
        RAISE EXCEPTION '0251 down refused: shop orders parked as promo_code_taken exist; resolve them first';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE shop_orders
    DROP CONSTRAINT shop_orders_review_reason_check,
    ADD CONSTRAINT shop_orders_review_reason_check
        CHECK (review_reason IS NULL OR review_reason IN
               ('late_payment_no_stock', 'payment_unconfirmed', 'subscription_late_charge'));

COMMENT ON COLUMN shop_orders.review_reason IS
    'Why a manual_review order waits for a person: late_payment_no_stock (money taken, goods gone), payment_unconfirmed (the payment itself is not confirmed) or subscription_late_charge (money of a shop subscription attempt that could no longer pay its cycle). NULL otherwise.';

DROP TABLE IF EXISTS shop_promo_code_orders;
DROP TABLE IF EXISTS shop_promo_codes;
DROP TABLE IF EXISTS shop_promo_batches;
