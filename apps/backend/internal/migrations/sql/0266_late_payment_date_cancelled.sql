-- 0266_late_payment_date_cancelled.sql — a payment that arrived after the
-- date was cancelled or the event was deleted (owner decision 2026-12-25).
--
-- late_payments.late_case 'date_cancelled', outcome 'organizer_decides'
--     The payment is recorded as received (the order is paid), no ticket is
--     issued and arena returns nothing by itself: the organizer decides.
--
-- late_payments.organizer_notice
--     What became of the organizer's notice about such a payment: '' not told
--     yet (or none is due), 'sent' the owners were written to, 'unreachable'
--     no owner has an e-mail address or a linked Telegram, so ops.watchdog
--     tells the operator.
--
-- events.cancelled_at
--     When the whole event was cancelled (events.status). A payment after it
--     follows the same rule. NULL for an event cancelled before this column or
--     by an older image: the time is then unknown.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE late_payments
    ADD COLUMN organizer_notice text NOT NULL DEFAULT '',
    ADD CONSTRAINT late_payments_organizer_notice_check
        CHECK (organizer_notice IN ('', 'sent', 'unreachable')),
    DROP CONSTRAINT late_payments_case_check,
    ADD CONSTRAINT late_payments_case_check
        CHECK (late_case IN ('buyer_cancelled', 'delayed_notice', 'after_window', 'date_cancelled')),
    DROP CONSTRAINT late_payments_outcome_check,
    ADD CONSTRAINT late_payments_outcome_check
        CHECK (outcome IN ('reacquired', 'refund_requested', 'operator_review', 'organizer_decides'));

COMMENT ON COLUMN late_payments.organizer_notice IS
    'Notice to the organizer about a payment for a cancelled date: empty, sent or unreachable.';

ALTER TABLE events ADD COLUMN cancelled_at timestamptz;

COMMENT ON COLUMN events.cancelled_at IS
    'When the event was cancelled; kept when it is archived afterwards. NULL when it was not, or the time is unknown.';

CREATE INDEX late_payments_order_idx ON late_payments (order_id) WHERE outcome = 'organizer_decides';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS late_payments_order_idx;

ALTER TABLE events DROP COLUMN IF EXISTS cancelled_at;

-- The older code knows neither value: such a payment reads as one a person
-- must return.
UPDATE late_payments SET late_case = 'after_window', outcome = 'operator_review'
 WHERE outcome = 'organizer_decides' OR late_case = 'date_cancelled';

ALTER TABLE late_payments
    DROP CONSTRAINT IF EXISTS late_payments_organizer_notice_check,
    DROP COLUMN IF EXISTS organizer_notice,
    DROP CONSTRAINT late_payments_case_check,
    ADD CONSTRAINT late_payments_case_check
        CHECK (late_case IN ('buyer_cancelled', 'delayed_notice', 'after_window')),
    DROP CONSTRAINT late_payments_outcome_check,
    ADD CONSTRAINT late_payments_outcome_check
        CHECK (outcome IN ('reacquired', 'refund_requested', 'operator_review'));
