-- 0227_early_provider_refunds.sql — a provider refund that arrived before
-- arena learned which payment it belongs to (money-checks audit 2026-12,
-- defect D2).
--
-- A hosted Checkout Session payment is filed under its cs_… id; the pi_… a
-- refund event names is stored (payment_intents.provider_charge_ref) only by
-- the checkout.session.completed event. When the organizer refunds in the
-- provider dashboard before that event was processed, the refund event
-- matches no payment and used to be acknowledged and forgotten; the later
-- success then shipped tickets for money that was already back.
--
-- refunds.RecordDashboardRefund now remembers such an event here (only while
-- the organization has a payment still waiting for its success, so foreign
-- refunds of the organizer's other sites do not pile up), and the payment
-- webhook checks this table, under the same advisory lock, before it pays an
-- order for that charge reference: a match parks the payment, the checkout
-- and the order in manual_review (failure_code refunded_before_payment) and
-- issues nothing. The ops watchdog alerts on manual_review.
--
--   provider_charge_ref        the pi_… the refund event names.
--   provider_refund_id         the provider's refund id (re_…).
--   amount, currency           what the event said; a hint, never trusted.
--   matched_payment_intent_id  the payment a later success linked it to.
--
-- No permission is seeded, so the superadmin parity guard has nothing to
-- check.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE early_provider_refunds (
    id                        uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id                    uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    provider                  text        NOT NULL,
    provider_charge_ref       text        NOT NULL,
    provider_refund_id        text        NOT NULL,
    amount                    bigint,
    currency                  text,
    received_at               timestamptz NOT NULL DEFAULT now(),
    matched_payment_intent_id uuid        REFERENCES payment_intents(id) ON DELETE SET NULL,
    matched_at                timestamptz,
    CONSTRAINT early_provider_refunds_refund_uq UNIQUE (org_id, provider, provider_refund_id)
);

CREATE INDEX early_provider_refunds_charge_idx
    ON early_provider_refunds (org_id, provider, provider_charge_ref);

COMMENT ON TABLE early_provider_refunds IS
    'D2 (money-checks 2026-12): a verified provider refund event that matched no '
    'payment yet. A later success for the same charge reference is parked in '
    'manual_review instead of issuing tickets.';

-- +goose Down
DROP TABLE IF EXISTS early_provider_refunds;
