-- +goose Up
-- Progress of closing unpaid AllPay payment links whose order is over: the
-- buyer cancelled, the hold expired, the shop order was closed. Written by the
-- payment.allpay_cancel_links worker job only. The release of seats and goods
-- never waits for it and never reads it. payment_intents.state is NOT changed
-- by a cancellation, so a payment that arrives anyway is still handled as a
-- late payment.
--
-- No buyer data.
SET LOCAL lock_timeout = '5s';

CREATE TABLE payment_link_cancellations (
    payment_intent_id uuid        NOT NULL PRIMARY KEY REFERENCES payment_intents(id) ON DELETE CASCADE,
    outcome           text        NOT NULL
                                  CHECK (outcome IN ('pending', 'cancelled', 'already_cancelled', 'already_paid', 'not_found', 'gave_up')),
    attempts          integer     NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    next_attempt_at   timestamptz,
    last_error        text        CHECK (char_length(last_error) BETWEEN 1 AND 500),
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT payment_link_cancellations_next_check CHECK ((outcome = 'pending') = (next_attempt_at IS NOT NULL))
);

CREATE INDEX payment_link_cancellations_pending_idx
    ON payment_link_cancellations (next_attempt_at)
    WHERE outcome = 'pending';

-- The job looks for new candidates every half a minute.
CREATE INDEX payment_intents_allpay_unpaid_idx
    ON payment_intents (created_at)
    WHERE provider = 'allpay' AND state IN ('created', 'requires_action', 'processing');

COMMENT ON TABLE payment_link_cancellations IS
    'One row per unpaid AllPay payment link the job payment.allpay_cancel_links asked AllPay to close. Informational: no payment, order, hold or ticket state is derived from it.';
COMMENT ON COLUMN payment_link_cancellations.payment_intent_id IS
    'The payment whose link is closed. Its own state is not changed by the cancellation.';
COMMENT ON COLUMN payment_link_cancellations.outcome IS
    'pending: not closed yet, asked again at next_attempt_at while the payment is still unpaid and its order still over. cancelled / already_cancelled: AllPay confirms the link is closed. already_paid: AllPay reports it paid, the webhook settles it (for an order with tickets the payment check too). not_found: AllPay has no such order. gave_up: not confirmed after the last attempt, the link ends at its own expiry time.';
COMMENT ON COLUMN payment_link_cancellations.attempts IS
    'How many times AllPay was asked.';
COMMENT ON COLUMN payment_link_cancellations.next_attempt_at IS
    'When AllPay is asked again. NULL once the outcome is final.';
COMMENT ON COLUMN payment_link_cancellations.last_error IS
    'Why the last attempt did not close the link, at most 500 characters. NULL when the buyer was paying at that moment or the link is closed.';
COMMENT ON COLUMN payment_link_cancellations.created_at IS
    'When AllPay was first asked.';
COMMENT ON COLUMN payment_link_cancellations.updated_at IS
    'When AllPay was last asked.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS payment_intents_allpay_unpaid_idx;
DROP TABLE IF EXISTS payment_link_cancellations;
