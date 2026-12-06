-- 0233_scanner_app_vip_conflicts.sql — spec 69 tasks MA-17 and MA-18.
--
--   sales_notification_subscriptions.on_vip_scan     the chat hears "a VIP
--                                    ticket has just been admitted" (spec 40
--                                    task V2).
--   sales_notification_subscriptions.on_scan_conflict the chat hears "a
--                                    ticket got in twice" (spec 69 section
--                                    5.4, a double entry found when an
--                                    offline queue was uploaded).
--
-- Both only reach the organization's OWN chats, never the operator's, and
-- both are on by default: they fire rarely and an organizer who does not
-- want them switches them off.
--
--   scanner_scans_conflict_idx       the conflict list of a date.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE sales_notification_subscriptions
    ADD COLUMN on_vip_scan      boolean NOT NULL DEFAULT true,
    ADD COLUMN on_scan_conflict boolean NOT NULL DEFAULT true;

CREATE INDEX scanner_scans_conflict_idx ON scanner_scans (session_id, effective_at, id) WHERE conflict;

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS scanner_scans_conflict_idx;
ALTER TABLE sales_notification_subscriptions
    DROP COLUMN IF EXISTS on_scan_conflict,
    DROP COLUMN IF EXISTS on_vip_scan;
