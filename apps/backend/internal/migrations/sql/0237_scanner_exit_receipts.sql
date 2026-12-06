-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Every actual mode transition increments a database-controlled revision.
-- This does not implement the freeze/ack policy and must not be used by
-- itself to enable offline exits.
ALTER TABLE sessions ADD COLUMN scanner_exit_revision bigint NOT NULL DEFAULT 0;

-- +goose StatementBegin
CREATE FUNCTION scanner_exit_revision_update() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.scanner_exit_revision <> 0 THEN
            RAISE EXCEPTION 'scanner exit revision must start at zero';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.scanner_exit_revision IS DISTINCT FROM OLD.scanner_exit_revision THEN
        RAISE EXCEPTION 'scanner exit revision is managed by the database';
    END IF;
    IF NEW.scan_exit_enabled IS DISTINCT FROM OLD.scan_exit_enabled THEN
        NEW.scanner_exit_revision := OLD.scanner_exit_revision + 1;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_exit_revision_update
    BEFORE INSERT OR UPDATE ON sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_exit_revision_update();

-- Check the final row after every BEFORE trigger has run. Otherwise a later
-- trigger could change the mode after the revision was calculated and make
-- two different modes appear to have the same revision.
-- +goose StatementBegin
CREATE FUNCTION scanner_exit_revision_verify_final() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.scanner_exit_revision <> 0 THEN
            RAISE EXCEPTION 'scanner exit revision must start at zero';
        END IF;
    ELSIF NEW.scanner_exit_revision IS DISTINCT FROM
          OLD.scanner_exit_revision + (CASE
              WHEN NEW.scan_exit_enabled IS DISTINCT FROM OLD.scan_exit_enabled THEN 1
              ELSE 0
          END) THEN
        RAISE EXCEPTION 'scanner exit revision does not match final mode';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_exit_revision_verify_final
    AFTER INSERT OR UPDATE ON sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_exit_revision_verify_final();

-- A provisional server-side journal receipt for a versioned offline exit.
-- No capability is published until cursor verification and epoch fencing are
-- implemented. The journal itself has shorter retention than the scan.
CREATE TABLE scanner_exit_receipts (
    scan_record_id uuid PRIMARY KEY REFERENCES scanner_scans(id) ON DELETE CASCADE,
    journal_xid xid8 NOT NULL,
    journal_id bigint NOT NULL CHECK (journal_id > 0),
    session_revision bigint NOT NULL CHECK (session_revision >= 0)
);

-- +goose Down
-- A receipt may still be needed to prove an offline fact is in a copy.
-- Never drop it as a side effect of a routine rollback.
SET LOCAL lock_timeout = '5s';
LOCK TABLE scanner_exit_receipts IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM scanner_exit_receipts) THEN
        RAISE EXCEPTION 'scanner exit receipts exist; resolve them before rollback';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP TABLE IF EXISTS scanner_exit_receipts;
DROP TRIGGER IF EXISTS scanner_exit_revision_verify_final ON sessions;
DROP FUNCTION IF EXISTS scanner_exit_revision_verify_final();
DROP TRIGGER IF EXISTS scanner_exit_revision_update ON sessions;
DROP FUNCTION IF EXISTS scanner_exit_revision_update();
ALTER TABLE sessions DROP COLUMN IF EXISTS scanner_exit_revision;
