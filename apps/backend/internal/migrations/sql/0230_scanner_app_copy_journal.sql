-- 0230_scanner_app_copy_journal.sql — the offline copy of a date and the
-- journal of its changes (spec 69 appendix D, task MA-15).
--
--   scanner_copy_journal     one row = "this ticket of this date changed" (or,
--                            with ticket_id NULL, "the sample codes of this
--                            date changed"). The server reads the current
--                            state of the ticket when it answers; a repeated
--                            row spoils nothing.
--     xid                    the TOP-LEVEL transaction that wrote the row
--                            (pg_current_xact_id(), the same inside a
--                            SAVEPOINT).
--     id                     the order of the rows inside one transaction.
--   A reader returns only rows with xid below the xmin of its snapshot: every
--   such transaction has ended, so no new row with such an xid can appear.
--   The cursor is (xid, id) of the last row returned; a row written later
--   always belongs to a transaction with xid >= that bound, so it is always
--   after the cursor, whatever order the transactions commit in.
--
--   The journal has NO foreign keys: a key check would take a KEY SHARE lock
--   on the session or ticket row and mix into the lock order of the sales
--   paths. The triggers only INSERT, they lock nothing. One row per ticket
--   and transaction (ON CONFLICT DO NOTHING).
--
--   Triggers (AFTER, FOR EACH ROW) write the journal for:
--     tickets                  insert, delete, and an update of a field the
--                              copy shows (a move to another date writes a
--                              row in both dates);
--     barcodes                 insert, delete, and a change of ticket_id,
--                              external_ref or the revoked state. active ->
--                              scanned and scanned_at do NOT write: MACS marks
--                              a barcode on every pass, the pass itself is
--                              seen through tickets.used_at and scan_events;
--     ticket_credentials       insert, delete, a change of the code fields;
--     session_sample_barcodes  any change (ticket_id NULL);
--     scanner_ticket_states    a change of inside or of the first entry;
--     scan_events              an admitted pass of a ticket (old scanner, MACS).
--
--   scanner_copy_downloads   one started download of the copy (first page):
--                            the device, the date, the journal bound at the
--                            start (horizon), the scope fingerprint of the
--                            pass on the date, whether names were included.
--                            The later pages and the download limit read it.
--
-- No new permission: scan.perform exists since 0227.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE scanner_copy_journal (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    xid         xid8        NOT NULL DEFAULT pg_current_xact_id(),
    session_id  uuid        NOT NULL,
    ticket_id   uuid,
    created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT scanner_copy_journal_once UNIQUE NULLS NOT DISTINCT (xid, session_id, ticket_id)
);

-- The rows of a date after a cursor, in cursor order.
CREATE INDEX scanner_copy_journal_session_idx ON scanner_copy_journal (session_id, xid, id);
-- The retention cleanup.
CREATE INDEX scanner_copy_journal_created_idx ON scanner_copy_journal (created_at);

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_journal_note(p_session uuid, p_ticket uuid) RETURNS void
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

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_journal_note_ticket(p_ticket uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF p_ticket IS NULL THEN
        RETURN;
    END IF;
    PERFORM scanner_copy_journal_note((SELECT t.session_id FROM tickets t WHERE t.id = p_ticket), p_ticket);
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_journal_tickets() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM scanner_copy_journal_note(OLD.session_id, OLD.id);
        RETURN NULL;
    END IF;
    PERFORM scanner_copy_journal_note(NEW.session_id, NEW.id);
    IF TG_OP = 'UPDATE' AND OLD.session_id IS DISTINCT FROM NEW.session_id THEN
        PERFORM scanner_copy_journal_note(OLD.session_id, NEW.id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_journal_codes() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        PERFORM scanner_copy_journal_note_ticket(OLD.ticket_id);
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        PERFORM scanner_copy_journal_note_ticket(NEW.ticket_id);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_journal_samples() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        PERFORM scanner_copy_journal_note(OLD.session_id, NULL);
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        PERFORM scanner_copy_journal_note(NEW.session_id, NULL);
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_journal_ticket_of_new() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM scanner_copy_journal_note_ticket(NEW.ticket_id);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_copy_journal_tickets_ins_del
    AFTER INSERT OR DELETE ON tickets
    FOR EACH ROW EXECUTE FUNCTION scanner_copy_journal_tickets();

CREATE TRIGGER scanner_copy_journal_tickets_upd
    AFTER UPDATE ON tickets
    FOR EACH ROW
    WHEN (OLD.session_id       IS DISTINCT FROM NEW.session_id
       OR OLD.status           IS DISTINCT FROM NEW.status
       OR OLD.refund_id        IS DISTINCT FROM NEW.refund_id
       OR OLD.tier_id          IS DISTINCT FROM NEW.tier_id
       OR OLD.seat_sector      IS DISTINCT FROM NEW.seat_sector
       OR OLD.seat_row         IS DISTINCT FROM NEW.seat_row
       OR OLD.seat_number      IS DISTINCT FROM NEW.seat_number
       OR OLD.vip              IS DISTINCT FROM NEW.vip
       OR OLD.holder_name      IS DISTINCT FROM NEW.holder_name
       OR OLD.used_at          IS DISTINCT FROM NEW.used_at
       OR OLD.system_ticket_id IS DISTINCT FROM NEW.system_ticket_id
       OR OLD.order_id         IS DISTINCT FROM NEW.order_id)
    EXECUTE FUNCTION scanner_copy_journal_tickets();

CREATE TRIGGER scanner_copy_journal_barcodes_ins_del
    AFTER INSERT OR DELETE ON barcodes
    FOR EACH ROW EXECUTE FUNCTION scanner_copy_journal_codes();

CREATE TRIGGER scanner_copy_journal_barcodes_upd
    AFTER UPDATE ON barcodes
    FOR EACH ROW
    WHEN (OLD.ticket_id    IS DISTINCT FROM NEW.ticket_id
       OR OLD.external_ref IS DISTINCT FROM NEW.external_ref
       OR (OLD.status = 'revoked') IS DISTINCT FROM (NEW.status = 'revoked'))
    EXECUTE FUNCTION scanner_copy_journal_codes();

CREATE TRIGGER scanner_copy_journal_credentials_ins_del
    AFTER INSERT OR DELETE ON ticket_credentials
    FOR EACH ROW EXECUTE FUNCTION scanner_copy_journal_codes();

CREATE TRIGGER scanner_copy_journal_credentials_upd
    AFTER UPDATE ON ticket_credentials
    FOR EACH ROW
    WHEN (OLD.ticket_id  IS DISTINCT FROM NEW.ticket_id
       OR OLD.type       IS DISTINCT FROM NEW.type
       OR OLD.payload    IS DISTINCT FROM NEW.payload
       OR OLD.human_code IS DISTINCT FROM NEW.human_code
       OR OLD.revoked_at IS DISTINCT FROM NEW.revoked_at)
    EXECUTE FUNCTION scanner_copy_journal_codes();

CREATE TRIGGER scanner_copy_journal_samples
    AFTER INSERT OR UPDATE OR DELETE ON session_sample_barcodes
    FOR EACH ROW EXECUTE FUNCTION scanner_copy_journal_samples();

-- The state row is made empty (EnsureScannerTicketState) before the app
-- writes anything: its INSERT changes nothing the copy shows. The date is
-- the ticket's own, so a ticket moved after its state row was made is
-- written into the date it is in now.
CREATE TRIGGER scanner_copy_journal_ticket_states_upd
    AFTER UPDATE ON scanner_ticket_states
    FOR EACH ROW
    WHEN (OLD.inside           IS DISTINCT FROM NEW.inside
       OR OLD.first_entry_scan IS DISTINCT FROM NEW.first_entry_scan
       OR OLD.first_entry_at   IS DISTINCT FROM NEW.first_entry_at)
    EXECUTE FUNCTION scanner_copy_journal_ticket_of_new();

CREATE TRIGGER scanner_copy_journal_scan_events_ins
    AFTER INSERT ON scan_events
    FOR EACH ROW
    WHEN (NEW.ticket_id IS NOT NULL AND NEW.result = 'admitted')
    EXECUTE FUNCTION scanner_copy_journal_ticket_of_new();

CREATE TABLE scanner_copy_downloads (
    id             uuid        PRIMARY KEY DEFAULT uuidv7(),
    org_id         uuid        NOT NULL,
    device_id      uuid        NOT NULL,
    session_id     uuid        NOT NULL,
    horizon        xid8        NOT NULL,
    scope          text        NOT NULL,
    names          boolean     NOT NULL,
    tickets_total  integer     NOT NULL,
    started_at     timestamptz NOT NULL,
    CONSTRAINT scanner_copy_downloads_device_fk FOREIGN KEY (device_id, org_id)
        REFERENCES scanner_devices (id, org_id) ON DELETE CASCADE,
    CONSTRAINT scanner_copy_downloads_scope_check CHECK (length(scope) <= 64),
    CONSTRAINT scanner_copy_downloads_total_check CHECK (tickets_total >= 0)
);

-- The download limit of a device on a date.
CREATE INDEX scanner_copy_downloads_device_idx ON scanner_copy_downloads (device_id, session_id, started_at);
-- The retention cleanup.
CREATE INDEX scanner_copy_downloads_started_idx ON scanner_copy_downloads (started_at);

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS scanner_copy_downloads;

DROP TRIGGER IF EXISTS scanner_copy_journal_scan_events_ins ON scan_events;
DROP TRIGGER IF EXISTS scanner_copy_journal_ticket_states_upd ON scanner_ticket_states;
DROP TRIGGER IF EXISTS scanner_copy_journal_samples ON session_sample_barcodes;
DROP TRIGGER IF EXISTS scanner_copy_journal_credentials_upd ON ticket_credentials;
DROP TRIGGER IF EXISTS scanner_copy_journal_credentials_ins_del ON ticket_credentials;
DROP TRIGGER IF EXISTS scanner_copy_journal_barcodes_upd ON barcodes;
DROP TRIGGER IF EXISTS scanner_copy_journal_barcodes_ins_del ON barcodes;
DROP TRIGGER IF EXISTS scanner_copy_journal_tickets_upd ON tickets;
DROP TRIGGER IF EXISTS scanner_copy_journal_tickets_ins_del ON tickets;

DROP FUNCTION IF EXISTS scanner_copy_journal_ticket_of_new();
DROP FUNCTION IF EXISTS scanner_copy_journal_samples();
DROP FUNCTION IF EXISTS scanner_copy_journal_codes();
DROP FUNCTION IF EXISTS scanner_copy_journal_tickets();
DROP FUNCTION IF EXISTS scanner_copy_journal_note_ticket(uuid);
DROP FUNCTION IF EXISTS scanner_copy_journal_note(uuid, uuid);

DROP TABLE IF EXISTS scanner_copy_journal;
