package scannerapp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// IntentFenceStatus is deliberately narrower than a scan result. In
// particular, record-present is not an admission and is not evidence that a
// stored record has the same payload. Callers must never use it as an ACK.
type IntentFenceStatus string

const (
	IntentFenced           IntentFenceStatus = "fenced"
	IntentRecordUnverified IntentFenceStatus = "record_present_unverified"
	IntentUnknown          IntentFenceStatus = "unknown"
	IntentUnsupported      IntentFenceStatus = "unsupported"
	IntentUnavailable      IntentFenceStatus = "unavailable"
)

var ErrInvalidIntentIdentity = errors.New("scannerapp: invalid intent identity")

// FenceUnconfirmedIntent serializes reconciliation with scan insertion. The
// device must already have been authenticated by the caller. No HTTP route or
// capability enables this operation yet: enrolment, canonical payload checks,
// database lineage and durable client recovery are not implemented.
func FenceUnconfirmedIntent(ctx context.Context, db *pgxpool.Pool, d Device, scanID uuid.UUID) (IntentFenceStatus, error) {
	if d.ID == uuid.Nil || d.OrgID == uuid.Nil || scanID == uuid.Nil {
		return "", ErrInvalidIntentIdentity
	}
	if db == nil {
		return "", errors.New("scannerapp: intent fence database unavailable")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("scannerapp: begin intent fence: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	// Do not let a caller-controlled search path shadow catalog functions used
	// by the role audit. The SQL SECURITY DEFINER entry point has the same
	// fixed search path independently.
	if _, err := tx.Exec(ctx, `SET LOCAL search_path = pg_catalog, public`); err != nil {
		return "", fmt.Errorf("scannerapp: set intent fence search path: %w", err)
	}
	// Prevent concurrent table DDL from invalidating the trigger inspection
	// during this transaction. Failure is unknown, never a successful fence.
	if _, err := tx.Exec(ctx, `SELECT public.scanner_fence_lock_integrity()`); err != nil {
		return "", fmt.Errorf("scannerapp: lock intent fence integrity: %w", err)
	}
	// An application role which owns or can write the fence tables can forge
	// a tombstone without this transaction's checks. Such a deployment cannot
	// use this primitive as evidence, even if the SQL function exists.
	var unsafeRole bool
	if err := tx.QueryRow(ctx, `WITH RECURSIVE reachable(oid) AS (
		SELECT oid FROM pg_catalog.pg_roles WHERE rolname IN (current_user, session_user)
		UNION
		SELECT m.roleid FROM pg_catalog.pg_auth_members m JOIN reachable r ON m.member = r.oid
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
	SELECT NOT EXISTS (SELECT 1 FROM reachable) OR EXISTS (
		SELECT 1 FROM reachable r JOIN pg_catalog.pg_roles role ON role.oid = r.oid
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
		       'public.scanner_fence_unconfirmed_intent(uuid,uuid,uuid)'::regprocedure,
		       'public.scanner_fence_lock_integrity()'::regprocedure,
		       'public.scanner_fence_environment_unsafe()'::regprocedure,
		       'public.scanner_enroll_fresh_intent_device(uuid,uuid)'::regprocedure
		   ) AND fn.proowner=r.oid)
		   OR EXISTS (SELECT 1 FROM pg_catalog.pg_proc fn JOIN pg_catalog.pg_namespace ns ON ns.oid=fn.pronamespace
		       WHERE ns.nspname='pg_catalog' AND fn.proname IN
		         ('pg_read_file','pg_read_binary_file','pg_ls_dir','lo_import','lo_export')
		       AND has_function_privilege(r.oid,fn.oid,'EXECUTE'))
	) OR current_setting('session_replication_role') <> 'origin' OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_scans'::regclass
		  AND tr.tgname='scanner_intent_fence_on_scan'
		  AND tr.tgfoid='public.scanner_intent_fence_on_scan()'::regprocedure
		  AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_scans'::regclass
		  AND tr.tgname='scanner_intent_fence_mark_birth_taint'
		  AND tr.tgfoid='public.scanner_intent_fence_mark_birth_taint()'::regprocedure
		  AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_intent_fence_birth_taints'::regclass
		  AND tr.tgname='scanner_intent_fence_birth_taint_immutable'
		  AND tr.tgfoid='public.scanner_intent_fence_birth_taint_immutable()'::regprocedure
		  AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_devices'::regclass
		  AND tr.tgname='scanner_device_reserve_identity'
		  AND tr.tgfoid='public.scanner_device_reserve_identity()'::regprocedure
		  AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_devices'::regclass
		  AND tr.tgname='scanner_intent_fence_record_birth'
		  AND tr.tgfoid='public.scanner_intent_fence_record_birth()'::regprocedure
		  AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_intent_fence_births'::regclass
		  AND tr.tgname='scanner_intent_fence_birth_immutable'
		  AND tr.tgfoid='public.scanner_intent_fence_birth_immutable()'::regprocedure
		  AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_intent_fence_devices'::regclass
		  AND tr.tgname='scanner_intent_fence_validate_enrolment'
		  AND tr.tgfoid='public.scanner_intent_fence_validate_enrolment()'::regprocedure
		  AND tr.tgtype=7 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_intent_fence_devices'::regclass
		  AND tr.tgname='scanner_intent_fence_validate_enrolment_final'
		  AND tr.tgfoid='public.scanner_intent_fence_validate_enrolment()'::regprocedure
		  AND tr.tgtype=5 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_intent_fence_keys'::regclass
		  AND tr.tgname='scanner_intent_fence_key_immutable'
		  AND tr.tgfoid='public.scanner_intent_fence_key_immutable()'::regprocedure
		  AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR NOT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger tr
		WHERE tr.tgrelid='public.scanner_intent_fence_devices'::regclass
		  AND tr.tgname='scanner_intent_fence_device_immutable'
		  AND tr.tgfoid='public.scanner_intent_fence_device_immutable()'::regprocedure
		  AND tr.tgtype=27 AND tr.tgqual IS NULL AND tr.tgnargs=0
		  AND tr.tgenabled IN ('O','A') AND NOT tr.tgisinternal
	) OR EXISTS (
		SELECT 1 FROM pg_catalog.pg_class c WHERE c.oid IN (
			SELECT relid FROM integrity_tables UNION SELECT 'public.organizations'::regclass
		) AND c.relrowsecurity
	)`).Scan(&unsafeRole); err != nil {
		return "", fmt.Errorf("scannerapp: inspect intent fence role: %w", err)
	}
	if unsafeRole {
		return IntentUnsupported, nil
	}
	var status string
	if err := tx.QueryRow(ctx, `SELECT public.scanner_fence_unconfirmed_intent($1,$2,$3)`, d.OrgID, d.ID, scanID).Scan(&status); err != nil {
		return "", fmt.Errorf("scannerapp: fence intent: %w", err)
	}
	switch IntentFenceStatus(status) {
	case IntentFenced, IntentRecordUnverified, IntentUnknown, IntentUnsupported, IntentUnavailable:
		if err := tx.Commit(ctx); err != nil {
			// An ambiguous commit never becomes a durable-success response.
			return "", fmt.Errorf("scannerapp: commit intent fence: %w", err)
		}
		return IntentFenceStatus(status), nil
	default:
		return "", fmt.Errorf("scannerapp: invalid intent fence result %q", status)
	}
}
