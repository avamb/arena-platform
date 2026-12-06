-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Fail immediately instead of waiting while holding an earlier table lock.
-- Backfill and trigger installation still share one transaction and boundary.
-- Successful DDL holds these locks until commit and needs a maintenance window.
LOCK TABLE organizations IN SHARE ROW EXCLUSIVE MODE NOWAIT;
LOCK TABLE sessions IN SHARE ROW EXCLUSIVE MODE NOWAIT;
LOCK TABLE scanner_devices IN SHARE ROW EXCLUSIVE MODE NOWAIT;
LOCK TABLE scanner_passes IN SHARE ROW EXCLUSIVE MODE NOWAIT;
LOCK TABLE scanner_pass_sessions IN SHARE ROW EXCLUSIVE MODE NOWAIT;

-- FK validation/backfill takes key-share row locks. Fail fast if a parent
-- row is held by a transaction that could itself wait for the table locks.
-- +goose StatementBegin
DO $$ BEGIN
    PERFORM id FROM organizations WHERE id IN (
      SELECT org_id FROM scanner_devices
      UNION SELECT p.org_id FROM scanner_passes p JOIN scanner_pass_sessions s ON s.pass_id=p.id
    ) ORDER BY id FOR KEY SHARE NOWAIT;
    PERFORM id FROM sessions WHERE id IN (SELECT session_id FROM scanner_pass_sessions)
      ORDER BY id FOR KEY SHARE NOWAIT;
END $$;
-- +goose StatementEnd

-- These independent edges intentionally over-approximate participation:
-- any device ever attached to a pass and any session ever attached to that
-- pass are potentially related. No historical completeness is asserted.
CREATE TABLE scanner_device_grant_history (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    device_id uuid NOT NULL,
    pass_id uuid,
    organizer boolean NOT NULL,
    CHECK (organizer = (pass_id IS NULL))
);
CREATE UNIQUE INDEX scanner_device_grant_history_unique
    ON scanner_device_grant_history (org_id, device_id, pass_id) NULLS NOT DISTINCT;

CREATE TABLE scanner_pass_session_history (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    pass_id uuid NOT NULL,
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    PRIMARY KEY (org_id, pass_id, session_id)
);

INSERT INTO scanner_device_grant_history (org_id,device_id,pass_id,organizer)
    SELECT org_id,id,pass_id,pass_id IS NULL FROM scanner_devices
    ON CONFLICT DO NOTHING;
INSERT INTO scanner_pass_session_history (org_id,pass_id,session_id)
    SELECT p.org_id,s.pass_id,s.session_id FROM scanner_pass_sessions s
      JOIN scanner_passes p ON p.id=s.pass_id
    ON CONFLICT DO NOTHING;

-- +goose StatementBegin
CREATE FUNCTION scanner_device_grant_history_record() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- UPDATE already holds a device row. Do not wait for an organization
    -- deletion that may itself be waiting for that device.
    PERFORM 1 FROM organizations WHERE id=NEW.org_id FOR KEY SHARE NOWAIT;
    INSERT INTO scanner_device_grant_history (org_id,device_id,pass_id,organizer)
      VALUES (NEW.org_id,NEW.id,NEW.pass_id,NEW.pass_id IS NULL)
      ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_device_grant_history_insert
    AFTER INSERT ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_device_grant_history_record();
CREATE TRIGGER scanner_device_grant_history_update
    AFTER UPDATE ON scanner_devices FOR EACH ROW
    WHEN (OLD.org_id IS DISTINCT FROM NEW.org_id OR OLD.id IS DISTINCT FROM NEW.id OR
          OLD.pass_id IS DISTINCT FROM NEW.pass_id OR OLD.user_id IS DISTINCT FROM NEW.user_id)
    EXECUTE FUNCTION scanner_device_grant_history_record();

-- +goose StatementBegin
CREATE FUNCTION scanner_pass_session_history_record() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE owner_id uuid;
BEGIN
    -- Serialize scope registration with a pass organization update. The
    -- separate following statement re-reads the owner after any wait.
    PERFORM 1 FROM scanner_passes WHERE id=NEW.pass_id FOR SHARE NOWAIT;
    SELECT org_id INTO owner_id FROM scanner_passes WHERE id=NEW.pass_id;
    PERFORM 1 FROM organizations WHERE id=owner_id FOR KEY SHARE NOWAIT;
    PERFORM 1 FROM sessions WHERE id=NEW.session_id FOR KEY SHARE NOWAIT;
    INSERT INTO scanner_pass_session_history (org_id,pass_id,session_id)
      VALUES (owner_id,NEW.pass_id,NEW.session_id)
      ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_pass_session_history_insert
    AFTER INSERT ON scanner_pass_sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_pass_session_history_record();
CREATE TRIGGER scanner_pass_session_history_update
    AFTER UPDATE ON scanner_pass_sessions FOR EACH ROW
    WHEN (OLD.pass_id IS DISTINCT FROM NEW.pass_id OR OLD.session_id IS DISTINCT FROM NEW.session_id)
    EXECUTE FUNCTION scanner_pass_session_history_record();

-- +goose StatementBegin
CREATE FUNCTION scanner_pass_session_history_reowner() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM organizations WHERE id=NEW.org_id FOR KEY SHARE NOWAIT;
    PERFORM id FROM sessions WHERE id IN (SELECT session_id FROM scanner_pass_sessions WHERE pass_id=NEW.id)
      ORDER BY id FOR KEY SHARE NOWAIT;
    INSERT INTO scanner_pass_session_history (org_id,pass_id,session_id)
      SELECT NEW.org_id,pass_id,session_id FROM scanner_pass_sessions WHERE pass_id=NEW.id
      ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_pass_session_history_reowner
    AFTER UPDATE ON scanner_passes FOR EACH ROW
    WHEN (OLD.org_id IS DISTINCT FROM NEW.org_id)
    EXECUTE FUNCTION scanner_pass_session_history_reowner();

-- +goose StatementBegin
CREATE FUNCTION scanner_device_grant_history_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' OR EXISTS (SELECT 1 FROM organizations WHERE id=OLD.org_id) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner grant history is immutable';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_device_grant_history_immutable
    BEFORE UPDATE OR DELETE ON scanner_device_grant_history
    FOR EACH ROW EXECUTE FUNCTION scanner_device_grant_history_immutable();

-- +goose StatementBegin
CREATE FUNCTION scanner_pass_session_history_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' OR
       (EXISTS (SELECT 1 FROM organizations WHERE id=OLD.org_id) AND
        EXISTS (SELECT 1 FROM sessions WHERE id=OLD.session_id)) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner grant history is immutable';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_pass_session_history_immutable
    BEFORE UPDATE OR DELETE ON scanner_pass_session_history
    FOR EACH ROW EXECUTE FUNCTION scanner_pass_session_history_immutable();

-- Historical rights before this boundary and other scanner clients remain
-- unknown. The 0239 mode guard remains active and capability stays absent.

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'scanner grant history cannot be rolled back while historical grants are unverified';
END $$;
-- +goose StatementEnd
