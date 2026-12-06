-- 0233_scanner_app_ws.sql — the hint channel of the door-control app (spec 69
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
--   scanner_ws_attempts      every connect to the socket, for the per-address
--                            limit (ip_hash is the SHA-256 hex of the address,
--                            as scanner_pair_attempts). Rows older than an
--                            hour are deleted on every write.
--
--   scanner_copy_journal_xid_idx
--                            the hint poller of every arena-api process with
--                            open sockets reads the dates whose journal rows
--                            were written by transactions that ended since its
--                            last read: xid >= the previous snapshot xmin and
--                            xid < the current one (the cursor argument of
--                            0232). The journal trigger itself is NOT changed:
--                            no NOTIFY on the sales and scan commit path.
--
--   NOTIFY scanner_app       only for the rare writes that change what a
--                            socket may hear; payloads are ids only:
--                              d:<device uuid>  a device was revoked, moved
--                                               or deleted;
--                              p:<pass uuid>    a pass was revoked, its window
--                                               or kind changed, or its list
--                                               of dates changed;
--                              u:<user uuid>    a membership of the person
--                                               changed (an organizer device
--                                               may lose the right to scan).
--                            A socket re-reads its device and its dates on
--                            them, and every 15 seconds anyway (an archived
--                            organization, a window that ended by the clock).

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

CREATE TABLE scanner_ws_attempts (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ip_hash    text        NOT NULL,
    failed     boolean     NOT NULL,
    created_at timestamptz NOT NULL,
    CONSTRAINT scanner_ws_attempts_ip_check CHECK (ip_hash ~ '^[0-9a-f]{64}$')
);

CREATE INDEX scanner_ws_attempts_ip_idx      ON scanner_ws_attempts (ip_hash, created_at);
CREATE INDEX scanner_ws_attempts_created_idx ON scanner_ws_attempts (created_at);

-- The hint poller's range read.
CREATE INDEX scanner_copy_journal_xid_idx ON scanner_copy_journal (xid);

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

-- +goose StatementBegin
CREATE FUNCTION scanner_app_notify_membership() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('scanner_app', 'u:' || OLD.user_id::text);
    IF TG_OP = 'UPDATE' AND NEW.user_id IS DISTINCT FROM OLD.user_id THEN
        PERFORM pg_notify('scanner_app', 'u:' || NEW.user_id::text);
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

-- A membership that is suspended, revoked, moved, re-roled or deleted. A new
-- membership gives a right, it never takes one: no notification.
CREATE TRIGGER scanner_app_notify_membership_upd
    AFTER UPDATE ON memberships
    FOR EACH ROW
    WHEN (OLD.status  IS DISTINCT FROM NEW.status
       OR OLD.role    IS DISTINCT FROM NEW.role
       OR OLD.org_id  IS DISTINCT FROM NEW.org_id
       OR OLD.user_id IS DISTINCT FROM NEW.user_id)
    EXECUTE FUNCTION scanner_app_notify_membership();

CREATE TRIGGER scanner_app_notify_membership_del
    AFTER DELETE ON memberships
    FOR EACH ROW EXECUTE FUNCTION scanner_app_notify_membership();

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TRIGGER IF EXISTS scanner_app_notify_membership_del ON memberships;
DROP TRIGGER IF EXISTS scanner_app_notify_membership_upd ON memberships;
DROP TRIGGER IF EXISTS scanner_app_notify_pass_sessions ON scanner_pass_sessions;
DROP TRIGGER IF EXISTS scanner_app_notify_pass_del ON scanner_passes;
DROP TRIGGER IF EXISTS scanner_app_notify_pass_upd ON scanner_passes;
DROP TRIGGER IF EXISTS scanner_app_notify_device_del ON scanner_devices;
DROP TRIGGER IF EXISTS scanner_app_notify_device_upd ON scanner_devices;

DROP FUNCTION IF EXISTS scanner_app_notify_membership();
DROP FUNCTION IF EXISTS scanner_app_notify_pass_session();
DROP FUNCTION IF EXISTS scanner_app_notify_pass();
DROP FUNCTION IF EXISTS scanner_app_notify_device();

DROP INDEX IF EXISTS scanner_copy_journal_xid_idx;
DROP TABLE IF EXISTS scanner_ws_attempts;
DROP TABLE IF EXISTS scanner_ws_tickets;
