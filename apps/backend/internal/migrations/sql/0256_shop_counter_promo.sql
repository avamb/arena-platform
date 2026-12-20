-- +goose Up
-- The shop's counter promo (spec 08_architecture/74, part 2): a partner sends
-- its own codes (for example for tickets of its concert), the organizer
-- uploads them, and every buyer who pays a shop order WITHOUT a code of the
-- partner's batches (part 1, shop_promo_batches) gets one of them in the
-- order letter.
--
-- shop_counter_promos is the promo: what the organizer calls it, the partner
-- name and conditions the buyer sees, the validity of the partner's codes
-- (NULL = no limit) and its status. At most one ACTIVE promo per shop.
--
-- shop_counter_promo_batches names the batches of one-time codes (part 1)
-- whose buyers do NOT get a counter code: they already came through the
-- partner.
--
-- shop_counter_promo_codes are the partner's codes as normalized on upload
-- (code is what the buyer sees, code_key the case-folded form for repeats).
-- A code is free while issued_at IS NULL; the payment of a shop order takes
-- one under FOR UPDATE SKIP LOCKED and writes order_id and issued_at in the
-- payment transaction (behind a SAVEPOINT). One code per order: a replayed
-- payment event changes nothing. A refund never gives a code back. A deleted
-- order leaves the code issued (order_id NULL, issued_at kept), never free.
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_counter_promos (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 200),
    partner_name text NOT NULL CHECK (char_length(btrim(partner_name)) BETWEEN 1 AND 200),
    conditions_text text NOT NULL DEFAULT '' CHECK (char_length(conditions_text) <= 1000),
    valid_from timestamptz,
    valid_until timestamptz,
    status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'active', 'paused', 'ended')),
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK (valid_from IS NULL OR valid_until IS NULL OR valid_until > valid_from)
);

CREATE INDEX shop_counter_promos_org_idx ON shop_counter_promos (org_id, created_at DESC);
-- One active promo per shop.
CREATE UNIQUE INDEX shop_counter_promos_one_active_uq ON shop_counter_promos (org_id) WHERE status = 'active';

CREATE TABLE shop_counter_promo_batches (
    counter_promo_id uuid NOT NULL REFERENCES shop_counter_promos(id) ON DELETE CASCADE,
    batch_id uuid NOT NULL REFERENCES shop_promo_batches(id) ON DELETE CASCADE,
    PRIMARY KEY (counter_promo_id, batch_id)
);

CREATE INDEX shop_counter_promo_batches_batch_idx ON shop_counter_promo_batches (batch_id);

CREATE TABLE shop_counter_promo_codes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    counter_promo_id uuid NOT NULL REFERENCES shop_counter_promos(id) ON DELETE CASCADE,
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    code text NOT NULL CHECK (char_length(code) BETWEEN 1 AND 64),
    code_key text NOT NULL CHECK (char_length(code_key) BETWEEN 1 AND 64),
    order_id uuid REFERENCES shop_orders(id) ON DELETE SET NULL,
    issued_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (order_id IS NULL OR issued_at IS NOT NULL),
    CONSTRAINT shop_counter_promo_codes_key_uq UNIQUE (counter_promo_id, code_key)
);

-- One code per order and promo; a replayed payment event cannot take a second.
CREATE UNIQUE INDEX shop_counter_promo_codes_order_uq ON shop_counter_promo_codes (counter_promo_id, order_id)
    WHERE order_id IS NOT NULL;
-- The letter reads the order's code.
CREATE INDEX shop_counter_promo_codes_order_idx ON shop_counter_promo_codes (order_id) WHERE order_id IS NOT NULL;
-- The payment picks a free code of the promo.
CREATE INDEX shop_counter_promo_codes_free_idx ON shop_counter_promo_codes (counter_promo_id, id) WHERE issued_at IS NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS shop_counter_promo_codes;
DROP TABLE IF EXISTS shop_counter_promo_batches;
DROP TABLE IF EXISTS shop_counter_promos;
