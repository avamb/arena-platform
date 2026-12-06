-- 0229_scanner_app_scans.sql — the scans of the door-control app (spec 69,
-- tasks MA-13 and MA-14).
--
-- The app writes its scans into a table of its own, never into scan_events:
-- many readers of scan_events take result = 'admitted' as an entry, and the
-- app also writes exits and undos. The key of a scan is (device, scan_id),
-- so two devices that read the same code at the same second both keep their
-- row (the "code + time" uniqueness of scan_events does not apply here).
--
--   scanner_scans            one record of a device: entry, exit, check,
--                            manual mark, undo of a mark, controller decision.
--     scan_id                the id the phone made before the first send; a
--                            repeat with the same id answers the stored row.
--     ticket_id, session_id  the ticket found (NULL when nothing was found in
--                            the organization and the scope of the device).
--     target_id              for undo and override: the record it acts on.
--     scanned_at             the time the phone sent.
--     received_at            the time the server received the record.
--     effective_at           the time the record is ordered by (see
--                            scannerapp: received_at for a question, the
--                            clamped scanned_at for a fact from the queue).
--     time_suspect           the time of the record is not trustworthy.
--     offline*               the decision the phone made itself (a fact).
--     verdict, reason        the answer of the server, kept for a repeat.
--     marked                 the record changed the state of the ticket.
--     counts_as_entry        the record is a fact of entry for the fold.
--     conflict               the entry is not the first by time (re-computed
--                            on every write of the ticket).
--     gate, controller_name  snapshots of the pass or device label and of
--                            the controller's name.
--   scanner_ticket_states    the state of one ticket folded from its records.
--     legacy_used_at         tickets.used_at at the moment the row was made,
--                            before the app wrote anything for the ticket.
--     first_entry_scan/_at   the first entry of the app that is not a
--                            conflict.
--     inside                 the person is inside now.
--
-- tickets.used_at becomes a PROJECTION: the app writes
-- least(legacy_used_at, first admitted scan_events time, first_entry_at)
-- in the same transaction, so every reader of used_at (the refund guard, the
-- guest list, the session summary) sees an entry of the app and its undo.
--
--   sessions.scan_exit_enabled  the date has the exit mode (re-entry after an
--                               exit). Off by default.
--   scanner_passes.show_guest_names  the devices of the pass see the name on
--                               the ticket card. Off by default.
--
-- No new permission: scan.perform and scan.read exist since 0227.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE sessions
    ADD COLUMN scan_exit_enabled boolean NOT NULL DEFAULT false;

ALTER TABLE scanner_passes
    ADD COLUMN show_guest_names boolean NOT NULL DEFAULT false;

CREATE TABLE scanner_scans (
    id               uuid        PRIMARY KEY DEFAULT uuidv7(),
    org_id           uuid        NOT NULL,
    device_id        uuid        NOT NULL,
    pass_id          uuid,
    scan_id          uuid        NOT NULL,
    kind             text        NOT NULL,
    code             text,
    ticket_id        uuid        REFERENCES tickets(id),
    session_id       uuid        REFERENCES sessions(id),
    target_id        uuid        REFERENCES scanner_scans(id) ON DELETE SET NULL,
    decision         text,
    scanned_at       timestamptz NOT NULL,
    received_at      timestamptz NOT NULL,
    effective_at     timestamptz NOT NULL,
    clock_synced     boolean     NOT NULL,
    time_suspect     boolean     NOT NULL,
    offline          boolean     NOT NULL,
    offline_verdict  text,
    offline_reason   text,
    verdict          text        NOT NULL,
    reason           text,
    marked           boolean     NOT NULL,
    counts_as_entry  boolean     NOT NULL,
    conflict         boolean     NOT NULL DEFAULT false,
    gate             text        NOT NULL DEFAULT '',
    controller_name  text        NOT NULL DEFAULT '',
    CONSTRAINT scanner_scans_device_fk FOREIGN KEY (device_id, org_id)
        REFERENCES scanner_devices (id, org_id) ON DELETE CASCADE,
    CONSTRAINT scanner_scans_device_scan_uq UNIQUE (device_id, scan_id),
    CONSTRAINT scanner_scans_kind_check CHECK (kind IN ('entry', 'exit', 'check', 'manual', 'undo', 'override')),
    CONSTRAINT scanner_scans_code_check CHECK (code IS NULL OR length(code) <= 512),
    CONSTRAINT scanner_scans_decision_check CHECK (decision IS NULL OR decision IN ('admit', 'deny')),
    CONSTRAINT scanner_scans_offline_verdict_check CHECK (
        offline_verdict IS NULL OR offline_verdict IN ('admitted', 'refused', 'needs_decision')),
    CONSTRAINT scanner_scans_offline_check CHECK ((offline_verdict IS NULL) = (NOT offline)),
    CONSTRAINT scanner_scans_offline_reason_check CHECK (offline_reason IS NULL OR length(offline_reason) <= 64),
    CONSTRAINT scanner_scans_verdict_check CHECK (verdict IN ('admitted', 'refused')),
    CONSTRAINT scanner_scans_reason_check CHECK (reason IS NULL OR length(reason) <= 64),
    CONSTRAINT scanner_scans_gate_check CHECK (length(gate) <= 80),
    CONSTRAINT scanner_scans_controller_name_check CHECK (length(controller_name) <= 80)
);

-- The records of one ticket in fold order.
CREATE INDEX scanner_scans_ticket_idx ON scanner_scans (ticket_id, effective_at, id) WHERE ticket_id IS NOT NULL;
-- The records of a date and of an organization by arrival (counters, the
-- conflict list of later tasks).
CREATE INDEX scanner_scans_session_idx ON scanner_scans (session_id, received_at);
CREATE INDEX scanner_scans_org_idx ON scanner_scans (org_id, received_at);
-- The undo of a record, and a scan id of another device of the organization.
CREATE INDEX scanner_scans_target_idx ON scanner_scans (target_id) WHERE target_id IS NOT NULL;
CREATE INDEX scanner_scans_scan_id_idx ON scanner_scans (scan_id);

CREATE TABLE scanner_ticket_states (
    ticket_id        uuid        PRIMARY KEY REFERENCES tickets(id),
    org_id           uuid        NOT NULL,
    session_id       uuid        NOT NULL REFERENCES sessions(id),
    legacy_used_at   timestamptz,
    first_entry_scan uuid        REFERENCES scanner_scans(id) ON DELETE SET NULL,
    first_entry_at   timestamptz,
    inside           boolean     NOT NULL DEFAULT false,
    updated_at       timestamptz NOT NULL
);

-- The tickets of a date the app let in.
CREATE INDEX scanner_ticket_states_session_idx ON scanner_ticket_states (session_id) WHERE first_entry_at IS NOT NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS scanner_ticket_states;
DROP TABLE IF EXISTS scanner_scans;

ALTER TABLE scanner_passes DROP COLUMN IF EXISTS show_guest_names;
ALTER TABLE sessions DROP COLUMN IF EXISTS scan_exit_enabled;
