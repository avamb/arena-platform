-- 0233_scanner_session_report.sql — spec 69 task MA-1B.
--
--   sales_notification_subscriptions.on_session_report  the chat hears the
--       report after a date: how many got in, by category and by gate,
--       conflicts, offline uploads. Organization chats only, never the
--       operator's. On by default: it comes once per date.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE sales_notification_subscriptions
    ADD COLUMN on_session_report boolean NOT NULL DEFAULT true;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE sales_notification_subscriptions
    DROP COLUMN IF EXISTS on_session_report;
