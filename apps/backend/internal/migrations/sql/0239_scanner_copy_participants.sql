-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Establish a precise boundary: no concurrent download can pass between
-- installing the registry and installing its writer trigger. Earlier history
-- is deliberately unknown, even when no rows survive in downloads.
LOCK TABLE scanner_copy_downloads IN SHARE ROW EXCLUSIVE MODE;

-- Historical grants and copies are not reconstructible. Until a complete
-- freeze/proof protocol replaces this guard, every change fails closed.
-- This trigger never waits on the future barrier after acquiring a session
-- row lock; it does not pretend that the participant registry is complete.
-- +goose StatementBegin
CREATE FUNCTION scanner_block_unproven_mode_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF (TG_OP = 'INSERT' AND NEW.scan_exit_enabled) OR
       (TG_OP = 'UPDATE' AND NEW.scan_exit_enabled IS DISTINCT FROM OLD.scan_exit_enabled) THEN
        RAISE EXCEPTION USING ERRCODE = '23514',
            MESSAGE = 'scanner mode transition requires verified participant history';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_block_unproven_mode_change
    AFTER INSERT OR UPDATE ON sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_block_unproven_mode_change();

CREATE TABLE scanner_copy_participants (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    device_id uuid NOT NULL,
    PRIMARY KEY (org_id, session_id, device_id)
);

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_participants_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' OR
       (EXISTS (SELECT 1 FROM organizations WHERE id = OLD.org_id) AND
        EXISTS (SELECT 1 FROM sessions WHERE id = OLD.session_id)) THEN
        RAISE EXCEPTION USING ERRCODE = '23514',
            MESSAGE = 'scanner copy participant is immutable';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_copy_participants_immutable
    BEFORE UPDATE OR DELETE ON scanner_copy_participants
    FOR EACH ROW EXECUTE FUNCTION scanner_copy_participants_immutable();

-- +goose StatementBegin
CREATE FUNCTION scanner_copy_participants_record() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO scanner_copy_participants (org_id, session_id, device_id)
      VALUES (NEW.org_id, NEW.session_id, NEW.device_id)
      ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_copy_participants_record
    AFTER INSERT ON scanner_copy_downloads
    FOR EACH ROW EXECUTE FUNCTION scanner_copy_participants_record();

-- Existing grants, expired downloads and legacy clients cannot be inferred
-- from this table. No operation in this migration marks a history complete
-- or enables a transition.

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'scanner mode guard cannot be rolled back while historical grants are unverified';
END $$;
-- +goose StatementEnd
