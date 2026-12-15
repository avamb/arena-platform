-- 0246_shop_subscriptions.sql — subscription to the goods of an organizer's
-- shop (spec 08_architecture/73_shop_subscription_execution_ru.md §3, stage
-- S1).
--
-- A plan (shop_subscription_plans) lists the goods a subscriber may pick and
-- the box sizes; a subscription (shop_subscriptions) is one buyer's monthly
-- box. What the box holds and where it goes are VERSIONED
-- (shop_subscription_item_sets / _items, shop_subscription_addresses): a change
-- applies from a cycle number on, so a cycle whose payment has started never
-- changes under it. A cycle (shop_subscription_cycles) is one month; its first
-- payment attempt pins the version of the box, the address and the amount.
--
-- lifecycle_no grows on every cancel, pause and resume: the outcome of a
-- payment attempt made under an older lifecycle never changes the status,
-- the schedule or the cards of the subscription (§3.8, outcome rule).
--
-- Skips live in their own table, so cancelling and resuming a subscription
-- never gives back a skip already used in that calendar year (§3.5).
--
-- shop_subscription_starts makes the storefront's "subscribe" idempotent per
-- Idempotency-Key; shop_subscription_gift_claims makes the first-subscription
-- gift once per buyer (e-mail and phone) per organization (§3.7).
--
-- Cards keep the provider token sealed (secretbox); only a fingerprint is
-- searchable. The token never reaches the journal, the API or the logs.
--
-- The European Union list of shop_subscription_plans_no_eu must stay equal to
-- shopsub.EUCountries (a unit test compares them).
--
-- No permission is seeded.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE SEQUENCE shop_subscription_number_seq START 1000;

CREATE TABLE shop_subscription_plans (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id             uuid NOT NULL REFERENCES organizations(id),
    slug               text NOT NULL,
    title              text NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
    description        text NOT NULL DEFAULT '',
    state              text NOT NULL DEFAULT 'draft' CHECK (state IN ('draft','active','archived')),
    currency           text NOT NULL CHECK (currency IN ('ILS','USD','EUR')),
    timezone           text NOT NULL,
    box_sizes          smallint[] NOT NULL DEFAULT '{3,6,12}',
    interval           text NOT NULL DEFAULT 'month' CHECK (interval = 'month'),
    charge_hour_local  smallint NOT NULL DEFAULT 10 CHECK (charge_hour_local BETWEEN 8 AND 19),
    shipping_fee_minor bigint NOT NULL DEFAULT 0 CHECK (shipping_fee_minor >= 0),
    max_cycle_minor    bigint NOT NULL CHECK (max_cycle_minor > 0),
    ship_countries     text[] NOT NULL DEFAULT '{IL}',
    min_age            smallint NULL CHECK (min_age BETWEEN 1 AND 99),
    gift_variant_id    uuid NULL REFERENCES shop_variants(id),
    max_skips_per_year smallint NOT NULL DEFAULT 2 CHECK (max_skips_per_year BETWEEN 0 AND 12),
    skip_notice_days   smallint NOT NULL DEFAULT 3 CHECK (skip_notice_days BETWEEN 0 AND 14),
    retry_days         smallint[] NOT NULL DEFAULT '{2,4}',
    link_days          smallint NOT NULL DEFAULT 5 CHECK (link_days BETWEEN 1 AND 7),
    token_keep_days    smallint NOT NULL DEFAULT 30 CHECK (token_keep_days BETWEEN 0 AND 180),
    receipt_mode       text NOT NULL DEFAULT 'allpay' CHECK (receipt_mode IN ('allpay','organizer')),
    terms_version      integer NOT NULL DEFAULT 1,
    terms_text         text NOT NULL DEFAULT '',
    version            integer NOT NULL DEFAULT 1,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, slug),
    CONSTRAINT shop_subscription_plans_no_eu CHECK (NOT (ship_countries && ARRAY[
        'AT','BE','BG','HR','CY','CZ','DK','EE','FI','FR','DE','GR','HU','IE','IT',
        'LV','LT','LU','MT','NL','PL','PT','RO','SK','SI','ES','SE']))
);

CREATE TABLE shop_subscription_plan_items (
    plan_id    uuid NOT NULL REFERENCES shop_subscription_plans(id) ON DELETE CASCADE,
    variant_id uuid NOT NULL REFERENCES shop_variants(id),
    position   int  NOT NULL DEFAULT 0,
    PRIMARY KEY (plan_id, variant_id)
);

CREATE TABLE shop_subscriptions (
    id                    uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id                uuid NOT NULL REFERENCES organizations(id),
    plan_id               uuid NOT NULL REFERENCES shop_subscription_plans(id),
    number                integer NOT NULL DEFAULT nextval('shop_subscription_number_seq'),
    status                text NOT NULL CHECK (status IN
                          ('pending_payment','active','past_due','paused','cancelled','ended')),
    payment_mode          text NOT NULL CHECK (payment_mode IN ('token','link')),
    currency              text NOT NULL,
    lifecycle_no          integer NOT NULL DEFAULT 1,
    customer_id           uuid NULL REFERENCES customers(id),
    buyer_name            text NOT NULL,
    buyer_email           text NOT NULL,
    buyer_phone           text NOT NULL DEFAULT '',
    buyer_email_norm      text NOT NULL,
    locale                text NOT NULL,
    anchor_day            smallint NOT NULL CHECK (anchor_day BETWEEN 1 AND 28),
    next_charge_at        timestamptz NULL,
    cycle_seq             integer NOT NULL DEFAULT 0,
    age_confirmed_at      timestamptz NOT NULL,
    age_confirmed_min     smallint NOT NULL,
    consent_at            timestamptz NOT NULL,
    consent_terms_version integer NOT NULL,
    consent_text_sha256   text NOT NULL,
    consent_ip_hash       text NOT NULL DEFAULT '',
    link_epoch            integer NOT NULL DEFAULT 1,
    pause_reason          text NULL CHECK (pause_reason IN ('unpaid','operator')),
    cancel_notice_at      timestamptz NULL,
    cancel_recorded_at    timestamptz NULL,
    cancel_channel        text NULL CHECK (cancel_channel IN
                          ('buyer_page','operator_phone','operator_email','operator_other','system')),
    cancel_note           text NULL,
    version               integer NOT NULL DEFAULT 1,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, number),
    CONSTRAINT shop_subscriptions_cancel_check CHECK (
        (status = 'cancelled') = (cancel_notice_at IS NOT NULL) OR status = 'ended'),
    CONSTRAINT shop_subscriptions_pause_check CHECK ((status = 'paused') = (pause_reason IS NOT NULL))
);

CREATE INDEX shop_subscriptions_org_status_idx ON shop_subscriptions (org_id, status);
CREATE INDEX shop_subscriptions_plan_idx ON shop_subscriptions (plan_id);
CREATE INDEX shop_subscriptions_email_idx ON shop_subscriptions (org_id, buyer_email_norm);
CREATE INDEX shop_subscriptions_next_charge_idx ON shop_subscriptions (next_charge_at)
    WHERE next_charge_at IS NOT NULL;

CREATE TABLE shop_subscription_item_sets (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id    uuid NOT NULL REFERENCES shop_subscriptions(id),
    from_cycle_no      integer NOT NULL,
    box_size           smallint NOT NULL,
    shipping_fee_minor bigint NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, from_cycle_no)
);

CREATE TABLE shop_subscription_items (
    item_set_id      uuid NOT NULL REFERENCES shop_subscription_item_sets(id) ON DELETE CASCADE,
    variant_id       uuid NOT NULL REFERENCES shop_variants(id),
    qty              smallint NOT NULL CHECK (qty BETWEEN 1 AND 48),
    unit_price_minor bigint NOT NULL CHECK (unit_price_minor >= 0),
    PRIMARY KEY (item_set_id, variant_id)
);

CREATE TABLE shop_subscription_addresses (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    from_cycle_no   integer NOT NULL,
    ship_name       text NOT NULL,
    ship_line1      text NOT NULL,
    ship_line2      text NOT NULL DEFAULT '',
    ship_city       text NOT NULL,
    ship_postal     text NOT NULL DEFAULT '',
    ship_country    text NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, from_cycle_no)
);

CREATE TABLE shop_subscription_starts (
    org_id          uuid NOT NULL REFERENCES organizations(id),
    idem_key        text NOT NULL,
    request_sha256  text NOT NULL,
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, idem_key)
);

CREATE TABLE shop_subscription_cards (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id             uuid NOT NULL REFERENCES organizations(id),
    subscription_id    uuid NOT NULL REFERENCES shop_subscriptions(id),
    provider           text NOT NULL CHECK (provider = 'allpay'),
    provider_config_id uuid NOT NULL REFERENCES payment_provider_configs(id),
    token_sealed       text NOT NULL,
    token_fingerprint  text NOT NULL,
    card_mask          text NOT NULL DEFAULT '',
    card_brand         text NOT NULL DEFAULT '',
    card_exp           text NOT NULL DEFAULT '',
    foreign_card       boolean NOT NULL DEFAULT false,
    test_mode          boolean NOT NULL,
    state              text NOT NULL CHECK (state IN ('pending','active','invalid','replaced','deleted')),
    source             text NOT NULL CHECK (source IN ('first_payment','link_payment','capture')),
    source_order_ref   text NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    state_changed_at   timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX shop_subscription_cards_active_uq  ON shop_subscription_cards (subscription_id) WHERE state = 'active';
CREATE UNIQUE INDEX shop_subscription_cards_pending_uq ON shop_subscription_cards (subscription_id) WHERE state = 'pending';
CREATE INDEX shop_subscription_cards_fp_idx ON shop_subscription_cards (org_id, token_fingerprint);

CREATE TABLE shop_subscription_card_requests (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id          uuid NOT NULL REFERENCES organizations(id),
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    state           text NOT NULL CHECK (state IN ('open','captured','expired')),
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX shop_subscription_card_requests_sub_idx ON shop_subscription_card_requests (subscription_id);

CREATE TABLE shop_subscription_cycles (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    subscription_id    uuid NOT NULL REFERENCES shop_subscriptions(id),
    cycle_no           integer NOT NULL,
    period_month       date NOT NULL,
    charge_at          timestamptz NOT NULL,
    state              text NOT NULL CHECK (state IN
                       ('scheduled','skipped','charging','paid','dunning','link_open','unpaid','blocked','review','cancelled')),
    block_reason       text NULL CHECK (block_reason IN
                       ('out_of_stock','module_closed','shop_disabled','currency_changed','over_limit','no_card',
                        'merchant_config','country_not_allowed','age_reconfirm','invalid_address')),
    item_set_id        uuid NULL REFERENCES shop_subscription_item_sets(id),
    address_id         uuid NULL REFERENCES shop_subscription_addresses(id),
    amount_minor       bigint NULL,
    credited_charge_id uuid NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (subscription_id, cycle_no),
    CONSTRAINT shop_subscription_cycles_block_check CHECK ((state = 'blocked') = (block_reason IS NOT NULL))
);

CREATE UNIQUE INDEX shop_subscription_cycles_month_uq
    ON shop_subscription_cycles (subscription_id, period_month) WHERE state <> 'cancelled';
CREATE INDEX shop_subscription_cycles_due_idx ON shop_subscription_cycles (state, charge_at)
    WHERE state IN ('scheduled','dunning','blocked','charging','link_open');

CREATE TABLE shop_subscription_skips (
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    period_month    date NOT NULL,
    counted         boolean NOT NULL,
    channel         text NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    revoked_at      timestamptz NULL,
    PRIMARY KEY (subscription_id, period_month)
);

CREATE TABLE shop_subscription_gift_claims (
    org_id          uuid NOT NULL REFERENCES organizations(id),
    buyer_key       text NOT NULL,
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    state           text NOT NULL CHECK (state IN ('reserved','granted')),
    PRIMARY KEY (org_id, buyer_key)
);

CREATE INDEX shop_subscription_gift_claims_sub_idx ON shop_subscription_gift_claims (subscription_id);

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE shop_subscription_gift_claims;
DROP TABLE shop_subscription_skips;
DROP TABLE shop_subscription_cycles;
DROP TABLE shop_subscription_card_requests;
DROP TABLE shop_subscription_cards;
DROP TABLE shop_subscription_starts;
DROP TABLE shop_subscription_addresses;
DROP TABLE shop_subscription_items;
DROP TABLE shop_subscription_item_sets;
DROP TABLE shop_subscriptions;
DROP TABLE shop_subscription_plan_items;
DROP TABLE shop_subscription_plans;
DROP SEQUENCE shop_subscription_number_seq;
