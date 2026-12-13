-- 0239_event_shop_offers.sql — goods of the organizer's shop sold together
-- with tickets (spec 71, stage 1: §4.1, §4.2, §4.5).
--
-- event_shop_offers lists the shop products an event offers in its ticket
-- cart. An offer is a whole product: the buyer picks a variant at checkout.
-- cutoff_minutes is set by the organizer: the product stops selling that many
-- minutes before EACH session starts, so the stock can reach the venue in
-- time. The default is 24 hours; the upper bound is 30 days.
--
-- shop_orders gains its origin. 'shop' is the storefront as before and keeps
-- every link NULL. 'ticket_cart' is bought in one payment with tickets: one
-- shop order per pair (checkout session, pickup session), so a tour cart has
-- a separate order per session, enforced by the partial unique index.
-- 'ticket_topup' is bought later for an existing ticket order with its own
-- payment, so it has no checkout session. Goods bought with tickets are
-- handed over at the session the ticket is for: delivery_kind must be
-- 'pickup' and pickup_session_id is required. ticket_order_id of a
-- 'ticket_cart' order is filled once the checkout has its ticket order.
--
-- payment_intents.shop_amount is the part of amount that pays for the linked
-- shop orders, written once when the intent is created. The ticket part of a
-- payment is amount - shop_amount, so no reader has to look up shop orders to
-- learn what the tickets cost. It is 0 for every intent without goods.
--
-- The number 0239 leaves 0229-0238 to other open pull requests.
--
-- No permission is seeded.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE event_shop_offers (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id         uuid        NOT NULL REFERENCES organizations(id),
    event_id       uuid        NOT NULL REFERENCES events(id) ON DELETE CASCADE,
    product_id     uuid        NOT NULL REFERENCES shop_products(id),
    position       int         NOT NULL DEFAULT 0,
    max_per_order  int         NOT NULL DEFAULT 6 CHECK (max_per_order BETWEEN 1 AND 99),
    cutoff_minutes int         NOT NULL DEFAULT 1440 CHECK (cutoff_minutes BETWEEN 0 AND 43200),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (event_id, product_id)
);

CREATE INDEX event_shop_offers_org_idx ON event_shop_offers (org_id);
CREATE INDEX event_shop_offers_event_position_idx ON event_shop_offers (event_id, position);

ALTER TABLE shop_orders
    ADD COLUMN origin              text NOT NULL DEFAULT 'shop',
    ADD COLUMN checkout_session_id uuid REFERENCES checkout_sessions(id),
    ADD COLUMN ticket_order_id     uuid REFERENCES orders(id),
    ADD COLUMN pickup_session_id   uuid REFERENCES sessions(id),
    ADD CONSTRAINT shop_orders_origin_check CHECK (origin IN ('shop', 'ticket_cart', 'ticket_topup')),
    ADD CONSTRAINT shop_orders_origin_link_check CHECK (
        (origin = 'shop' AND checkout_session_id IS NULL AND pickup_session_id IS NULL)
     OR (origin = 'ticket_cart' AND checkout_session_id IS NOT NULL AND pickup_session_id IS NOT NULL
         AND delivery_kind = 'pickup')
     OR (origin = 'ticket_topup' AND ticket_order_id IS NOT NULL AND pickup_session_id IS NOT NULL
         AND checkout_session_id IS NULL AND delivery_kind = 'pickup'));

CREATE UNIQUE INDEX shop_orders_checkout_session_uq ON shop_orders (checkout_session_id, pickup_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX shop_orders_pickup_session_idx ON shop_orders (pickup_session_id)
    WHERE pickup_session_id IS NOT NULL;

ALTER TABLE payment_intents
    ADD COLUMN shop_amount bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT payment_intents_shop_amount_check CHECK (shop_amount >= 0 AND shop_amount <= amount);

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE payment_intents
    DROP CONSTRAINT payment_intents_shop_amount_check,
    DROP COLUMN shop_amount;

DROP INDEX shop_orders_pickup_session_idx;
DROP INDEX shop_orders_checkout_session_uq;

ALTER TABLE shop_orders
    DROP CONSTRAINT shop_orders_origin_link_check,
    DROP CONSTRAINT shop_orders_origin_check,
    DROP COLUMN pickup_session_id,
    DROP COLUMN ticket_order_id,
    DROP COLUMN checkout_session_id,
    DROP COLUMN origin;

DROP TABLE event_shop_offers;
