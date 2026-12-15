-- 0247_shop_subscription_charges.sql — payment attempts of a subscription
-- cycle and the subscription journal (spec 08_architecture/73 §3.9, §3.10,
-- stage S1).
--
-- shop_subscription_charges is one attempt to pay one cycle. Its id is the
-- provider's order reference, so every attempt has a NEW reference. At most
-- one attempt per cycle is live or succeeded (shop_subscription_charges_live_uq):
-- a second charge of the same month cannot even be recorded. lifecycle_no is
-- the subscription's lifecycle when the attempt was made; the outcome rule
-- (§3.8) compares it with the subscription's current one.
--
-- shop_subscription_events is the journal: INSERT only. A trigger refuses
-- every UPDATE, and every DELETE except the rows of the ONE
-- subscription the transaction named in shop_subscription.purge (set LOCAL,
-- by shopsub.PurgeJournalTx only: erasure of a subscription's personal data
-- and the clean-up of integration-test fixtures; a static test keeps every
-- other file from setting it). data never carries the card token.
-- TRUNCATE is not trapped by a trigger, like every other append-only table
-- of the repository (billing, legal renderings): the test harness
-- (pgtest.TruncateAll) empties every table between tests, and no application
-- path truncates; a static test forbids naming this table in a TRUNCATE.
-- seq orders the entries: every entry of one transaction shares at = now(),
-- so at alone cannot tell which came first.
--
-- No permission is seeded.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_subscription_charges (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    cycle_id            uuid NOT NULL REFERENCES shop_subscription_cycles(id),
    attempt_no          smallint NOT NULL,
    lifecycle_no        integer NOT NULL,
    kind                text NOT NULL CHECK (kind IN ('token','link')),
    card_id             uuid NULL REFERENCES shop_subscription_cards(id),
    payment_intent_id   uuid NOT NULL UNIQUE REFERENCES payment_intents(id),
    shop_order_id       uuid NOT NULL UNIQUE REFERENCES shop_orders(id),
    state               text NOT NULL CHECK (state IN
                        ('prepared','dispatched','unknown','succeeded','declined','not_sent',
                         'cancelled_unsent','link_creating','link_open','link_revoking','link_closed',
                         'refunded_before_confirm','late_success')),
    dispatch_deadline   timestamptz NULL,
    dispatched_at       timestamptz NULL,
    revoke_requested_at timestamptz NULL,
    error_code          integer NULL,
    decline_code        text NULL,
    decline_reason      text NULL,
    retryable           boolean NULL,
    card_invalid        boolean NOT NULL DEFAULT false,
    next_check_at       timestamptz NULL,
    watch_until         timestamptz NULL,
    created_at          timestamptz NOT NULL DEFAULT now(),
    finished_at         timestamptz NULL,
    UNIQUE (cycle_id, attempt_no)
);

CREATE UNIQUE INDEX shop_subscription_charges_live_uq ON shop_subscription_charges (cycle_id)
    WHERE state IN ('prepared','dispatched','unknown','succeeded','link_creating','link_open','link_revoking',
                    'refunded_before_confirm');
CREATE INDEX shop_subscription_charges_check_idx ON shop_subscription_charges (next_check_at)
    WHERE next_check_at IS NOT NULL;

ALTER TABLE shop_subscription_cycles
    ADD CONSTRAINT shop_subscription_cycles_credited_charge_fk
        FOREIGN KEY (credited_charge_id) REFERENCES shop_subscription_charges(id);

CREATE TABLE shop_subscription_events (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    seq             bigint GENERATED ALWAYS AS IDENTITY,
    subscription_id uuid NOT NULL REFERENCES shop_subscriptions(id),
    at              timestamptz NOT NULL DEFAULT now(),
    kind            text NOT NULL CHECK (length(kind) BETWEEN 1 AND 64),
    actor_type      text NOT NULL CHECK (actor_type IN ('buyer','operator','system')),
    actor_id        text NOT NULL DEFAULT '',
    channel         text NOT NULL DEFAULT '',
    data            jsonb NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX shop_subscription_events_sub_idx ON shop_subscription_events (subscription_id, seq);

-- +goose StatementBegin
CREATE FUNCTION shop_subscription_events_append_only() RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE'
       AND current_setting('shop_subscription.purge', true) = OLD.subscription_id::text THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'shop_subscription_events: the journal is append-only (% refused)', TG_OP
        USING ERRCODE = 'integrity_constraint_violation';
END
$$;
-- +goose StatementEnd

CREATE TRIGGER shop_subscription_events_append_only
    BEFORE UPDATE OR DELETE ON shop_subscription_events
    FOR EACH ROW EXECUTE FUNCTION shop_subscription_events_append_only();

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TRIGGER shop_subscription_events_append_only ON shop_subscription_events;
DROP FUNCTION shop_subscription_events_append_only();
DROP TABLE shop_subscription_events;

ALTER TABLE shop_subscription_cycles
    DROP CONSTRAINT shop_subscription_cycles_credited_charge_fk;

DROP TABLE shop_subscription_charges;
