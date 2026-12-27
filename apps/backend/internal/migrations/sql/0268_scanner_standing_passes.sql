-- 0268_scanner_standing_passes.sql — door controllers (spec 75, sections 2-4).
--
--   scanner_passes.kind = 'standing'   a controller of EVERY live date of the
--                           organization, the ones created later included.
--                           valid_from is set, valid_until is NULL (until it
--                           is turned off) or after valid_from. It has no
--                           scanner_pass_sessions rows.
--   scanner_passes.controller_name     the name of the controller; when set,
--                           every device of the pass gets it whatever the app
--                           sent at pairing.
--   scanner_pairing_codes.replace_device   the first device paired with the
--                           code takes the place of the pass's older devices;
--                           the pairing clears the flag.
--   scanner_devices.replaced_at    when another phone took the place of the
--                           device: from then on it is in the state of a
--                           device of a closed pass (it may only send what it
--                           checked before, for 24 hours).
--   scanner_pass_scope      THE dates a pass may check, one row per pass and
--                           date: the rows of scanner_pass_sessions for a
--                           standard or demo pass, and for a standing pass
--                           the live dates of its organization (no draft, no
--                           partner date; a date of an event taken back to
--                           draft only while it has an active ticket), every
--                           category. Every query that
--                           asks "may this pass check this date" reads this
--                           view. standing tells the two apart: the readers
--                           keep a standing pass to the dates an organizer
--                           device sees (end_at not older than its limit).
--   scanner_pass_ticket_allowed        reads the view; the rule itself is the
--                           one of 0237.
--   scanner_pass_emails     when a pairing link was mailed (the hourly
--                           limits). No address and no code: email_hash is
--                           SHA-256 hex.
--   scanner_reminders       reminders already sent to a person about a date;
--                           a date moved to another start gets new ones.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE scanner_passes
    ADD COLUMN controller_name text,
    ADD CONSTRAINT scanner_passes_controller_name_check CHECK (
        controller_name IS NULL OR (length(btrim(controller_name)) > 0 AND length(controller_name) <= 80)),
    DROP CONSTRAINT scanner_passes_kind_check,
    ADD CONSTRAINT scanner_passes_kind_check CHECK (kind IN ('standard', 'demo', 'standing')),
    DROP CONSTRAINT scanner_passes_window_check,
    ADD CONSTRAINT scanner_passes_window_check CHECK (
        (kind = 'demo' AND valid_from IS NULL AND valid_until IS NULL)
        OR (kind = 'standard' AND valid_from IS NOT NULL AND valid_until IS NOT NULL
            AND valid_until > valid_from)
        OR (kind = 'standing' AND valid_from IS NOT NULL
            AND (valid_until IS NULL OR valid_until > valid_from)));

ALTER TABLE scanner_pairing_codes
    ADD COLUMN replace_device boolean NOT NULL DEFAULT false;

ALTER TABLE scanner_devices
    ADD COLUMN replaced_at timestamptz,
    ADD CONSTRAINT scanner_devices_replaced_check CHECK (replaced_at IS NULL OR pass_id IS NOT NULL);

-- The socket of a replaced phone closes at once.
DROP TRIGGER scanner_app_notify_device_upd ON scanner_devices;
CREATE TRIGGER scanner_app_notify_device_upd
    AFTER UPDATE ON scanner_devices
    FOR EACH ROW
    WHEN (OLD.revoked_at IS DISTINCT FROM NEW.revoked_at
       OR OLD.replaced_at IS DISTINCT FROM NEW.replaced_at
       OR OLD.pass_id    IS DISTINCT FROM NEW.pass_id
       OR OLD.user_id    IS DISTINCT FROM NEW.user_id
       OR OLD.org_id     IS DISTINCT FROM NEW.org_id)
    EXECUTE FUNCTION scanner_app_notify_device();

-- A plpgsql function, not a subquery or an SQL function (the planner opens the
-- tables of both): a reader of the view then touches tickets only for a date of
-- a draft event, and never waits for a lock on them otherwise.
-- +goose StatementBegin
CREATE FUNCTION scanner_session_has_active_ticket(p_session uuid)
RETURNS boolean LANGUAGE plpgsql STABLE AS $$
BEGIN
    RETURN EXISTS (SELECT 1 FROM tickets t WHERE t.session_id = p_session AND t.status = 'active');
END;
$$;
-- +goose StatementEnd

CREATE VIEW scanner_pass_scope AS
SELECT ps.pass_id, ps.session_id, ps.all_tiers, ps.sector_plan_version_id, ps.sector_keys, false AS standing
FROM   scanner_pass_sessions ps
UNION ALL
SELECT p.id, s.id, true, NULL::uuid, NULL::text[], true
FROM   scanner_passes p
JOIN   events e   ON e.org_id = p.org_id AND e.deleted_at IS NULL
JOIN   sessions s ON s.event_id = e.id AND s.deleted_at IS NULL
                 AND s.status IN ('scheduled', 'completed', 'cancelled')
                 AND s.sales_mode <> 'external'
WHERE  p.kind = 'standing'
  AND  (e.status <> 'draft' OR scanner_session_has_active_ticket(s.id));

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION scanner_pass_ticket_allowed(p_pass uuid, p_session uuid, p_tier uuid, p_seat text, p_ticket uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
SELECT CASE WHEN p_pass IS NULL THEN true ELSE COALESCE((
    SELECT CASE WHEN ps.sector_plan_version_id IS NULL THEN
        ps.all_tiers OR p_tier IS NULL OR EXISTS (
            SELECT 1 FROM scanner_pass_tiers pt WHERE pt.pass_id = p_pass
              AND pt.session_id = p_session AND pt.tier_id = p_tier)
    ELSE p_seat IS NULL OR EXISTS (
        SELECT 1 FROM scanner_ticket_seat_provenance prov
        LEFT JOIN session_seats ss ON ss.session_id = p_session AND ss.seat_key = p_seat
        WHERE prov.ticket_id = p_ticket AND prov.session_id = p_session AND prov.seat_key = p_seat
          AND ((prov.kind = 'ga_unit' AND (ss.kind IS NULL OR ss.kind = 'ga_unit')) OR (prov.kind = 'seat' AND ss.kind = 'seat'
               AND s.seating_plan_version_id = ps.sector_plan_version_id
               AND EXISTS (SELECT 1 FROM scanner_pass_sector_seats x
                           WHERE x.pass_id = p_pass AND x.session_id = p_session AND x.seat_key = p_seat))))
    END
    FROM scanner_pass_scope ps JOIN sessions s ON s.id = ps.session_id
    WHERE ps.pass_id = p_pass AND ps.session_id = p_session), false) END
$$;
-- +goose StatementEnd

CREATE TABLE scanner_pass_emails (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    org_id     uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    pass_id    uuid        NOT NULL REFERENCES scanner_passes(id) ON DELETE CASCADE,
    email_hash text        NOT NULL,
    created_at timestamptz NOT NULL,
    CONSTRAINT scanner_pass_emails_hash_check CHECK (email_hash ~ '^[0-9a-f]{64}$')
);

CREATE INDEX scanner_pass_emails_org_idx   ON scanner_pass_emails (org_id, created_at);
CREATE INDEX scanner_pass_emails_email_idx ON scanner_pass_emails (email_hash, created_at);
CREATE INDEX scanner_pass_emails_pass_idx  ON scanner_pass_emails (pass_id);

CREATE TABLE scanner_reminders (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id     uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    session_id uuid        NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    start_at   timestamptz NOT NULL,
    kind       text        NOT NULL,
    user_id    uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT scanner_reminders_kind_check CHECK (kind IN ('day', 'soon')),
    CONSTRAINT scanner_reminders_once_uq UNIQUE (session_id, start_at, kind, user_id)
);

CREATE INDEX scanner_reminders_org_idx  ON scanner_reminders (org_id);
CREATE INDEX scanner_reminders_user_idx ON scanner_reminders (user_id);

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE scanner_reminders;
DROP TABLE scanner_pass_emails;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION scanner_pass_ticket_allowed(p_pass uuid, p_session uuid, p_tier uuid, p_seat text, p_ticket uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
SELECT CASE WHEN p_pass IS NULL THEN true ELSE COALESCE((
    SELECT CASE WHEN ps.sector_plan_version_id IS NULL THEN
        ps.all_tiers OR p_tier IS NULL OR EXISTS (
            SELECT 1 FROM scanner_pass_tiers pt WHERE pt.pass_id = p_pass
              AND pt.session_id = p_session AND pt.tier_id = p_tier)
    ELSE p_seat IS NULL OR EXISTS (
        SELECT 1 FROM scanner_ticket_seat_provenance prov
        LEFT JOIN session_seats ss ON ss.session_id = p_session AND ss.seat_key = p_seat
        WHERE prov.ticket_id = p_ticket AND prov.session_id = p_session AND prov.seat_key = p_seat
          AND ((prov.kind = 'ga_unit' AND (ss.kind IS NULL OR ss.kind = 'ga_unit')) OR (prov.kind = 'seat' AND ss.kind = 'seat'
               AND s.seating_plan_version_id = ps.sector_plan_version_id
               AND EXISTS (SELECT 1 FROM scanner_pass_sector_seats x
                           WHERE x.pass_id = p_pass AND x.session_id = p_session AND x.seat_key = p_seat))))
    END
    FROM scanner_pass_sessions ps JOIN sessions s ON s.id = ps.session_id
    WHERE ps.pass_id = p_pass AND ps.session_id = p_session), false) END
$$;
-- +goose StatementEnd

DROP VIEW scanner_pass_scope;
DROP FUNCTION scanner_session_has_active_ticket(uuid);

ALTER TABLE scanner_pairing_codes DROP COLUMN replace_device;

DROP TRIGGER scanner_app_notify_device_upd ON scanner_devices;
CREATE TRIGGER scanner_app_notify_device_upd
    AFTER UPDATE ON scanner_devices
    FOR EACH ROW
    WHEN (OLD.revoked_at IS DISTINCT FROM NEW.revoked_at
       OR OLD.pass_id    IS DISTINCT FROM NEW.pass_id
       OR OLD.user_id    IS DISTINCT FROM NEW.user_id
       OR OLD.org_id     IS DISTINCT FROM NEW.org_id)
    EXECUTE FUNCTION scanner_app_notify_device();

-- The older code would take a replaced phone for a working one.
UPDATE scanner_devices
SET    revoked_at = now(), revoke_reason = 'device_replaced'
WHERE  replaced_at IS NOT NULL AND revoked_at IS NULL;

ALTER TABLE scanner_devices
    DROP CONSTRAINT scanner_devices_replaced_check,
    DROP COLUMN replaced_at;

-- The older code knows no standing pass: each one becomes a turned-off
-- standard pass without dates, so its history stays and nothing is widened.
UPDATE scanner_passes
SET    kind = 'standard', revoked_at = COALESCE(revoked_at, now()),
       valid_until = COALESCE(valid_until, GREATEST(now(), valid_from + interval '1 second'))
WHERE  kind = 'standing';

ALTER TABLE scanner_passes
    DROP CONSTRAINT scanner_passes_window_check,
    ADD CONSTRAINT scanner_passes_window_check CHECK (
        (kind = 'demo' AND valid_from IS NULL AND valid_until IS NULL)
        OR (kind = 'standard' AND valid_from IS NOT NULL AND valid_until IS NOT NULL
            AND valid_until > valid_from)),
    DROP CONSTRAINT scanner_passes_kind_check,
    ADD CONSTRAINT scanner_passes_kind_check CHECK (kind IN ('standard', 'demo')),
    DROP CONSTRAINT scanner_passes_controller_name_check,
    DROP COLUMN controller_name;
