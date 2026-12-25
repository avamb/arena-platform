-- +goose Up
-- What the provider answered when the job payment.unconfirmed_check asked it
-- about a payment arena still holds as not paid. It lives beside
-- payment_intents: the job never updates a payment, so it cannot get in the
-- way of the notification that settles it. No payment, order, hold or ticket
-- state is derived from it, only operator alerts. Holds no buyer data.
SET LOCAL lock_timeout = '5s';

-- payment_intents is altered first: the strongest lock is taken at once. After
-- the weaker locks of the new table and index it would deadlock with a
-- notification that has read the payment and is about to update it.
--
-- The configuration a payment was started with. Events and answers of a
-- configuration of the other mode never touch the payment (paymentmode).
ALTER TABLE payment_intents
    ADD COLUMN provider_config_id uuid REFERENCES payment_provider_configs(id) ON DELETE SET NULL,
    ADD COLUMN provider_mode      text CHECK (provider_mode IN ('test', 'live'));
COMMENT ON COLUMN payment_intents.provider_config_id IS
    'The payment configuration the payment was started with. NULL: none, or the payment is older than this column.';
COMMENT ON COLUMN payment_intents.provider_mode IS
    'Mode (test or live) of that configuration. Only a configuration of the same mode settles, fails, refunds or disputes the payment. NULL: not recorded.';

CREATE TABLE payment_provider_checks (
    payment_intent_id uuid        PRIMARY KEY REFERENCES payment_intents(id) ON DELETE CASCADE,
    attempts          integer     NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    last_outcome      text        NOT NULL CHECK (last_outcome IN ('paid', 'open', 'closed_unpaid', 'not_a_page', 'error')),
    last_checked_at   timestamptz NOT NULL,
    next_check_at     timestamptz,
    paid_seen_at      timestamptz,
    unreadable_since  timestamptz,
    last_error        text        CHECK (char_length(last_error) BETWEEN 1 AND 300),
    charge_ref        text        CHECK (char_length(charge_ref) BETWEEN 1 AND 255),
    config_id         uuid        REFERENCES payment_provider_configs(id) ON DELETE SET NULL,
    created_at        timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX payment_provider_checks_paid_idx
    ON payment_provider_checks (paid_seen_at) WHERE paid_seen_at IS NOT NULL;
CREATE INDEX payment_provider_checks_unreadable_idx
    ON payment_provider_checks (unreadable_since) WHERE unreadable_since IS NOT NULL;

-- The job looks for payments to ask about every minute.
CREATE INDEX payment_intents_unconfirmed_idx
    ON payment_intents (created_at)
    WHERE state NOT IN ('succeeded', 'manual_review') AND provider_payment_id IS NOT NULL;

COMMENT ON TABLE payment_provider_checks IS
    'One row per payment the job payment.unconfirmed_check asked its provider about. Informational: only operator alerts are derived from it.';
COMMENT ON COLUMN payment_provider_checks.attempts IS
    'How many times the provider was asked.';
COMMENT ON COLUMN payment_provider_checks.last_outcome IS
    'paid: the provider took the money. open: not paid yet. closed_unpaid: not paid and never will be. not_a_page: the id names no payment page. error: no configuration of the organization gave an answer.';
COMMENT ON COLUMN payment_provider_checks.last_checked_at IS
    'When the provider was last asked.';
COMMENT ON COLUMN payment_provider_checks.next_check_at IS
    'When to ask again. NULL: never again.';
COMMENT ON COLUMN payment_provider_checks.paid_seen_at IS
    'When the provider first answered that the payment is paid.';
COMMENT ON COLUMN payment_provider_checks.unreadable_since IS
    'First failed question of the current run of failures. NULL after any answer.';
COMMENT ON COLUMN payment_provider_checks.last_error IS
    'Why the last question failed. No buyer data.';
COMMENT ON COLUMN payment_provider_checks.charge_ref IS
    'The provider''s own id of the payment on a paid page. A refund event that arrives before the payment is known names it.';
COMMENT ON COLUMN payment_provider_checks.config_id IS
    'The payment configuration that gave the last answer. It is asked first next time.';

ALTER TABLE early_provider_refunds
    ADD COLUMN provider_mode text CHECK (provider_mode IN ('test', 'live'));
COMMENT ON COLUMN early_provider_refunds.provider_mode IS
    'Mode of the payment configuration that verified the event. NULL: not recorded.';

ALTER TABLE payment_dispute_packages ADD COLUMN provider_files_account text;
COMMENT ON COLUMN payment_dispute_packages.provider_files_account IS
    'Which key uploaded provider_file_ids (a one-way fingerprint, never the key). The ids are used again only with the same one.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE payment_dispute_packages DROP COLUMN IF EXISTS provider_files_account;
ALTER TABLE early_provider_refunds DROP COLUMN IF EXISTS provider_mode;
ALTER TABLE payment_intents
    DROP COLUMN IF EXISTS provider_mode,
    DROP COLUMN IF EXISTS provider_config_id;

DROP INDEX IF EXISTS payment_intents_unconfirmed_idx;
DROP TABLE IF EXISTS payment_provider_checks;
