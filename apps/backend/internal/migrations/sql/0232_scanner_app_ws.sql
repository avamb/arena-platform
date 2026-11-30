-- 0232_scanner_app_ws.sql — the hint channel of the door-control app (spec 69
-- section 5.3, task MA-16).
--
--   scanner_ws_tickets       a one-time ticket to open the socket
--                            (GET /v1/scanner-app/ws?ticket=...). It is issued
--                            for a device token by POST /v1/scanner-app/ws-ticket,
--                            lives 30 seconds and is DELETED by the connect
--                            that uses it, so a ticket opens one socket at
--                            most. Only the SHA-256 of the ticket is stored;
--                            the device token itself never goes into a URL.
--
--   NOTIFY scanner_app       the fan-out between arena-api processes. Every
--                            process with an open socket LISTENs on one
--                            connection of its own. Postgres delivers a
--                            notification only when the writing transaction
--                            COMMITS (never for a rollback), and collapses
--                            equal payloads of one transaction, so the journal
--                            triggers of 0231 can notify per row. Payloads
--                            are ids only, never guest data:
--                              s:<session uuid>   the scanner journal of the
--                                                 date got a row;
--                              d:<device uuid>    a device was revoked,
--                                                 moved or deleted;
--                              p:<pass uuid>      a pass was revoked, its
--                                                 window or kind changed, or
--                                                 its list of dates changed.
--                            A socket re-reads its device and its dates on d:
--                            and p:, and every 15 seconds anyway (a membership
--                            lost, an organization archived, a window that
--                            ended by the clock write nothing here).

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE scanner_ws_tickets (
    ticket_hash text        PRIMARY KEY,
    org_id      uuid        NOT NULL,
    device_id   uuid        NOT NULL,
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT scanner_ws_tickets_device_fk FOREIGN KEY (device_id, org_id)
        REFERENCES scanner_devices (id, org_id) ON DELETE CASCADE,
    CONSTRAINT scanner_ws_tickets_hash_check CHECK (ticket_hash ~ '^[0-9a-f]{64}$')
);

-- The live tickets of a device (the per-device limit).
CREATE INDEX scanner_ws_tickets_device_idx ON scanner_ws_tickets (device_id, expires_at);
-- The cleanup of expired tickets.
CREATE INDEX scanner_ws_tickets_expires_idx ON scanner_ws_tickets (expires_at);

-- The journal note of 0231, plus a notification when a row was written.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION scanner_copy_journal_note(p_session uuid, p_ticket uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF p_session IS NULL THEN
        RETURN;
    END IF;
    INSERT INTO scanner_copy_journal (session_id, ticket_id)
    VALUES (p_session, p_ticket)
    ON CONFLICT (xid, session_id, ticket_id) DO NOTHING;
    IF FOUND THEN
        PERFORM pg_notify('scanner_app', 's:' || p_session::text);
    END IF;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_app_notify_device() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('scanner_app', 'd:' || OLD.id::text);
    ELSE
        PERFORM pg_notify('scanner_app', 'd:' || NEW.id::text);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_app_notify_pass() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('scanner_app', 'p:' || OLD.id::text);
    ELSE
        PERFORM pg_notify('scanner_app', 'p:' || NEW.id::text);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_app_notify_pass_session() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        PERFORM pg_notify('scanner_app', 'p:' || OLD.pass_id::text);
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        PERFORM pg_notify('scanner_app', 'p:' || NEW.pass_id::text);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- A token refresh and last_seen_at write scanner_devices all the time: only
-- the columns that change what the device may hear notify.
CREATE TRIGGER scanner_app_notify_device_upd
    AFTER UPDATE ON scanner_devices
    FOR EACH ROW
    WHEN (OLD.revoked_at IS DISTINCT FROM NEW.revoked_at
       OR OLD.pass_id    IS DISTINCT FROM NEW.pass_id
       OR OLD.user_id    IS DISTINCT FROM NEW.user_id
       OR OLD.org_id     IS DISTINCT FROM NEW.org_id)
    EXECUTE FUNCTION scanner_app_notify_device();

CREATE TRIGGER scanner_app_notify_device_del
    AFTER DELETE ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_app_notify_device();

CREATE TRIGGER scanner_app_notify_pass_upd
    AFTER UPDATE ON scanner_passes
    FOR EACH ROW
    WHEN (OLD.revoked_at  IS DISTINCT FROM NEW.revoked_at
       OR OLD.valid_from  IS DISTINCT FROM NEW.valid_from
       OR OLD.valid_until IS DISTINCT FROM NEW.valid_until
       OR OLD.kind        IS DISTINCT FROM NEW.kind)
    EXECUTE FUNCTION scanner_app_notify_pass();

CREATE TRIGGER scanner_app_notify_pass_del
    AFTER DELETE ON scanner_passes
    FOR EACH ROW EXECUTE FUNCTION scanner_app_notify_pass();

CREATE TRIGGER scanner_app_notify_pass_sessions
    AFTER INSERT OR UPDATE OR DELETE ON scanner_pass_sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_app_notify_pass_session();

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TRIGGER IF EXISTS scanner_app_notify_pass_sessions ON scanner_pass_sessions;
DROP TRIGGER IF EXISTS scanner_app_notify_pass_del ON scanner_passes;
DROP TRIGGER IF EXISTS scanner_app_notify_pass_upd ON scanner_passes;
DROP TRIGGER IF EXISTS scanner_app_notify_device_del ON scanner_devices;
DROP TRIGGER IF EXISTS scanner_app_notify_device_upd ON scanner_devices;

DROP FUNCTION IF EXISTS scanner_app_notify_pass_session();
DROP FUNCTION IF EXISTS scanner_app_notify_pass();
DROP FUNCTION IF EXISTS scanner_app_notify_device();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION scanner_copy_journal_note(p_session uuid, p_ticket uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF p_session IS NULL THEN
        RETURN;
    END IF;
    INSERT INTO scanner_copy_journal (session_id, ticket_id)
    VALUES (p_session, p_ticket)
    ON CONFLICT (xid, session_id, ticket_id) DO NOTHING;
END;
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS scanner_ws_tickets;
