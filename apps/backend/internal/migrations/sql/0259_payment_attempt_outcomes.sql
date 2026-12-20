-- +goose Up
-- The outcome of every payment attempt a provider reports: each declined card
-- with its reason and method, and the paid attempt. A declined attempt changes
-- nothing on the payment intent (the buyer stays on the page and may try
-- another card) and is never written to payment_intent_events, so before this
-- table it left no trace. The sales funnel reads it for its "card declined"
-- step.
--
-- No buyer data: no name, e-mail, phone, ID number, card mask, card expiry or
-- raw provider body. 0258 belongs to another branch; the gap is intended.
SET LOCAL lock_timeout = '5s';

CREATE TABLE payment_attempt_outcomes (
    id                uuid        NOT NULL DEFAULT uuidv7() PRIMARY KEY,
    payment_intent_id uuid        NOT NULL REFERENCES payment_intents(id) ON DELETE CASCADE,
    org_id            uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    provider          text        NOT NULL CHECK (char_length(provider) BETWEEN 1 AND 50),
    outcome           text        NOT NULL CHECK (outcome IN ('declined', 'paid')),
    source            text        NOT NULL CHECK (source IN ('webhook', 'status')),
    decline_code      text        CHECK (char_length(decline_code) BETWEEN 1 AND 64),
    decline_reason    text        CHECK (char_length(decline_reason) BETWEEN 1 AND 200),
    method            text        CHECK (char_length(method) BETWEEN 1 AND 32),
    card_brand        text        CHECK (char_length(card_brand) BETWEEN 1 AND 40),
    installments      integer     CHECK (installments BETWEEN 1 AND 99),
    foreign_card      boolean,
    card_last4        text        CHECK (card_last4 ~ '^[0-9]{4}$'),
    dedup_key         text        NOT NULL CHECK (char_length(dedup_key) BETWEEN 1 AND 128),
    seen_count        integer     NOT NULL DEFAULT 1 CHECK (seen_count >= 1),
    first_seen_at     timestamptz NOT NULL DEFAULT now(),
    last_seen_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT payment_attempt_outcomes_dedup_uq UNIQUE (payment_intent_id, dedup_key)
);

CREATE INDEX payment_attempt_outcomes_funnel_idx
    ON payment_attempt_outcomes (org_id, outcome, first_seen_at);

COMMENT ON TABLE payment_attempt_outcomes IS
    'One row per distinct payment attempt outcome a provider reported (declined or paid). Informational only: no payment state is derived from it. Holds no buyer data.';
COMMENT ON COLUMN payment_attempt_outcomes.provider IS
    'payment_intents.provider of the payment.';
COMMENT ON COLUMN payment_attempt_outcomes.outcome IS
    'declined: this attempt failed, the payment stays open. paid: the provider confirmed the payment (at most one row per payment intent).';
COMMENT ON COLUMN payment_attempt_outcomes.source IS
    'webhook: a verified provider notification. status: read back from the provider by a job.';
COMMENT ON COLUMN payment_attempt_outcomes.decline_code IS
    'The provider''s own decline code. NULL when the provider gave none.';
COMMENT ON COLUMN payment_attempt_outcomes.decline_reason IS
    'The provider''s decline reason text, at most 200 characters.';
COMMENT ON COLUMN payment_attempt_outcomes.method IS
    'How the buyer tried to pay (card, bit, applepay, googlepay). NULL when unknown.';
COMMENT ON COLUMN payment_attempt_outcomes.card_brand IS
    'Card brand as the provider names it. NULL when unknown.';
COMMENT ON COLUMN payment_attempt_outcomes.installments IS
    'Number of installments of the attempt. NULL when unknown.';
COMMENT ON COLUMN payment_attempt_outcomes.foreign_card IS
    'true when the provider calls the card foreign, false when local, NULL when unknown.';
COMMENT ON COLUMN payment_attempt_outcomes.card_last4 IS
    'Last four digits of the card. The full mask and the expiry date are never stored.';
COMMENT ON COLUMN payment_attempt_outcomes.dedup_key IS
    'What makes the attempt distinct within its payment intent: SHA-256 of the notification body for a declined webhook, status:<code>:<method> for a polled decline, the constant paid for the paid attempt.';
COMMENT ON COLUMN payment_attempt_outcomes.seen_count IS
    'How many times this same outcome was reported (redeliveries included). Polling a decline never increases it.';
COMMENT ON COLUMN payment_attempt_outcomes.first_seen_at IS
    'When arena first learned of the attempt.';
COMMENT ON COLUMN payment_attempt_outcomes.last_seen_at IS
    'When the outcome was last reported.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS payment_attempt_outcomes;
