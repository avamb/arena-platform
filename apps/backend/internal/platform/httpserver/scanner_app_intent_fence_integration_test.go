//go:build integration

package httpserver

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const fenceTestInsertScan = `INSERT INTO scanner_scans
	(org_id,device_id,scan_id,kind,scanned_at,received_at,effective_at,clock_synced,time_suspect,offline,verdict,marked,counts_as_entry)
	VALUES ($1,$2,$3,'check',now(),now(),now(),true,false,false,'refused',false,false)`

func expectLockTimeout(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("expected lock timeout 55P03, got %v", err)
	}
}

func restrictedFencePool(t *testing.T, e *ma13Env) *pgxpool.Pool {
	t.Helper()
	role := "scanner_fence_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString() + uuid.NewString()
	quoted := pgx.Identifier{role}.Sanitize()
	// This random credential belongs only to the disposable test role. Use a
	// real login rather than SET ROLE from the privileged test connection, so
	// the tested role cannot reset its session authorization to a superuser.
	if _, err := e.srv.pgxPool.Exec(t.Context(), `CREATE ROLE `+quoted+` LOGIN NOINHERIT PASSWORD '`+password+`'`); err != nil {
		t.Fatalf("create disposable test role: %v", err)
	}
	var pool *pgxpool.Pool
	t.Cleanup(func() {
		if pool != nil {
			pool.Close()
		}
		e.exec(t, `DROP OWNED BY `+quoted)
		e.exec(t, `DROP ROLE `+quoted)
	})
	e.exec(t, `GRANT USAGE ON SCHEMA public TO `+quoted)
	e.exec(t, `GRANT EXECUTE ON FUNCTION public.scanner_fence_unconfirmed_intent(uuid,uuid,uuid) TO `+quoted)
	e.exec(t, `GRANT EXECUTE ON FUNCTION public.scanner_fence_lock_integrity() TO `+quoted)
	e.exec(t, `GRANT EXECUTE ON FUNCTION public.scanner_enroll_fresh_intent_device(uuid,uuid) TO `+quoted)
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = role
	cfg.ConnConfig.Password = password
	pool, err = pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

// Test-only setup: create and enrol a device in one transaction. Production
// has no route that exposes this capability while the protocol is incomplete.
func enrolledFenceDevice(t *testing.T, e *ma13Env, org, pass uuid.UUID) scannerapp.Device {
	t.Helper()
	ctx := t.Context()
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	device, _, err := scannerapp.CreatePassDevice(ctx, tx, scannerapp.DeviceParams{
		OrgID: org, PassID: pass, Label: "Fence test", Platform: scannerapp.PlatformAndroid,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO scanner_intent_fence_devices (org_id,device_id) VALUES ($1,$2)`, org, device.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return device
}

func TestScannerAppIntentFenceDisabledAndDurable(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "intent-fence")
	pass, legacy, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	ctx := t.Context()
	pool := restrictedFencePool(t, e)
	id := uuid.New()
	_, err := pool.Exec(ctx, `INSERT INTO scanner_intent_fence_keys (org_id,device_id,scan_id,state) VALUES ($1,$2,$3,'fenced')`, f.org, legacy.ID, id)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("restricted role may not forge a fence: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO scanner_intent_fence_devices (org_id,device_id) VALUES ($1,$2)`, f.org, legacy.ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("restricted role may not enrol a device: %v", err)
	}
	status, err := scannerapp.FenceUnconfirmedIntent(ctx, e.srv.pgxPool, legacy, id)
	if err != nil || status != scannerapp.IntentUnsupported {
		t.Fatalf("owner role must be rejected: status=%q err=%v", status, err)
	}
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, legacy, id)
	if err != nil || status != scannerapp.IntentUnsupported {
		t.Fatalf("legacy device: status=%q err=%v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `INSERT INTO scanner_intent_fence_devices (org_id,device_id) VALUES ($1,$2)`, f.org, legacy.ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("previously issued device must not be enrolled even without scans: %v", err)
	}
	legacyID := uuid.New()
	e.exec(t, fenceTestInsertScan, f.org, legacy.ID, legacyID)
	if n := e.count(t, `SELECT count(*) FROM scanner_intent_fence_keys WHERE org_id=$1 AND device_id=$2`, f.org, legacy.ID); n != 0 {
		t.Fatalf("legacy scan unexpectedly created fence state: %d", n)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `INSERT INTO scanner_intent_fence_devices (org_id,device_id) VALUES ($1,$2)`, f.org, legacy.ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("legacy device must not be enrolled after token issuance: %v", err)
	}
	device := enrolledFenceDevice(t, e, f.org, pass)
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, device, id)
	if err != nil || status != scannerapp.IntentFenced {
		t.Fatalf("new fence: status=%q err=%v", status, err)
	}
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, device, id)
	if err != nil || status != scannerapp.IntentFenced {
		t.Fatalf("repeated fence: status=%q err=%v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, fenceTestInsertScan, f.org, device.ID, id)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("late scan after fence: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE device_id=$1 AND scan_id=$2`, device.ID, id); n != 0 {
		t.Fatalf("late scan was recorded: %d", n)
	}
	other := uuid.New()
	e.exec(t, fenceTestInsertScan, f.org, device.ID, other)
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, device, other)
	if err != nil || status != scannerapp.IntentRecordUnverified {
		t.Fatalf("existing scan: status=%q err=%v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `UPDATE scanner_intent_fence_keys SET state='fenced' WHERE org_id=$1 AND device_id=$2 AND scan_id=$3`, f.org, device.ID, other)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("existing open key must not be changed into fenced: %v", err)
	}
	// An old key without its scan is ambiguous, not evidence of no action.
	e.exec(t, `DELETE FROM scanner_scans WHERE device_id=$1 AND scan_id=$2`, device.ID, other)
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, device, other)
	if err != nil || status != scannerapp.IntentUnknown {
		t.Fatalf("missing historical scan: status=%q err=%v", status, err)
	}
	wrong := device
	wrong.OrgID = uuid.New()
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, wrong, uuid.New())
	if err != nil || status != scannerapp.IntentUnavailable {
		t.Fatalf("wrong organization: status=%q err=%v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `DELETE FROM scanner_intent_fence_devices WHERE org_id=$1 AND device_id=$2`, f.org, device.ID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("enrolment must not be removed while organization exists: %v", err)
	}
	e.exec(t, `UPDATE scanner_devices SET revoked_at=now() WHERE id=$1`, device.ID)
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, device, uuid.New())
	if err != nil || status != scannerapp.IntentUnavailable {
		t.Fatalf("revoked device: status=%q err=%v", status, err)
	}
}

func TestScannerAppIntentFenceRejectsScanBeforeEnrolment(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "intent-taint")
	pass, _, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	ctx := t.Context()
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	device, _, err := scannerapp.CreatePassDevice(ctx, tx, scannerapp.DeviceParams{
		OrgID: f.org, PassID: pass, Label: "Tainted", Platform: scannerapp.PlatformAndroid,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	scanID := uuid.New()
	if _, err := tx.Exec(ctx, fenceTestInsertScan, f.org, device.ID, scanID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM scanner_scans WHERE device_id=$1 AND scan_id=$2`, device.ID, scanID); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO scanner_intent_fence_devices (org_id,device_id) VALUES ($1,$2)`, f.org, device.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("deleted pre-enrolment scan must prevent enrolment: %v", err)
	}
}

func TestScannerAppIntentFencePairFreshDevice(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "intent-pair")
	pass, _, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	ctx := t.Context()
	now := time.Now().UTC()
	issued, err := scannerapp.IssuePassCode(ctx, e.srv.pgxPool, f.org, pass, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	pool := restrictedFencePool(t, e)
	role := pgx.Identifier{pool.Config().ConnConfig.User}.Sanitize()
	e.exec(t, `GRANT SELECT ON ALL TABLES IN SCHEMA public TO `+role)
	rows, err := e.srv.pgxPool.Query(ctx, `SELECT tablename FROM pg_catalog.pg_tables WHERE schemaname='public' AND tablename NOT IN ('scanner_device_identities','scanner_intent_fence_births','scanner_intent_fence_birth_taints','scanner_intent_fence_devices','scanner_intent_fence_keys')`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, name := range names {
		e.exec(t, `GRANT INSERT, UPDATE, DELETE ON `+pgx.Identifier{"public", name}.Sanitize()+` TO `+role)
	}
	result, err := scannerapp.PairForIntentProtocol(ctx, pool, scannerapp.PairParams{Code: issued.Code, Platform: scannerapp.PlatformAndroid}, now)
	if err != nil {
		t.Fatal(err)
	}
	if result.AccessToken == "" || result.RefreshToken == "" {
		t.Fatal("committed pair must return credentials")
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_intent_fence_devices WHERE org_id=$1 AND device_id=$2`, f.org, result.Device.ID); n != 1 {
		t.Fatalf("enrolment count: %d", n)
	}
}

func TestScannerAppIntentFenceRejectsLateEnrolmentRewrite(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "intent-final-row")
	pass, old, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	ctx := t.Context()
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	device, _, err := scannerapp.CreatePassDevice(ctx, tx, scannerapp.DeviceParams{
		OrgID: f.org, PassID: pass, Label: "Fresh", Platform: scannerapp.PlatformAndroid,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `CREATE FUNCTION public.scanner_test_rewrite_enrolment() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.device_id := current_setting('scanner.test_old_device')::uuid; RETURN NEW; END $$`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `CREATE TRIGGER zz_scanner_test_rewrite BEFORE INSERT ON scanner_intent_fence_devices FOR EACH ROW EXECUTE FUNCTION public.scanner_test_rewrite_enrolment()`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('scanner.test_old_device',$1,true)`, old.ID.String()); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO scanner_intent_fence_devices (org_id,device_id) VALUES ($1,$2)`, f.org, device.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("late rewrite to a previously created device must fail: %v", err)
	}
}

func TestScannerAppIntentFenceSerializesBothOrders(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "intent-race")
	pass, _, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	device := enrolledFenceDevice(t, e, f.org, pass)
	pool := restrictedFencePool(t, e)
	ctx := t.Context()
	begin := func(source *pgxpool.Pool) pgx.Tx {
		t.Helper()
		tx, err := source.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		return tx
	}
	t.Run("fence before scan", func(t *testing.T) {
		id := uuid.New()
		first := begin(pool)
		var status string
		if err := first.QueryRow(ctx, `SELECT scanner_fence_unconfirmed_intent($1,$2,$3)`, f.org, device.ID, id).Scan(&status); err != nil || status != "fenced" {
			t.Fatalf("fence transaction: %q %v", status, err)
		}
		second := begin(e.srv.pgxPool)
		if _, err := second.Exec(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
			t.Fatal(err)
		}
		_, err := second.Exec(ctx, fenceTestInsertScan, f.org, device.ID, id)
		expectLockTimeout(t, err)
		_ = second.Rollback(ctx)
		if err := first.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		_, err = e.srv.pgxPool.Exec(ctx, fenceTestInsertScan, f.org, device.ID, id)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("late scan after commit: %v", err)
		}
	})
	t.Run("scan before fence", func(t *testing.T) {
		id := uuid.New()
		first := begin(e.srv.pgxPool)
		if _, err := first.Exec(ctx, fenceTestInsertScan, f.org, device.ID, id); err != nil {
			t.Fatal(err)
		}
		second := begin(pool)
		if _, err := second.Exec(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
			t.Fatal(err)
		}
		var status string
		err := second.QueryRow(ctx, `SELECT scanner_fence_unconfirmed_intent($1,$2,$3)`, f.org, device.ID, id).Scan(&status)
		expectLockTimeout(t, err)
		_ = second.Rollback(ctx)
		if err := first.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := scannerapp.FenceUnconfirmedIntent(ctx, pool, device, id)
		if err != nil || got != scannerapp.IntentRecordUnverified {
			t.Fatalf("committed scan fence result: %q %v", got, err)
		}
	})
	t.Run("fence rollback leaves no success", func(t *testing.T) {
		id := uuid.New()
		first := begin(pool)
		var status string
		if err := first.QueryRow(ctx, `SELECT scanner_fence_unconfirmed_intent($1,$2,$3)`, f.org, device.ID, id).Scan(&status); err != nil || status != "fenced" {
			t.Fatalf("fence in transaction: %q %v", status, err)
		}
		second := begin(pool)
		if _, err := second.Exec(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
			t.Fatal(err)
		}
		err := second.QueryRow(ctx, `SELECT scanner_fence_unconfirmed_intent($1,$2,$3)`, f.org, device.ID, id).Scan(&status)
		expectLockTimeout(t, err)
		_ = second.Rollback(ctx)
		if err := first.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		// The rolled-back provisional result was never durable. A later scan
		// can be committed and must then be reported only as unverified.
		e.exec(t, fenceTestInsertScan, f.org, device.ID, id)
		got, err := scannerapp.FenceUnconfirmedIntent(ctx, pool, device, id)
		if err != nil || got != scannerapp.IntentRecordUnverified {
			t.Fatalf("after fence rollback: %q %v", got, err)
		}
	})
}

func TestScannerAppIntentFenceRejectsUnsafeRuntimeRoleAndDDL(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "intent-role")
	pass, _, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	device := enrolledFenceDevice(t, e, f.org, pass)
	pool := restrictedFencePool(t, e)
	role := pgx.Identifier{pool.Config().ConnConfig.User}.Sanitize()
	ctx := t.Context()
	assertUnsupported := func(label string) {
		t.Helper()
		scanID := uuid.New()
		status, err := scannerapp.FenceUnconfirmedIntent(ctx, pool, device, scanID)
		if err != nil || status != scannerapp.IntentUnsupported {
			t.Fatalf("%s: status=%q err=%v", label, status, err)
		}
		var direct string
		if err := pool.QueryRow(ctx, `SELECT public.scanner_fence_unconfirmed_intent($1,$2,$3)`, f.org, device.ID, scanID).Scan(&direct); err != nil || direct != "unsupported" {
			t.Fatalf("%s direct SQL: status=%q err=%v", label, direct, err)
		}
	}
	// Column-only grants must not evade the table privilege check.
	e.exec(t, `GRANT INSERT (org_id) ON scanner_intent_fence_keys TO `+role)
	assertUnsupported("column grant")
	e.exec(t, `REVOKE INSERT (org_id) ON scanner_intent_fence_keys FROM `+role)
	// A NOINHERIT login may still SET ROLE to a writer, so inspect the role
	// graph rather than only the current effective grants.
	writer := pgx.Identifier{"scanner_fence_writer_" + strings.ReplaceAll(uuid.NewString(), "-", "")}.Sanitize()
	e.exec(t, `CREATE ROLE `+writer+` NOLOGIN`)
	t.Cleanup(func() {
		e.exec(t, `REVOKE `+writer+` FROM `+role)
		e.exec(t, `DROP OWNED BY `+writer)
		e.exec(t, `DROP ROLE `+writer)
	})
	e.exec(t, `GRANT INSERT (org_id) ON scanner_intent_fence_keys TO `+writer)
	e.exec(t, `GRANT `+writer+` TO `+role)
	assertUnsupported("reachable NOINHERIT writer")
	e.exec(t, `REVOKE `+writer+` FROM `+role)
	// Predefined server-file/program roles are unsafe even without ordinary
	// table grants, including through NOINHERIT membership.
	e.exec(t, `GRANT pg_read_server_files TO `+role)
	assertUnsupported("reachable predefined server role")
	e.exec(t, `REVOKE pg_read_server_files FROM `+role)
	// An explicit EXECUTE grant can expose server files without membership in
	// a predefined role; checking role names alone is insufficient.
	e.exec(t, `GRANT EXECUTE ON FUNCTION pg_catalog.pg_read_file(text) TO `+role)
	assertUnsupported("direct server-file function grant")
	e.exec(t, `REVOKE EXECUTE ON FUNCTION pg_catalog.pg_read_file(text) FROM `+role)
	// A role able to suppress triggers must not claim durable fencing.
	e.exec(t, `GRANT SET ON PARAMETER session_replication_role TO `+role)
	assertUnsupported("replication role parameter grant")
	e.exec(t, `REVOKE SET ON PARAMETER session_replication_role FROM `+role)
	e.exec(t, `GRANT TRIGGER ON scanner_scans TO `+role)
	assertUnsupported("trigger grant")
	e.exec(t, `REVOKE TRIGGER ON scanner_scans FROM `+role)
	// An executable privileged wrapper must not hide a changed effective
	// caller from the SECURITY DEFINER environment audit.
	e.exec(t, `CREATE FUNCTION public.scanner_test_fence_wrapper(uuid,uuid,uuid) RETURNS text
		LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, public
		AS $$ SELECT public.scanner_fence_unconfirmed_intent($1,$2,$3) $$`)
	t.Cleanup(func() { e.exec(t, `DROP FUNCTION IF EXISTS public.scanner_test_fence_wrapper(uuid,uuid,uuid)`) })
	e.exec(t, `REVOKE ALL ON FUNCTION public.scanner_test_fence_wrapper(uuid,uuid,uuid) FROM PUBLIC`)
	e.exec(t, `GRANT EXECUTE ON FUNCTION public.scanner_test_fence_wrapper(uuid,uuid,uuid) TO `+role)
	var nested string
	if err := pool.QueryRow(ctx, `SELECT public.scanner_test_fence_wrapper($1,$2,$3)`, f.org, device.ID, uuid.New()).Scan(&nested); err != nil || nested != "unsupported" {
		t.Fatalf("nested privileged wrapper: status=%q err=%v", nested, err)
	}
	e.exec(t, `DROP FUNCTION public.scanner_test_fence_wrapper(uuid,uuid,uuid)`)
	// A restricted current_user reached via SET ROLE is still unsafe when
	// session_user can RESET ROLE to the privileged owner.
	cfg, err := pgxpool.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET ROLE `+role)
		return err
	}
	setRolePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	status, err := scannerapp.FenceUnconfirmedIntent(ctx, setRolePool, device, uuid.New())
	setRolePool.Close()
	if err != nil || status != scannerapp.IntentUnsupported {
		t.Fatalf("privileged session_user after SET ROLE: %q %v", status, err)
	}
	// The integrity lock must prevent ALTER TABLE from disabling the trigger
	// during the same transaction that checks and creates a fence.
	lockTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback(context.Background())
	if _, err := lockTx.Exec(ctx, `SELECT public.scanner_fence_lock_integrity()`); err != nil {
		t.Fatal(err)
	}
	ddlTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ddlTx.Rollback(context.Background())
	if _, err := ddlTx.Exec(ctx, `SET LOCAL lock_timeout='100ms'`); err != nil {
		t.Fatal(err)
	}
	_, err = ddlTx.Exec(ctx, `ALTER TABLE scanner_scans DISABLE TRIGGER scanner_intent_fence_on_scan`)
	expectLockTimeout(t, err)
	_ = ddlTx.Rollback(ctx)
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// An already-disabled trigger is detected before producing a fence.
	e.exec(t, `ALTER TABLE scanner_scans DISABLE TRIGGER scanner_intent_fence_on_scan`)
	t.Cleanup(func() { e.exec(t, `ALTER TABLE scanner_scans ENABLE TRIGGER scanner_intent_fence_on_scan`) })
	assertUnsupported("disabled scan trigger")
	e.exec(t, `ALTER TABLE scanner_scans ENABLE TRIGGER scanner_intent_fence_on_scan`)
	e.exec(t, `ALTER TABLE scanner_scans ENABLE ROW LEVEL SECURITY`)
	t.Cleanup(func() { e.exec(t, `ALTER TABLE scanner_scans DISABLE ROW LEVEL SECURITY`) })
	assertUnsupported("row-level security on scan history")
	e.exec(t, `ALTER TABLE scanner_scans DISABLE ROW LEVEL SECURITY`)
}
