-- +goose Up
-- One-time promo codes for goods: an organization generates a batch of codes
-- (name, percent off the goods subtotal, validity), hands them out, and each
-- code pays at most one shop order. A code is reserved by the order that took
-- it (shop_promo_codes.order_id) and is free again when that order expires or
-- is cancelled unpaid; it is consumed once the order is paid (paid_at set, or
-- a paid / refunded / parked status) and a refund does not give it back. The
-- code row is locked FOR UPDATE by the checkout, so two concurrent orders can
-- never both take it.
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
    order_id uuid REFERENCES shop_orders(id) ON DELETE SET NULL,
    reserved_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT shop_promo_codes_org_code_uq UNIQUE (org_id, code),
    CHECK ((order_id IS NULL) = (reserved_at IS NULL))
);

CREATE INDEX shop_promo_codes_batch_idx ON shop_promo_codes (batch_id);
CREATE INDEX shop_promo_codes_order_idx ON shop_promo_codes (order_id) WHERE order_id IS NOT NULL;

-- +goose Down
DROP TABLE IF EXISTS shop_promo_codes;
DROP TABLE IF EXISTS shop_promo_batches;
