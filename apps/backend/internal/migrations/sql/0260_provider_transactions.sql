-- +goose Up
-- What a payment provider's own books say about arena's payments: the list of
-- money movements (payments, refunds, chargebacks, chargeback reversals) the
-- provider reports, each compared with what arena knows. Written by the
-- payment.allpay_reconcile worker job. Informational only: no payment, refund,
-- dispute, order or ticket state is derived from these tables, and nothing
-- reads them to move money.
--
-- No buyer data: no name, e-mail, phone, ID number or card digits. Only
-- movements whose order is a payment of the same organization are stored: the
-- same provider login may serve the organizer's other sites.
SET LOCAL lock_timeout = '5s';

CREATE TABLE provider_transactions (
    id                      uuid        NOT NULL DEFAULT uuidv7() PRIMARY KEY,
    provider                text        NOT NULL CHECK (char_length(provider) BETWEEN 1 AND 50),
    config_id               uuid        NOT NULL REFERENCES payment_provider_configs(id) ON DELETE CASCADE,
    org_id                  uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    provider_transaction_id text        NOT NULL CHECK (char_length(provider_transaction_id) BETWEEN 1 AND 64),
    type                    text        NOT NULL CHECK (type IN ('payment', 'refund', 'chargeback', 'chargeback_revert')),
    parent_transaction_id   text        CHECK (char_length(parent_transaction_id) BETWEEN 1 AND 64),
    order_ref               text        NOT NULL CHECK (char_length(order_ref) BETWEEN 1 AND 255),
    payment_intent_id       uuid        NOT NULL REFERENCES payment_intents(id) ON DELETE CASCADE,
    amount_minor            bigint      NOT NULL,
    currency                text        NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    occurred_at             timestamptz NOT NULL,
    method                  text        CHECK (char_length(method) BETWEEN 1 AND 32),
    card_brand              text        CHECK (char_length(card_brand) BETWEEN 1 AND 40),
    installments            integer     CHECK (installments BETWEEN 1 AND 99),
    foreign_card            boolean,
    test_mode               boolean,
    finding                 text        NOT NULL DEFAULT 'pending'
                                        CHECK (finding IN ('pending', 'ok', 'unexplained', 'chargeback')),
    finding_reason          text        CHECK (char_length(finding_reason) BETWEEN 1 AND 200),
    alerted_at              timestamptz,
    first_seen_at           timestamptz NOT NULL DEFAULT now(),
    last_seen_at            timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT provider_transactions_config_tx_uq UNIQUE (config_id, provider_transaction_id)
);

CREATE INDEX provider_transactions_payment_idx
    ON provider_transactions (payment_intent_id);
CREATE INDEX provider_transactions_open_idx
    ON provider_transactions (config_id, payment_intent_id)
    WHERE finding <> 'ok' AND alerted_at IS NULL;

CREATE TABLE provider_transaction_cursors (
    config_id      uuid        NOT NULL PRIMARY KEY REFERENCES payment_provider_configs(id) ON DELETE CASCADE,
    synced_through date,
    window_from    date,
    window_to      date,
    next_page      integer     NOT NULL DEFAULT 1 CHECK (next_page >= 1),
    window_rows    integer     NOT NULL DEFAULT 0 CHECK (window_rows >= 0),
    first_run_at   timestamptz NOT NULL DEFAULT now(),
    last_run_at    timestamptz,
    completed_at   timestamptz,
    last_error     text        CHECK (char_length(last_error) BETWEEN 1 AND 500),
    CONSTRAINT provider_transaction_cursors_window_check
        CHECK ((window_from IS NULL) = (window_to IS NULL) AND (window_from IS NULL OR window_from <= window_to))
);

COMMENT ON TABLE provider_transactions IS
    'One row per money movement a payment provider reports for a payment of arena, with the result of comparing it with arena''s books. Informational only: no state is derived from it. Holds no buyer data.';
COMMENT ON COLUMN provider_transactions.provider IS
    'payment_intents.provider of the payment.';
COMMENT ON COLUMN provider_transactions.config_id IS
    'The provider configuration whose login listed the movement.';
COMMENT ON COLUMN provider_transactions.provider_transaction_id IS
    'The provider''s own id of the movement.';
COMMENT ON COLUMN provider_transactions.type IS
    'payment, refund, chargeback, or chargeback_revert (a chargeback decided for the merchant).';
COMMENT ON COLUMN provider_transactions.parent_transaction_id IS
    'The provider''s id of the original payment of a refund or chargeback.';
COMMENT ON COLUMN provider_transactions.order_ref IS
    'The order reference the provider holds; equals payment_intents.provider_payment_id.';
COMMENT ON COLUMN provider_transactions.payment_intent_id IS
    'The payment the movement belongs to, always of the same organization.';
COMMENT ON COLUMN provider_transactions.amount_minor IS
    'Signed, in minor units of currency: negative for a refund and a chargeback.';
COMMENT ON COLUMN provider_transactions.currency IS
    'The currency the card was charged in.';
COMMENT ON COLUMN provider_transactions.occurred_at IS
    'When the money moved, by the provider''s clock.';
COMMENT ON COLUMN provider_transactions.method IS
    'card, bit, applepay or googlepay. NULL when unknown.';
COMMENT ON COLUMN provider_transactions.card_brand IS
    'Card brand as the provider names it. NULL when unknown.';
COMMENT ON COLUMN provider_transactions.installments IS
    'Number of installments. NULL when unknown.';
COMMENT ON COLUMN provider_transactions.foreign_card IS
    'true when the provider calls the card foreign. NULL when unknown.';
COMMENT ON COLUMN provider_transactions.test_mode IS
    'true for a test movement. NULL when the provider did not say.';
COMMENT ON COLUMN provider_transactions.finding IS
    'pending: not judged yet, or arena''s side is still open (a refund call without an answer, a payment minutes old); judged again every pass. ok: arena knows it. unexplained: arena does not know it or disagrees, see finding_reason. chargeback: a chargeback arena has no dispute for, or a chargeback reversal. ok is also a chargeback with a dispute: the dispute watch tells the operator about it. Findings of a test configuration are stored and never reported.';
COMMENT ON COLUMN provider_transactions.finding_reason IS
    'Why, as comma-separated codes of the reconcile job.';
COMMENT ON COLUMN provider_transactions.alerted_at IS
    'When the operator alert about this movement was really delivered. NULL on an unexplained or chargeback row of a live configuration means the next pass sends it again. A row is reported once and not judged again after that.';
COMMENT ON COLUMN provider_transactions.first_seen_at IS
    'When arena first read the movement.';
COMMENT ON COLUMN provider_transactions.last_seen_at IS
    'When the provider last listed the movement.';
COMMENT ON TABLE provider_transaction_cursors IS
    'How far the provider''s list of money movements has been read, per provider configuration.';
COMMENT ON COLUMN provider_transaction_cursors.synced_through IS
    'Last day (in the provider''s time zone) that was read completely. NULL before the first complete window.';
COMMENT ON COLUMN provider_transaction_cursors.window_from IS
    'First day of the window being read; NULL between windows. A window larger than one pass may read is continued by the next pass.';
COMMENT ON COLUMN provider_transaction_cursors.window_to IS
    'Last day of the window being read.';
COMMENT ON COLUMN provider_transaction_cursors.next_page IS
    'The page of the window to read next.';
COMMENT ON COLUMN provider_transaction_cursors.window_rows IS
    'Movements received from the window so far, compared with the provider''s total at its end.';
COMMENT ON COLUMN provider_transaction_cursors.last_run_at IS
    'When this configuration was last read or tried; the one read longest ago goes first.';
COMMENT ON COLUMN provider_transaction_cursors.first_run_at IS
    'When this configuration was first read or tried.';
COMMENT ON COLUMN provider_transaction_cursors.completed_at IS
    'When a window was last read completely, NULL if none ever was. An operator is told when that is more than a day ago (counted from first_run_at while it is NULL).';
COMMENT ON COLUMN provider_transaction_cursors.last_error IS
    'Why the last read stopped, at most 500 characters. NULL when it did not fail.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS provider_transaction_cursors;
DROP TABLE IF EXISTS provider_transactions;
