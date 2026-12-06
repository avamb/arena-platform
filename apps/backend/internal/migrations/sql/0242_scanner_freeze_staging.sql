-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Disabled internal staging only. This is not a completeness proof: historic
-- devices are over-approximated, grant/scan paths and durable client ACKs are
-- not fenced yet. No application role is granted access to these functions.
CREATE TABLE scanner_freeze_rounds (
    id uuid PRIMARY KEY,
    org_id uuid NOT NULL REFERENCES organizations(id),
    session_id uuid NOT NULL REFERENCES sessions(id),
    source_revision bigint NOT NULL CHECK (source_revision >= 0),
    target_enabled boolean NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (org_id, session_id)
);
CREATE TABLE scanner_freeze_roster (
    round_id uuid NOT NULL REFERENCES scanner_freeze_rounds(id),
    device_id uuid NOT NULL,
    PRIMARY KEY (round_id, device_id)
);
CREATE TABLE scanner_freeze_ack_claims (
    round_id uuid NOT NULL,
    device_id uuid NOT NULL,
    claimed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (round_id, device_id),
    FOREIGN KEY (round_id, device_id) REFERENCES scanner_freeze_roster(round_id, device_id)
);
REVOKE ALL ON scanner_freeze_rounds, scanner_freeze_roster, scanner_freeze_ack_claims FROM PUBLIC;

-- DB role is trusted only to call this narrow reader after device-token and
-- permission middleware. It must not be used as device authentication. The
-- returned status contains no roster, acknowledgement or ticket data.
-- +goose StatementBegin
CREATE FUNCTION scanner_copy_freeze_state(p_org uuid, p_device uuid, p_pass uuid, p_user uuid, p_session uuid, p_token_hash text, p_after timestamptz, p_now timestamptz)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public SET row_security=off AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
      RAISE EXCEPTION USING ERRCODE='25001', MESSAGE='copy scope check requires read committed';
    END IF;
    IF p_org IS NULL OR p_device IS NULL OR p_session IS NULL OR p_after IS NULL OR p_now IS NULL OR p_token_hash IS NULL OR ((p_pass IS NULL) = (p_user IS NULL)) THEN
      RETURN 'unavailable';
    END IF;
    PERFORM 1 FROM public.organizations WHERE id=p_org AND deleted_at IS NULL FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    -- Match the org -> pass -> device -> session -> event -> pass-session order.
    -- NOWAIT avoids inversion with other writers: uncertainty is not success.
    IF p_pass IS NOT NULL THEN
      PERFORM 1 FROM public.scanner_passes WHERE id=p_pass AND org_id=p_org AND revoked_at IS NULL
        AND (kind='demo' OR valid_until > p_now) FOR SHARE NOWAIT;
      IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    END IF;
    PERFORM 1 FROM public.scanner_devices WHERE id=p_device AND org_id=p_org
      AND pass_id IS NOT DISTINCT FROM p_pass AND user_id IS NOT DISTINCT FROM p_user
      AND revoked_at IS NULL AND access_token_hash=p_token_hash AND access_expires_at > p_now FOR SHARE NOWAIT;
    IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    IF p_user IS NOT NULL THEN
      PERFORM 1 FROM public.memberships m
        JOIN public.users u ON u.id=m.user_id AND u.deactivated_at IS NULL
        JOIN public.roles r ON r.org_id IS NULL AND r.name=m.role
        JOIN public.role_permissions rp ON rp.role_id=r.id
        JOIN public.permissions p ON p.id=rp.permission_id AND p.name='scan.perform'
        WHERE m.user_id=p_user AND m.org_id=p_org AND m.status='active'
          AND m.role NOT IN ('platform_superadmin','platform_operator')
        FOR SHARE OF m,u,r,rp,p NOWAIT;
      IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    END IF;
    PERFORM 1 FROM public.sessions s JOIN public.events e ON e.id=s.event_id
      WHERE s.id=p_session AND e.org_id=p_org AND e.deleted_at IS NULL
        AND s.deleted_at IS NULL AND s.status IN ('scheduled','completed','cancelled')
        AND s.sales_mode <> 'external' AND (p_pass IS NOT NULL OR s.end_at >= p_after)
      FOR SHARE OF s,e NOWAIT;
    IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    IF p_pass IS NOT NULL THEN
      PERFORM 1 FROM public.scanner_pass_sessions WHERE pass_id=p_pass AND session_id=p_session FOR SHARE NOWAIT;
      IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM public.scanner_freeze_rounds WHERE org_id=p_org AND session_id=p_session) THEN RETURN 'frozen'; END IF;
    RETURN 'open';
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_copy_freeze_state(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz) FROM PUBLIC;

-- Informational only: the roster is not proven complete and this response
-- must never be treated as an invitation to ACK or switch modes.
-- +goose StatementBegin
CREATE FUNCTION scanner_get_unverified_freeze(p_org uuid, p_device uuid, p_pass uuid, p_user uuid, p_session uuid, p_token_hash text, p_after timestamptz, p_now timestamptz)
RETURNS jsonb LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public SET row_security=off AS $$
DECLARE status text; result jsonb;
BEGIN
    status := public.scanner_copy_freeze_state(p_org,p_device,p_pass,p_user,p_session,p_token_hash,p_after,p_now);
    IF status <> 'frozen' THEN RETURN NULL; END IF;
    SELECT jsonb_build_object('round_id',r.id,'session_id',r.session_id,
      'source_revision',r.source_revision,'target_enabled',r.target_enabled,
      'ack_eligible',false,'state','staged_unverified') INTO result
      FROM public.scanner_freeze_rounds r JOIN public.scanner_freeze_roster d ON d.round_id=r.id
      WHERE r.org_id=p_org AND r.session_id=p_session AND d.device_id=p_device;
    RETURN result;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_get_unverified_freeze(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz) FROM PUBLIC;

-- The same transaction-scoped lock serializes staging with issuance of a new
-- copy. NOWAIT prevents waiting on the barrier while holding other locks.
-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_copy_barrier() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
      RAISE EXCEPTION USING ERRCODE='25001', MESSAGE='scanner freeze barrier requires read committed';
    END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended(NEW.org_id::text, 782938)) THEN
        RAISE EXCEPTION USING ERRCODE='55P03', MESSAGE='scanner freeze barrier busy';
    END IF;
    IF EXISTS (SELECT 1 FROM public.scanner_freeze_rounds WHERE org_id=NEW.org_id AND session_id=NEW.session_id) THEN
        RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner copy issuance frozen';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_copy_barrier() FROM PUBLIC;
CREATE TRIGGER scanner_freeze_copy_barrier BEFORE INSERT ON scanner_copy_downloads
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_copy_barrier();

-- Online decisions, including replay, must enter this transaction-scoped
-- barrier before lookup. Offline uploads are deliberately not blocked: they
-- describe physical events which must be preserved and drained.
-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_scan_state(p_org uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public SET row_security=off AS $$
BEGIN
    IF p_org IS NULL THEN RAISE EXCEPTION USING ERRCODE='22004', MESSAGE='missing scan organization'; END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
      RAISE EXCEPTION USING ERRCODE='25001', MESSAGE='scanner online barrier requires read committed';
    END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended(p_org::text,782938)) THEN
      RAISE EXCEPTION USING ERRCODE='55P03', MESSAGE='scanner freeze barrier busy';
    END IF;
    RETURN EXISTS (SELECT 1 FROM public.scanner_freeze_rounds WHERE org_id=p_org);
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_scan_state(uuid) FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_guard_online_scan(p_org uuid) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public SET row_security=off AS $$
BEGIN
    IF public.scanner_freeze_scan_state(p_org) THEN
      RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner online decisions frozen';
    END IF;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_guard_online_scan(uuid) FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_scan_barrier() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public SET row_security=off AS $$
BEGIN
    IF NOT NEW.offline THEN PERFORM public.scanner_freeze_guard_online_scan(NEW.org_id); END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_scan_barrier() FROM PUBLIC;
CREATE TRIGGER scanner_freeze_scan_barrier BEFORE INSERT ON scanner_scans
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_scan_barrier();
CREATE TRIGGER scanner_freeze_scan_barrier_final AFTER INSERT ON scanner_scans
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_scan_barrier();

-- Conservatively block changes that can create or alter device grants while
-- any session in the organization has an unresolved staged round. Shared
-- locks allow unrelated ordinary writers to proceed concurrently.
-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_check_grant_org(p_org uuid) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
    IF p_org IS NULL THEN RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='unknown grant organization'; END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
      RAISE EXCEPTION USING ERRCODE='25001', MESSAGE='scanner grant barrier requires read committed';
    END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended(p_org::text, 782938)) THEN
      RAISE EXCEPTION USING ERRCODE='55P03', MESSAGE='scanner freeze barrier busy';
    END IF;
    IF EXISTS (SELECT 1 FROM public.scanner_freeze_rounds WHERE org_id=p_org) THEN
      RAISE EXCEPTION USING ERRCODE='23514', MESSAGE='scanner grants frozen';
    END IF;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_check_grant_org(uuid) FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_device_grant_barrier() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN PERFORM public.scanner_freeze_check_grant_org(OLD.org_id); END IF;
    IF TG_OP <> 'DELETE' THEN PERFORM public.scanner_freeze_check_grant_org(NEW.org_id); RETURN NEW; END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_device_grant_barrier() FROM PUBLIC;
CREATE TRIGGER scanner_freeze_device_grant_barrier BEFORE INSERT OR DELETE OR UPDATE OF org_id,pass_id,user_id ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_device_grant_barrier();
CREATE TRIGGER scanner_freeze_device_grant_barrier_final AFTER UPDATE ON scanner_devices
    FOR EACH ROW WHEN (OLD.org_id IS DISTINCT FROM NEW.org_id OR OLD.pass_id IS DISTINCT FROM NEW.pass_id OR OLD.user_id IS DISTINCT FROM NEW.user_id)
    EXECUTE FUNCTION scanner_freeze_device_grant_barrier();
CREATE TRIGGER scanner_freeze_device_grant_barrier_insert_final AFTER INSERT ON scanner_devices
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_device_grant_barrier();

-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_pass_barrier() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
    -- Revocation removes access but never releases the roster obligation.
    -- Only a one-way change of revocation fields is exempt. Revocation does
    -- not alter the append-only device identity roster and must remain
    -- available even while prepare holds the exclusive barrier.
    IF TG_OP='UPDATE' AND OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL AND
       (to_jsonb(OLD) - 'revoked_at' - 'revoked_by_user_id') =
       (to_jsonb(NEW) - 'revoked_at' - 'revoked_by_user_id') THEN
      RETURN NEW;
    END IF;
    IF TG_OP <> 'INSERT' THEN PERFORM public.scanner_freeze_check_grant_org(OLD.org_id); END IF;
    IF TG_OP <> 'DELETE' THEN PERFORM public.scanner_freeze_check_grant_org(NEW.org_id); RETURN NEW; END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_pass_barrier() FROM PUBLIC;
CREATE TRIGGER scanner_freeze_pass_barrier BEFORE INSERT OR UPDATE OR DELETE ON scanner_passes
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_pass_barrier();
CREATE TRIGGER scanner_freeze_pass_barrier_final AFTER UPDATE ON scanner_passes
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_pass_barrier();
CREATE TRIGGER scanner_freeze_pass_barrier_insert_final AFTER INSERT ON scanner_passes
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_pass_barrier();

-- +goose StatementBegin
CREATE FUNCTION scanner_freeze_pass_session_barrier() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public SET row_security=off AS $$
DECLARE owner_id uuid;
BEGIN
    IF TG_OP <> 'INSERT' THEN
      SELECT org_id INTO owner_id FROM public.scanner_passes WHERE id=OLD.pass_id FOR SHARE NOWAIT;
      -- A parent DELETE has already passed scanner_freeze_pass_barrier;
      -- the row is invisible during its own FK cascade.
      IF NOT FOUND AND TG_OP='DELETE' THEN RETURN OLD; END IF;
      PERFORM public.scanner_freeze_check_grant_org(owner_id);
    END IF;
    IF TG_OP <> 'DELETE' THEN
      SELECT org_id INTO owner_id FROM public.scanner_passes WHERE id=NEW.pass_id FOR SHARE NOWAIT;
      PERFORM public.scanner_freeze_check_grant_org(owner_id);
      RETURN NEW;
    END IF;
    RETURN OLD;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_freeze_pass_session_barrier() FROM PUBLIC;
CREATE TRIGGER scanner_freeze_pass_session_barrier BEFORE INSERT OR UPDATE OR DELETE ON scanner_pass_sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_pass_session_barrier();
CREATE TRIGGER scanner_freeze_pass_session_barrier_final AFTER UPDATE ON scanner_pass_sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_pass_session_barrier();
CREATE TRIGGER scanner_freeze_pass_session_barrier_insert_final AFTER INSERT ON scanner_pass_sessions
    FOR EACH ROW EXECUTE FUNCTION scanner_freeze_pass_session_barrier();

-- +goose StatementBegin
CREATE FUNCTION scanner_prepare_freeze_staging(p_id uuid, p_org uuid, p_session uuid, p_target boolean)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE revision bigint; existing public.scanner_freeze_rounds%ROWTYPE;
BEGIN
    IF p_id IS NULL OR p_org IS NULL OR p_session IS NULL OR p_target IS NULL THEN
        RAISE EXCEPTION USING ERRCODE='22004', MESSAGE='missing freeze identity';
    END IF;
    IF current_setting('transaction_isolation') <> 'read committed' THEN
      RAISE EXCEPTION USING ERRCODE='25001', MESSAGE='scanner freeze staging requires read committed';
    END IF;
    IF NOT pg_try_advisory_xact_lock(hashtextextended(p_org::text, 782938)) THEN
        RAISE EXCEPTION USING ERRCODE='55P03', MESSAGE='scanner freeze barrier busy';
    END IF;
    SELECT * INTO existing FROM public.scanner_freeze_rounds WHERE id=p_id;
    IF FOUND THEN
      IF existing.org_id=p_org AND existing.session_id=p_session AND existing.target_enabled=p_target THEN
        RETURN 'staged_unverified';
      END IF;
      RETURN 'conflict';
    END IF;
    IF EXISTS (SELECT 1 FROM public.scanner_freeze_rounds WHERE org_id=p_org AND session_id=p_session) THEN
      RETURN 'conflict';
    END IF;
    SELECT s.scanner_exit_revision INTO revision FROM public.sessions s
      JOIN public.events e ON e.id=s.event_id
      WHERE s.id=p_session AND e.org_id=p_org FOR SHARE OF s,e;
    IF NOT FOUND THEN RETURN 'unavailable'; END IF;
    INSERT INTO public.scanner_freeze_rounds(id,org_id,session_id,source_revision,target_enabled)
      VALUES(p_id,p_org,p_session,revision,p_target);
    INSERT INTO public.scanner_freeze_roster(round_id,device_id)
      SELECT p_id,device_id FROM public.scanner_device_identities WHERE org_id=p_org;
    RETURN 'staged_unverified';
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_prepare_freeze_staging(uuid,uuid,uuid,boolean) FROM PUBLIC;

-- A claim is evidence only that this unexposed function was called, never a
-- verified empty queue. Authentication, lineage and client proof are absent.
-- +goose StatementBegin
CREATE FUNCTION scanner_record_freeze_ack_claim(p_round uuid, p_device uuid)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.scanner_freeze_roster WHERE round_id=p_round AND device_id=p_device) THEN
        RETURN 'unavailable';
    END IF;
    INSERT INTO public.scanner_freeze_ack_claims(round_id,device_id) VALUES(p_round,p_device)
      ON CONFLICT DO NOTHING;
    RETURN 'claim_unverified';
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION scanner_record_freeze_ack_claim(uuid,uuid) FROM PUBLIC;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'freeze staging requires an audited rollback procedure';
END $$;
-- +goose StatementEnd
DROP TRIGGER scanner_freeze_copy_barrier ON scanner_copy_downloads;
DROP FUNCTION scanner_freeze_copy_barrier();
DROP FUNCTION scanner_prepare_freeze_staging(uuid,uuid,uuid,boolean);
DROP FUNCTION scanner_record_freeze_ack_claim(uuid,uuid);
DROP TABLE scanner_freeze_ack_claims;
DROP TABLE scanner_freeze_roster;
DROP TABLE scanner_freeze_rounds;
