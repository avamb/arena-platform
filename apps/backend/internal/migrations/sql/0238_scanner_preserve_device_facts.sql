-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Close the backfill/trigger gap: no device may be inserted, moved or
-- deleted until the identity registry and its INSERT trigger both exist.
LOCK TABLE scanner_devices IN SHARE ROW EXCLUSIVE MODE;

-- Scanner facts outlive an individual device, but remain owned by and
-- deleted with their organization. The device id remains the original
-- immutable identity used by the unique idempotency key.
ALTER TABLE scanner_scans DROP CONSTRAINT scanner_scans_device_fk;
ALTER TABLE scanner_scans ADD CONSTRAINT scanner_scans_org_fk
    FOREIGN KEY (org_id) REFERENCES organizations(id) ON DELETE CASCADE NOT VALID;
ALTER TABLE scanner_scans VALIDATE CONSTRAINT scanner_scans_org_fk;

-- Preserve the identity reservation after device deletion, for as long as
-- its organization exists. Otherwise a new device could reuse an id that is
-- still present on an older fact.
CREATE TABLE scanner_device_identities (
    device_id uuid PRIMARY KEY,
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE
);
REVOKE ALL ON scanner_device_identities FROM PUBLIC;
INSERT INTO scanner_device_identities (device_id, org_id)
    SELECT id, org_id FROM scanner_devices;

-- +goose StatementBegin
CREATE FUNCTION scanner_device_reserve_identity() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    INSERT INTO public.scanner_device_identities (device_id, org_id)
      VALUES (NEW.id, NEW.org_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_device_reserve_identity() FROM PUBLIC;

CREATE TRIGGER scanner_device_reserve_identity
    AFTER INSERT ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_device_reserve_identity();

-- +goose StatementBegin
CREATE FUNCTION scanner_scans_validate_device() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND
       (NEW.device_id IS DISTINCT FROM OLD.device_id OR
        NEW.org_id IS DISTINCT FROM OLD.org_id OR
        NEW.scan_id IS DISTINCT FROM OLD.scan_id) THEN
        RAISE EXCEPTION USING ERRCODE = '23514',
            MESSAGE = 'scanner fact identity is immutable';
    END IF;
    PERFORM 1 FROM scanner_devices
      WHERE id = NEW.device_id AND org_id = NEW.org_id FOR KEY SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE = '23503',
            MESSAGE = 'scanner device does not belong to organization';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_scans_validate_device
    BEFORE INSERT OR UPDATE OF device_id, org_id, scan_id ON scanner_scans
    FOR EACH ROW EXECUTE FUNCTION scanner_scans_validate_device();
-- Recheck the final inserted identity after all BEFORE triggers have run.
-- +goose StatementBegin
CREATE FUNCTION scanner_scans_validate_final_insert() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM scanner_devices
      WHERE id=NEW.device_id AND org_id=NEW.org_id FOR KEY SHARE NOWAIT;
    IF NOT FOUND THEN
        RAISE EXCEPTION USING ERRCODE='23503',
            MESSAGE='scanner device does not belong to organization';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_scans_validate_final_insert
    AFTER INSERT ON scanner_scans
    FOR EACH ROW EXECUTE FUNCTION scanner_scans_validate_final_insert();

-- A token/device identity cannot be moved to another organization after
-- historical facts stop depending on the device row's lifecycle.
-- +goose StatementBegin
CREATE FUNCTION scanner_device_identity_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.org_id IS DISTINCT FROM OLD.org_id THEN
        RAISE EXCEPTION USING ERRCODE = '23514',
            MESSAGE = 'scanner device identity is immutable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_device_identity_immutable
    BEFORE UPDATE OF id, org_id ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_device_identity_immutable();

-- UPDATE OF is based on the statement's target list, so an unrelated BEFORE
-- trigger can still alter NEW. Check the final identity after all BEFOREs.
-- +goose StatementBegin
CREATE FUNCTION scanner_identity_final_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION USING ERRCODE = '23514', MESSAGE = 'scanner identity is immutable';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_device_final_identity_immutable
    AFTER UPDATE ON scanner_devices FOR EACH ROW
    WHEN (OLD.id IS DISTINCT FROM NEW.id OR OLD.org_id IS DISTINCT FROM NEW.org_id)
    EXECUTE FUNCTION scanner_identity_final_immutable();
CREATE TRIGGER scanner_scan_final_identity_immutable
    AFTER UPDATE ON scanner_scans FOR EACH ROW
    WHEN (OLD.device_id IS DISTINCT FROM NEW.device_id OR OLD.org_id IS DISTINCT FROM NEW.org_id OR OLD.scan_id IS DISTINCT FROM NEW.scan_id)
    EXECUTE FUNCTION scanner_identity_final_immutable();

-- Keep the physical fact and idempotency identity when a device is deleted,
-- while removing optional code and controller/device labels.
-- +goose StatementBegin
CREATE FUNCTION scanner_scans_scrub_deleted_device() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE scanner_scans SET code = NULL, gate = '', controller_name = ''
      WHERE device_id = OLD.id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER scanner_scans_scrub_deleted_device
    BEFORE DELETE ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_scans_scrub_deleted_device();

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Validation is intentionally not skipped: orphan facts must not be lost
-- merely to restore the earlier cascading foreign key.
ALTER TABLE scanner_scans ADD CONSTRAINT scanner_scans_device_fk
    FOREIGN KEY (device_id, org_id) REFERENCES scanner_devices(id, org_id) ON DELETE CASCADE;
DROP TRIGGER IF EXISTS scanner_scan_final_identity_immutable ON scanner_scans;
DROP TRIGGER IF EXISTS scanner_device_final_identity_immutable ON scanner_devices;
DROP FUNCTION IF EXISTS scanner_identity_final_immutable();
DROP TRIGGER IF EXISTS scanner_scans_scrub_deleted_device ON scanner_devices;
DROP FUNCTION IF EXISTS scanner_scans_scrub_deleted_device();
DROP TRIGGER IF EXISTS scanner_device_identity_immutable ON scanner_devices;
DROP FUNCTION IF EXISTS scanner_device_identity_immutable();
DROP TRIGGER IF EXISTS scanner_device_reserve_identity ON scanner_devices;
DROP FUNCTION IF EXISTS scanner_device_reserve_identity();
DROP TABLE IF EXISTS scanner_device_identities;
DROP TRIGGER IF EXISTS scanner_scans_validate_final_insert ON scanner_scans;
DROP FUNCTION IF EXISTS scanner_scans_validate_final_insert();
DROP TRIGGER IF EXISTS scanner_scans_validate_device ON scanner_scans;
DROP FUNCTION IF EXISTS scanner_scans_validate_device();
ALTER TABLE scanner_scans DROP CONSTRAINT scanner_scans_org_fk;
