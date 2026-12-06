-- +goose Up
SET LOCAL lock_timeout = '5s';

-- No backfill: a device whose pairing predates this boundary may already
-- have an unknown offline queue, even when it has no server-side scans.
CREATE TABLE scanner_intent_fence_births (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    device_id uuid NOT NULL,
    born_xid xid8 NOT NULL,
    PRIMARY KEY (org_id, device_id)
);
REVOKE ALL ON scanner_intent_fence_births FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_record_birth() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    INSERT INTO public.scanner_intent_fence_births (org_id,device_id,born_xid)
      VALUES (NEW.org_id,NEW.id,pg_current_xact_id());
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_intent_fence_record_birth() FROM PUBLIC;
CREATE TRIGGER scanner_intent_fence_record_birth
    AFTER INSERT ON scanner_devices FOR EACH ROW
    EXECUTE FUNCTION scanner_intent_fence_record_birth();

-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_birth_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' OR EXISTS (SELECT 1 FROM organizations WHERE id=OLD.org_id) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent birth is immutable';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_intent_fence_birth_immutable
    BEFORE UPDATE OR DELETE ON scanner_intent_fence_births
    FOR EACH ROW EXECUTE FUNCTION scanner_intent_fence_birth_immutable();

-- A scan made and then deleted in the pairing transaction must still prevent
-- enrolment. A current scan-row existence check alone cannot prove this.
CREATE TABLE scanner_intent_fence_birth_taints (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    device_id uuid NOT NULL,
    PRIMARY KEY (org_id, device_id)
);
REVOKE ALL ON scanner_intent_fence_birth_taints FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_birth_taint_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' OR EXISTS (SELECT 1 FROM organizations WHERE id=OLD.org_id) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent birth taint is immutable';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_intent_fence_birth_taint_immutable
    BEFORE UPDATE OR DELETE ON scanner_intent_fence_birth_taints
    FOR EACH ROW EXECUTE FUNCTION scanner_intent_fence_birth_taint_immutable();

-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_mark_birth_taint() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.scanner_intent_fence_births
               WHERE org_id=NEW.org_id AND device_id=NEW.device_id
                 AND born_xid=pg_current_xact_id())
       AND NOT EXISTS (SELECT 1 FROM public.scanner_intent_fence_devices
                       WHERE org_id=NEW.org_id AND device_id=NEW.device_id) THEN
        INSERT INTO public.scanner_intent_fence_birth_taints (org_id,device_id)
          VALUES (NEW.org_id,NEW.device_id) ON CONFLICT DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_intent_fence_mark_birth_taint() FROM PUBLIC;
CREATE TRIGGER scanner_intent_fence_mark_birth_taint
    AFTER INSERT ON scanner_scans FOR EACH ROW
    EXECUTE FUNCTION scanner_intent_fence_mark_birth_taint();

-- Empty until the complete capability/enrolment protocol exists. Merely
-- applying this migration must not enrol legacy devices or enable an API.
CREATE TABLE scanner_intent_fence_devices (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    device_id uuid NOT NULL,
    PRIMARY KEY (org_id, device_id)
);

-- Enrolment is permitted only before the transaction that created this
-- device commits. Later opt-in cannot prove that the phone has no queued
-- offline actions. Births are written solely by the device INSERT trigger.
-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_validate_enrolment() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.scanner_intent_fence_births
                   WHERE org_id=NEW.org_id AND device_id=NEW.device_id
                     AND born_xid=pg_current_xact_id()) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent enrolment requires the original pairing transaction';
    END IF;
    IF EXISTS (SELECT 1 FROM public.scanner_intent_fence_birth_taints
               WHERE org_id=NEW.org_id AND device_id=NEW.device_id) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent device has a prior action';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_intent_fence_validate_enrolment() FROM PUBLIC;
CREATE TRIGGER scanner_intent_fence_validate_enrolment
    BEFORE INSERT ON scanner_intent_fence_devices FOR EACH ROW
    EXECUTE FUNCTION scanner_intent_fence_validate_enrolment();
CREATE TRIGGER scanner_intent_fence_validate_enrolment_final
    AFTER INSERT ON scanner_intent_fence_devices FOR EACH ROW
    EXECUTE FUNCTION scanner_intent_fence_validate_enrolment();

-- Enrolment cannot be silently removed after a fence has been established:
-- that would let a late scan bypass the trigger. Revocation of the device is
-- not proof that its local queue is empty. Organization deletion retains its
-- existing cascade semantics.
-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_device_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' OR EXISTS (SELECT 1 FROM organizations WHERE id=OLD.org_id) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent enrolment is immutable';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_intent_fence_device_immutable
    BEFORE UPDATE OR DELETE ON scanner_intent_fence_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_intent_fence_device_immutable();

-- A row created by the original scan remains `open`, even if that scan is
-- subsequently removed. Its absence must never be treated as proof that no
-- physical action happened. A `fenced` row is a durable no-action tombstone.
CREATE TABLE scanner_intent_fence_keys (
    org_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    device_id uuid NOT NULL,
    scan_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('open', 'fenced', 'unknown')),
    PRIMARY KEY (org_id, device_id, scan_id)
);

-- Runtime must not be able to forge fence/enrolment rows. A deployment must
-- grant the reconciliation function explicitly to a separate runtime role;
-- no such role is assumed or granted by this migration.
REVOKE ALL ON scanner_intent_fence_births, scanner_intent_fence_devices, scanner_intent_fence_keys FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_key_immutable() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (SELECT 1 FROM organizations WHERE id=OLD.org_id) THEN
            RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent fence is immutable';
        END IF;
        RETURN OLD;
    END IF;
    IF NEW.org_id IS DISTINCT FROM OLD.org_id OR
       NEW.device_id IS DISTINCT FROM OLD.device_id OR
       NEW.scan_id IS DISTINCT FROM OLD.scan_id OR
       OLD.state NOT IN ('open', 'fenced') OR NEW.state <> 'unknown' THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent fence is immutable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_intent_fence_key_immutable
    BEFORE UPDATE OR DELETE ON scanner_intent_fence_keys
    FOR EACH ROW EXECUTE FUNCTION scanner_intent_fence_key_immutable();

-- Inserted scan and reconciliation serialize on this exact key. AFTER INSERT
-- uses the final device/org/scan identity, and any exception rolls the
-- entire scan transaction back. Legacy devices do not create fence keys.
-- +goose StatementBegin
CREATE FUNCTION scanner_intent_fence_on_scan() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE current_state text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.scanner_intent_fence_devices
                   WHERE org_id=NEW.org_id AND device_id=NEW.device_id) THEN
        RETURN NEW;
    END IF;
    INSERT INTO public.scanner_intent_fence_keys (org_id,device_id,scan_id,state)
      VALUES (NEW.org_id,NEW.device_id,NEW.scan_id,'open') ON CONFLICT DO NOTHING;
    SELECT state INTO current_state FROM public.scanner_intent_fence_keys
      WHERE org_id=NEW.org_id AND device_id=NEW.device_id AND scan_id=NEW.scan_id
      FOR UPDATE;
    IF current_state IS DISTINCT FROM 'open' THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner intent was fenced';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER scanner_intent_fence_on_scan
    AFTER INSERT ON scanner_scans
    FOR EACH ROW EXECUTE FUNCTION scanner_intent_fence_on_scan();

-- Lock the relations before inspecting trigger and privilege state. This
-- prevents ordinary concurrent ALTER TABLE from changing that state inside
-- the fence transaction. It does not defend against an administrator changing
-- functions or disabling triggers after commit; those operations require an
-- independently enforced deployment procedure before capability is enabled.
-- +goose StatementBegin
CREATE FUNCTION scanner_fence_lock_integrity() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    LOCK TABLE public.organizations, public.scanner_devices, public.scanner_scans,
        public.scanner_device_identities, public.scanner_intent_fence_births, public.scanner_intent_fence_birth_taints,
        public.scanner_intent_fence_devices,
        public.scanner_intent_fence_keys
        IN ROW EXCLUSIVE MODE NOWAIT;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_fence_lock_integrity() FROM PUBLIC;

-- The SQL entry point must perform its own audit: a caller with EXECUTE may
-- invoke it without going through the Go wrapper. SECURITY DEFINER changes
-- current_user, so inspect the login and an explicitly SET ROLE identity.
-- +goose StatementBegin
CREATE FUNCTION scanner_fence_environment_unsafe() RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
WITH RECURSIVE reachable(oid) AS (
    SELECT oid FROM pg_catalog.pg_roles
      WHERE rolname IN (session_user, NULLIF(current_setting('role'), 'none'))
    UNION
    SELECT m.roleid FROM pg_catalog.pg_auth_members m JOIN reachable r ON m.member=r.oid
), protected(relid) AS (
    VALUES ('public.scanner_device_identities'::regclass), ('public.scanner_intent_fence_births'::regclass),
           ('public.scanner_intent_fence_birth_taints'::regclass), ('public.scanner_intent_fence_devices'::regclass),
           ('public.scanner_intent_fence_keys'::regclass)
), integrity_tables(relid) AS (
    VALUES ('public.scanner_scans'::regclass), ('public.scanner_devices'::regclass), ('public.scanner_device_identities'::regclass),
           ('public.scanner_intent_fence_births'::regclass), ('public.scanner_intent_fence_birth_taints'::regclass),
           ('public.scanner_intent_fence_devices'::regclass),
           ('public.scanner_intent_fence_keys'::regclass)
)
SELECT to_regprocedure('public.scanner_fence_unconfirmed_intent(uuid,uuid,uuid)') IS NULL
    OR to_regprocedure('public.scanner_fence_environment_unsafe()') IS NULL
    OR to_regprocedure('public.scanner_enroll_fresh_intent_device(uuid,uuid)') IS NULL
    OR NOT EXISTS (SELECT 1 FROM reachable) OR EXISTS (
    SELECT 1 FROM reachable r JOIN pg_catalog.pg_roles role ON role.oid=r.oid
    WHERE role.rolsuper OR role.rolcreaterole OR role.rolbypassrls OR role.rolreplication
       OR left(role.rolname, 3) = 'pg_'
       OR has_parameter_privilege(r.oid, 'session_replication_role', 'SET')
       OR has_schema_privilege(r.oid, 'public', 'CREATE')
       OR EXISTS (SELECT 1 FROM protected p JOIN pg_catalog.pg_class c ON c.oid=p.relid
           WHERE c.relowner=r.oid OR has_table_privilege(r.oid,p.relid,'INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER,REFERENCES')
           OR has_any_column_privilege(r.oid,p.relid,'INSERT,UPDATE,REFERENCES'))
       OR EXISTS (SELECT 1 FROM integrity_tables p JOIN pg_catalog.pg_class c ON c.oid=p.relid
           WHERE c.relowner=r.oid OR has_table_privilege(r.oid,p.relid,'TRIGGER,TRUNCATE'))
       OR EXISTS (SELECT 1 FROM pg_catalog.pg_trigger tr JOIN pg_catalog.pg_proc fn ON fn.oid=tr.tgfoid
           WHERE tr.tgrelid IN (SELECT relid FROM integrity_tables) AND NOT tr.tgisinternal AND fn.proowner=r.oid)
       OR EXISTS (SELECT 1 FROM pg_catalog.pg_proc fn WHERE fn.oid IN (
           to_regprocedure('public.scanner_fence_unconfirmed_intent(uuid,uuid,uuid)'),
           'public.scanner_fence_lock_integrity()'::regprocedure,
           to_regprocedure('public.scanner_fence_environment_unsafe()'),
           to_regprocedure('public.scanner_enroll_fresh_intent_device(uuid,uuid)')
       ) AND fn.proowner=r.oid)
       -- Only these exact read-only staging helpers may be callable by the
       -- runtime alongside fencing. Their owner and DDL remain trusted;
       -- explicitly reject public grants and unsafe function configuration.
       OR EXISTS (SELECT 1 FROM pg_catalog.pg_proc fn WHERE fn.oid IN (
           COALESCE(to_regprocedure('public.scanner_copy_freeze_state(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz)')::oid,0),
           COALESCE(to_regprocedure('public.scanner_get_unverified_freeze(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz)')::oid,0),
           COALESCE(to_regprocedure('public.scanner_freeze_guard_online_scan(uuid)')::oid,0),
           COALESCE(to_regprocedure('public.scanner_freeze_scan_state(uuid)')::oid,0)
       ) AND (fn.proowner=r.oid OR (has_function_privilege(r.oid,fn.oid,'EXECUTE') AND (
           NOT fn.prosecdef OR NOT (COALESCE(fn.proconfig,ARRAY[]::text[]) @> ARRAY['search_path=pg_catalog, public','row_security=off']) OR
           EXISTS (SELECT 1 FROM pg_catalog.aclexplode(COALESCE(fn.proacl,pg_catalog.acldefault('f',fn.proowner))) a
             WHERE a.grantee=0 AND a.privilege_type='EXECUTE')
       ))))
       OR EXISTS (SELECT 1 FROM pg_catalog.pg_proc fn JOIN pg_catalog.pg_namespace ns ON ns.oid=fn.pronamespace
           WHERE ns.nspname='pg_catalog' AND fn.proname IN
             ('pg_read_file','pg_read_binary_file','pg_ls_dir','lo_import','lo_export')
           AND has_function_privilege(r.oid,fn.oid,'EXECUTE'))
       -- A reachable privileged wrapper can change the effective caller in
       -- ways SECURITY DEFINER cannot recover from current_setting('role').
       OR EXISTS (SELECT 1 FROM pg_catalog.pg_proc fn JOIN pg_catalog.pg_namespace ns ON ns.oid=fn.pronamespace
           WHERE fn.prosecdef AND ns.nspname NOT IN ('pg_catalog','information_schema')
             AND fn.oid NOT IN (
               to_regprocedure('public.scanner_fence_unconfirmed_intent(uuid,uuid,uuid)'),
               'public.scanner_fence_lock_integrity()'::regprocedure,
               to_regprocedure('public.scanner_fence_environment_unsafe()'),
               to_regprocedure('public.scanner_enroll_fresh_intent_device(uuid,uuid)'),
               'public.scanner_intent_fence_on_scan()'::regprocedure,
               COALESCE(to_regprocedure('public.scanner_copy_freeze_state(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz)')::oid,0),
               COALESCE(to_regprocedure('public.scanner_get_unverified_freeze(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz)')::oid,0),
               COALESCE(to_regprocedure('public.scanner_freeze_guard_online_scan(uuid)')::oid,0),
               COALESCE(to_regprocedure('public.scanner_freeze_scan_state(uuid)')::oid,0)
             ) AND has_function_privilege(r.oid,fn.oid,'EXECUTE'))
) OR current_setting('session_replication_role') <> 'origin' OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_scans'::regclass
      AND tr.tgname='scanner_intent_fence_on_scan' AND tr.tgfoid='public.scanner_intent_fence_on_scan()'::regprocedure
      AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_devices'::regclass
      AND tr.tgname='scanner_device_reserve_identity' AND tr.tgfoid='public.scanner_device_reserve_identity()'::regprocedure
      AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_devices'::regclass
      AND tr.tgname='scanner_intent_fence_record_birth' AND tr.tgfoid='public.scanner_intent_fence_record_birth()'::regprocedure
      AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_scans'::regclass
      AND tr.tgname='scanner_intent_fence_mark_birth_taint' AND tr.tgfoid='public.scanner_intent_fence_mark_birth_taint()'::regprocedure
      AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_intent_fence_birth_taints'::regclass
      AND tr.tgname='scanner_intent_fence_birth_taint_immutable' AND tr.tgfoid='public.scanner_intent_fence_birth_taint_immutable()'::regprocedure
      AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_intent_fence_births'::regclass
      AND tr.tgname='scanner_intent_fence_birth_immutable' AND tr.tgfoid='public.scanner_intent_fence_birth_immutable()'::regprocedure
      AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_intent_fence_devices'::regclass
      AND tr.tgname='scanner_intent_fence_validate_enrolment' AND tr.tgfoid='public.scanner_intent_fence_validate_enrolment()'::regprocedure
      AND tr.tgtype=7 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_intent_fence_devices'::regclass
      AND tr.tgname='scanner_intent_fence_validate_enrolment_final' AND tr.tgfoid='public.scanner_intent_fence_validate_enrolment()'::regprocedure
      AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_intent_fence_keys'::regclass
      AND tr.tgname='scanner_intent_fence_key_immutable' AND tr.tgfoid='public.scanner_intent_fence_key_immutable()'::regprocedure
      AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_trigger tr WHERE tr.tgrelid='public.scanner_intent_fence_devices'::regclass
      AND tr.tgname='scanner_intent_fence_device_immutable' AND tr.tgfoid='public.scanner_intent_fence_device_immutable()'::regprocedure
      AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0 AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
) OR EXISTS (
    SELECT 1 FROM pg_catalog.pg_class c WHERE c.oid IN (
        SELECT relid FROM integrity_tables UNION SELECT 'public.organizations'::regclass
    ) AND c.relrowsecurity
)
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_fence_environment_unsafe() FROM PUBLIC;

-- Disabled integration primitive for a future explicitly negotiated PairV2.
-- It is only useful inside the transaction that inserted this exact device;
-- a previously issued token cannot be upgraded by calling this function.
-- No public route grants access to it and no capability is advertised.
-- +goose StatementBegin
CREATE FUNCTION scanner_enroll_fresh_intent_device(p_org uuid, p_device uuid)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF p_org IS NULL OR p_device IS NULL THEN
        RAISE EXCEPTION USING ERRCODE='22004', MESSAGE='scanner intent identity required';
    END IF;
    PERFORM public.scanner_fence_lock_integrity();
    IF public.scanner_fence_environment_unsafe() THEN
        RETURN 'unsupported';
    END IF;
    PERFORM 1 FROM public.scanner_devices WHERE id=p_device AND org_id=p_org AND revoked_at IS NULL FOR UPDATE;
    IF NOT FOUND THEN
        RETURN 'unavailable';
    END IF;
    INSERT INTO public.scanner_intent_fence_devices (org_id,device_id) VALUES (p_org,p_device);
    RETURN 'enrolled';
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_enroll_fresh_intent_device(uuid,uuid) FROM PUBLIC;

-- Internal primitive only; no HTTP route calls it. The caller must have
-- authenticated the device, and a future enrolment must first prove there is
-- no older in-flight request. Do not publish capability based on this alone.
-- +goose StatementBegin
CREATE FUNCTION scanner_fence_unconfirmed_intent(p_org uuid, p_device uuid, p_scan uuid)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE current_state text;
DECLARE prior_record boolean;
BEGIN
    IF p_org IS NULL OR p_device IS NULL OR p_scan IS NULL THEN
        RAISE EXCEPTION USING ERRCODE='22004', MESSAGE='scanner intent identity required';
    END IF;
    PERFORM public.scanner_fence_lock_integrity();
    IF public.scanner_fence_environment_unsafe() THEN
        RETURN 'unsupported';
    END IF;
    -- Prevent a successful fence racing a device revoke or deletion.
    PERFORM 1 FROM public.scanner_devices
      WHERE id=p_device AND org_id=p_org AND revoked_at IS NULL FOR SHARE;
    IF NOT FOUND THEN
        RETURN 'unavailable';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.scanner_intent_fence_devices
                   WHERE org_id=p_org AND device_id=p_device) THEN
        RETURN 'unsupported';
    END IF;
    -- If a pre-existing scan is observed, reserve an `open` key: even if
    -- that scan is removed before the later read, absence remains unknown.
    SELECT EXISTS (SELECT 1 FROM public.scanner_scans WHERE org_id=p_org AND device_id=p_device AND scan_id=p_scan)
      INTO prior_record;
    INSERT INTO public.scanner_intent_fence_keys (org_id,device_id,scan_id,state)
      VALUES (p_org,p_device,p_scan,CASE WHEN prior_record THEN 'open' ELSE 'fenced' END)
      ON CONFLICT DO NOTHING;
    SELECT state INTO current_state FROM public.scanner_intent_fence_keys
      WHERE org_id=p_org AND device_id=p_device AND scan_id=p_scan FOR UPDATE;
    IF EXISTS (SELECT 1 FROM public.scanner_scans WHERE org_id=p_org AND device_id=p_device AND scan_id=p_scan) THEN
        IF current_state = 'fenced' THEN
            -- A contradictory persisted history can never become proof of
            -- non-action, even if the scan is later deleted.
            UPDATE public.scanner_intent_fence_keys SET state='unknown'
              WHERE org_id=p_org AND device_id=p_device AND scan_id=p_scan;
            RETURN 'unknown';
        END IF;
        -- This is only an existence observation. The caller still needs an
        -- authenticated, scope-checked canonical identity and stored result;
        -- it must not treat this string as an admission or an ACK.
        RETURN 'record_present_unverified';
    END IF;
    IF current_state = 'fenced' THEN
        RETURN 'fenced';
    END IF;
    RETURN 'unknown';
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_fence_unconfirmed_intent(uuid,uuid,uuid) FROM PUBLIC;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Fail before holding cohort locks when a concurrent pairing or scan is in
-- flight; waiting in reverse order here could deadlock against that writer.
LOCK TABLE scanner_devices, scanner_scans IN SHARE ROW EXCLUSIVE MODE NOWAIT;
LOCK TABLE scanner_intent_fence_devices, scanner_intent_fence_keys IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM scanner_intent_fence_devices) OR
       EXISTS (SELECT 1 FROM scanner_intent_fence_keys) THEN
        RAISE EXCEPTION 'scanner intent fence state exists; rollback is unsafe';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER IF EXISTS scanner_intent_fence_on_scan ON scanner_scans;
DROP TRIGGER IF EXISTS scanner_intent_fence_mark_birth_taint ON scanner_scans;
DROP TRIGGER IF EXISTS scanner_intent_fence_record_birth ON scanner_devices;
DROP FUNCTION IF EXISTS scanner_intent_fence_on_scan();
DROP FUNCTION IF EXISTS scanner_intent_fence_mark_birth_taint();
DROP FUNCTION IF EXISTS scanner_intent_fence_record_birth();
DROP FUNCTION IF EXISTS scanner_fence_unconfirmed_intent(uuid,uuid,uuid);
DROP FUNCTION IF EXISTS scanner_enroll_fresh_intent_device(uuid,uuid);
DROP FUNCTION IF EXISTS scanner_fence_environment_unsafe();
DROP FUNCTION IF EXISTS scanner_fence_lock_integrity();
DROP TABLE scanner_intent_fence_keys;
DROP TABLE scanner_intent_fence_devices;
DROP TABLE scanner_intent_fence_birth_taints;
DROP TABLE scanner_intent_fence_births;
DROP FUNCTION scanner_intent_fence_key_immutable();
DROP FUNCTION scanner_intent_fence_device_immutable();
DROP FUNCTION scanner_intent_fence_validate_enrolment();
DROP FUNCTION scanner_intent_fence_birth_taint_immutable();
DROP FUNCTION scanner_intent_fence_birth_immutable();
