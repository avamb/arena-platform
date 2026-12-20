-- +goose Up
-- The organizer's sales funnel grows from six to nine steps. Two of the new
-- ones are counted in sales_funnel_daily: tickets_click (the buyer pressed the
-- tickets button, sent by the public beacon) and add_payment_info (the payment
-- form is complete, written by the server). accept_terms is read from
-- checkout_consents and is never stored here.
SET LOCAL lock_timeout = '5s';

ALTER TABLE sales_funnel_daily DROP CONSTRAINT sales_funnel_daily_step_check;
ALTER TABLE sales_funnel_daily ADD CONSTRAINT sales_funnel_daily_step_check
    CHECK (step IN ('view', 'tickets_click', 'session_open', 'seats_chosen', 'add_payment_info', 'outbound_click'));

-- +goose Down
SET LOCAL lock_timeout = '5s';

DELETE FROM sales_funnel_daily WHERE step IN ('tickets_click', 'add_payment_info');
ALTER TABLE sales_funnel_daily DROP CONSTRAINT sales_funnel_daily_step_check;
ALTER TABLE sales_funnel_daily ADD CONSTRAINT sales_funnel_daily_step_check
    CHECK (step IN ('view', 'session_open', 'seats_chosen', 'outbound_click'));
