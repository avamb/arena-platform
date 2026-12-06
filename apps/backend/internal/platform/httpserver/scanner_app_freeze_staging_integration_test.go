//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func freezeAuthenticatedDevice(t *testing.T, pool *pgxpool.Pool, raw string) scannerapp.Device {
	t.Helper()
	d, err := scannerapp.Authenticate(t.Context(), pool, raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestScannerFreezeStagingCopyBarrierAndUnverifiedClaim(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "freeze-staging")
	pass, device, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	secondPass, secondDevice, _ := e.passDeviceFor(t, f.org, "Gate 2", f.session)
	ctx := t.Context()
	round := uuid.New()
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM scanner_freeze_ack_claims WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_roster WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_rounds WHERE id=$1`, round)
	})
	insert := `INSERT INTO scanner_copy_downloads(org_id,device_id,session_id,horizon,scope,names,tickets_total,started_at)
      VALUES($1,$2,$3,pg_current_xact_id(),'test',false,0,now())`
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, insert, f.org, device.ID, f.session); err != nil {
		t.Fatal(err)
	}
	other, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(context.Background())
	if _, err = other.Exec(ctx, insert, f.org, secondDevice.ID, f.session); err != nil {
		t.Fatalf("concurrent legacy copy should be permitted: %v", err)
	}
	var status string
	err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_prepare_freeze_staging($1,$2,$3,false)`, round, f.org, f.session).Scan(&status)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("in-flight copy must block staging: %v", err)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	grant, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer grant.Rollback(context.Background())
	if _, err = grant.Exec(ctx, `UPDATE scanner_passes SET label=label WHERE id=$1`, pass); err != nil {
		t.Fatal(err)
	}
	err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status)
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("in-flight grant must block staging: %v", err)
	}
	if err = grant.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	stale, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Rollback(context.Background())
	if _, err = stale.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`); err != nil {
		t.Fatal(err)
	}
	if _, err = stale.Exec(ctx, `SELECT count(*) FROM scanner_freeze_rounds`); err != nil {
		t.Fatal(err)
	}
	preparing, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer preparing.Rollback(context.Background())
	if err = preparing.QueryRow(ctx, `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status); err != nil || status != "staged_unverified" {
		t.Fatalf("uncommitted stage: %q %v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, insert, f.org, device.ID, f.session)
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("uncommitted freeze must block copy: %v", err)
	}
	if disabled, err := scannerapp.DisablePass(ctx, e.srv.pgxPool, f.org, secondPass, nil, time.Now()); err != nil || !disabled {
		t.Fatalf("revoke concurrent with prepare: %v %v", disabled, err)
	}
	var rosterCount int
	if err = preparing.QueryRow(ctx, `SELECT count(*) FROM scanner_freeze_roster WHERE round_id=$1 AND device_id=$2`, round, secondDevice.ID).Scan(&rosterCount); err != nil || rosterCount != 1 {
		t.Fatalf("concurrent revoke must retain obligation: %d %v", rosterCount, err)
	}
	if err = preparing.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status); err != nil || status != "staged_unverified" {
		t.Fatalf("stage: %q %v", status, err)
	}
	_, err = stale.Exec(ctx, `UPDATE scanner_passes SET label=label WHERE id=$1`, pass)
	if !errors.As(err, &pe) || pe.Code != "25001" {
		t.Fatalf("stale snapshot must fail closed: %v", err)
	}
	if err = stale.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status); err != nil || status != "staged_unverified" {
		t.Fatalf("stage replay: %q %v", status, err)
	}
	if err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_prepare_freeze_staging($1,$2,$3,false)`, round, f.org, f.session).Scan(&status); err != nil || status != "conflict" {
		t.Fatalf("stage target mismatch: %q %v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, insert, f.org, device.ID, f.session)
	if !errors.As(err, &pe) || pe.Code != "23514" {
		t.Fatalf("new copy must be blocked: %v", err)
	}
	for _, query := range []string{
		`UPDATE scanner_passes SET label=label WHERE id=$1`,
		`DELETE FROM scanner_pass_sessions WHERE pass_id=$1`,
	} {
		_, err = e.srv.pgxPool.Exec(ctx, query, pass)
		if !errors.As(err, &pe) || pe.Code != "23514" {
			t.Fatalf("grant mutation must be blocked: %v", err)
		}
	}
	_, err = e.srv.pgxPool.Exec(ctx, `UPDATE scanner_devices SET pass_id=pass_id WHERE id=$1`, device.ID)
	if !errors.As(err, &pe) || pe.Code != "23514" {
		t.Fatalf("device grant change must be blocked: %v", err)
	}
	late, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Rollback(context.Background())
	if _, err = late.Exec(ctx, `CREATE FUNCTION public.scanner_test_late_device_scope() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.pass_id := current_setting('scanner.test_pass')::uuid; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err = late.Exec(ctx, `CREATE TRIGGER zz_scanner_test_late BEFORE UPDATE ON scanner_devices FOR EACH ROW EXECUTE FUNCTION public.scanner_test_late_device_scope()`); err != nil {
		t.Fatal(err)
	}
	if _, err = late.Exec(ctx, `SELECT set_config('scanner.test_pass',$1,true)`, secondPass.String()); err != nil {
		t.Fatal(err)
	}
	_, err = late.Exec(ctx, `UPDATE scanner_devices SET label=label WHERE id=$1`, device.ID)
	if !errors.As(err, &pe) || pe.Code != "23514" {
		t.Fatalf("late device scope rewrite must be blocked: %v", err)
	}
	if err = late.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if disabled, err := scannerapp.DisablePass(ctx, e.srv.pgxPool, f.org, pass, nil, time.Now()); err != nil || !disabled {
		t.Fatalf("revoke remains available: %v %v", disabled, err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_freeze_roster WHERE round_id=$1 AND device_id=$2`, round, device.ID); n != 1 {
		t.Fatalf("revocation must not remove obligation: %d", n)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `UPDATE scanner_passes SET revoked_at=NULL WHERE id=$1`, pass)
	if !errors.As(err, &pe) || pe.Code != "23514" {
		t.Fatalf("re-enable must be blocked: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_record_freeze_ack_claim($1,$2)`, round, device.ID).Scan(&status); err != nil || status != "claim_unverified" {
			t.Fatalf("claim: %q %v", status, err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_freeze_ack_claims WHERE round_id=$1`, round); n != 1 {
		t.Fatalf("claim count %d", n)
	}
	if err = e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_record_freeze_ack_claim($1,$2)`, round, uuid.New()).Scan(&status); err != nil || status != "unavailable" {
		t.Fatalf("foreign device: %q %v", status, err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, f.session)
	if !errors.As(err, &pe) || pe.Code != "23514" {
		t.Fatalf("claim cannot enable mode: %v", err)
	}
}

func TestScannerFreezeStagingRestrictedRoleNeedsReadGrant(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "freeze-role")
	pass, _, raw := e.passDeviceFor(t, f.org, "Gate", f.session)
	device := freezeAuthenticatedDevice(t, e.srv.pgxPool, raw)
	pool := restrictedFencePool(t, e)
	ctx := t.Context()
	var frozen bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scanner_freeze_rounds WHERE org_id=$1 AND session_id=$2)`, f.org, f.session).Scan(&frozen)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "42501" {
		t.Fatalf("restricted role unexpectedly read freeze table: %v", err)
	}
	role := pgx.Identifier{pool.Config().ConnConfig.User}.Sanitize()
	e.exec(t, `GRANT SELECT ON ALL TABLES IN SCHEMA public TO `+role)
	e.exec(t, `REVOKE ALL ON scanner_freeze_rounds FROM `+role)
	_, err = scannerapp.CopyFreezeState(ctx, pool, device, f.session, time.Now())
	if !errors.As(err, &pe) || pe.Code != "42501" {
		t.Fatalf("function must require explicit execute: %v", err)
	}
	e.exec(t, `GRANT EXECUTE ON FUNCTION scanner_copy_freeze_state(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz) TO `+role)
	e.exec(t, `GRANT EXECUTE ON FUNCTION scanner_get_unverified_freeze(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz) TO `+role)
	e.exec(t, `GRANT EXECUTE ON FUNCTION scanner_freeze_guard_online_scan(uuid) TO `+role)
	e.exec(t, `GRANT EXECUTE ON FUNCTION scanner_freeze_scan_state(uuid) TO `+role)
	frozen, err = scannerapp.CopyFreezeState(ctx, pool, device, f.session, time.Now())
	if err != nil || frozen {
		t.Fatalf("SECURITY DEFINER scoped check: %v %v", frozen, err)
	}
	enrolled := enrolledFenceDevice(t, e, f.org, pass)
	status, err := scannerapp.FenceUnconfirmedIntent(ctx, pool, enrolled, uuid.New())
	if err != nil || status != scannerapp.IntentFenced {
		t.Fatalf("bounded staging functions must not disable fence: %q %v", status, err)
	}
	for _, function := range []string{
		`scanner_copy_freeze_state(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz)`,
		`scanner_get_unverified_freeze(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz)`,
		`scanner_freeze_guard_online_scan(uuid)`,
		`scanner_freeze_scan_state(uuid)`,
	} {
		fn := function
		t.Cleanup(func() {
			e.exec(t, `REVOKE EXECUTE ON FUNCTION `+fn+` FROM PUBLIC`)
			e.exec(t, `ALTER FUNCTION `+fn+` SECURITY DEFINER`)
			e.exec(t, `ALTER FUNCTION `+fn+` SET search_path=pg_catalog,public`)
			e.exec(t, `ALTER FUNCTION `+fn+` SET row_security=off`)
		})
		for _, mutation := range []struct{ apply, undo string }{
			{`GRANT EXECUTE ON FUNCTION ` + fn + ` TO PUBLIC`, `REVOKE EXECUTE ON FUNCTION ` + fn + ` FROM PUBLIC`},
			{`ALTER FUNCTION ` + fn + ` SET search_path=public,pg_catalog`, `ALTER FUNCTION ` + fn + ` SET search_path=pg_catalog,public`},
			{`ALTER FUNCTION ` + fn + ` SET row_security=on`, `ALTER FUNCTION ` + fn + ` SET row_security=off`},
			{`ALTER FUNCTION ` + fn + ` SECURITY INVOKER`, `ALTER FUNCTION ` + fn + ` SECURITY DEFINER`},
		} {
			e.exec(t, mutation.apply)
			status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, enrolled, uuid.New())
			if err != nil || status != scannerapp.IntentUnsupported {
				t.Fatalf("unsafe function configuration must disable fence: %q %v", status, err)
			}
			e.exec(t, mutation.undo)
		}
	}
	e.exec(t, `CREATE FUNCTION public.scanner_copy_freeze_state(uuid) RETURNS text LANGUAGE sql SECURITY DEFINER AS $$ SELECT 'untrusted'::text $$`)
	t.Cleanup(func() { e.exec(t, `DROP FUNCTION IF EXISTS public.scanner_copy_freeze_state(uuid)`) })
	e.exec(t, `REVOKE ALL ON FUNCTION public.scanner_copy_freeze_state(uuid) FROM PUBLIC`)
	e.exec(t, `GRANT EXECUTE ON FUNCTION public.scanner_copy_freeze_state(uuid) TO `+role)
	status, err = scannerapp.FenceUnconfirmedIntent(ctx, pool, enrolled, uuid.New())
	if err != nil || status != scannerapp.IntentUnsupported {
		t.Fatalf("untrusted overload must disable fence: %q %v", status, err)
	}
	_, err = pool.Exec(ctx, `UPDATE scanner_passes SET label=label WHERE id=$1`, *device.PassID)
	if !errors.As(err, &pe) || pe.Code != "42501" {
		t.Fatalf("scope function must not grant writes: %v", err)
	}
}

func TestScannerFreezeStagingLegacyPassCascade(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "freeze-legacy-cascade")
	pass, device, _ := e.passDeviceFor(t, f.org, "Gate", f.session)
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, device.ID)
	e.exec(t, `DELETE FROM scanner_passes WHERE id=$1`, pass)
	if n := e.count(t, `SELECT count(*) FROM scanner_pass_sessions WHERE pass_id=$1`, pass); n != 0 {
		t.Fatalf("pass sessions after cascade: %d", n)
	}
}

func TestScannerFreezeStagingRestrictedHTTP(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "freeze-restricted-http")
	_, _, raw := e.tierPass(t, f.org, f.session, nil, false)
	_, _, otherRaw := e.tierPass(t, f.org, f.session2, nil, false)
	otherOrg := e.fix(t, "freeze-other-org")
	_, _, foreignRaw := e.tierPass(t, otherOrg.org, otherOrg.session, nil, false)
	device := freezeAuthenticatedDevice(t, e.srv.pgxPool, raw)
	for i := 0; i < 2; i++ {
		e.sell(t, f.org, f.session, &f.tier, "P")
	}
	key := scannerapp.CursorKey([]byte(e.srv.cfg.JWTSecretStub))
	first, err := scannerapp.CopyPage(t.Context(), e.srv.pgxPool, key, device, f.session, "", 1, time.Now(), scannerapp.ScanSinks{})
	if err != nil || first.NextPageToken == nil {
		t.Fatalf("initial page: %v", err)
	}
	pool := restrictedFencePool(t, e.ma13Env)
	role := pgx.Identifier{pool.Config().ConnConfig.User}.Sanitize()
	e.exec(t, `GRANT SELECT ON ALL TABLES IN SCHEMA public TO `+role)
	e.exec(t, `REVOKE ALL ON scanner_freeze_rounds FROM `+role)
	e.exec(t, `GRANT EXECUTE ON FUNCTION scanner_copy_freeze_state(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz) TO `+role)
	e.exec(t, `GRANT EXECUTE ON FUNCTION scanner_get_unverified_freeze(uuid,uuid,uuid,uuid,uuid,text,timestamptz,timestamptz) TO `+role)
	restrictedServer := New(Options{Config: e.srv.cfg, Pool: pool, PgxPool: pool})
	defer restrictedServer.closeAnalytics(context.Background())
	router := restrictedServer.Router()
	freezePath := "/v1/scanner-app/sessions/" + f.session.String() + "/freeze-staging"
	unauth := httptest.NewRecorder()
	router.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, freezePath, nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated event: %d", unauth.Code)
	}
	before := httptest.NewRecorder()
	beforeReq := httptest.NewRequest(http.MethodGet, freezePath, nil)
	beforeReq.Header.Set("Authorization", "Bearer "+raw)
	router.ServeHTTP(before, beforeReq)
	if before.Code != http.StatusNotFound {
		t.Fatalf("event before staging: %d", before.Code)
	}
	for _, path := range []string{"/v1/scanner-app/sessions/" + f.session.String() + "/copy?page_token=" + *first.NextPageToken, "/v1/scanner-app/sessions/" + f.session.String() + "/changes?after=" + first.Cursor} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("restricted HTTP %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	round := uuid.New()
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM scanner_freeze_ack_claims WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_roster WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_rounds WHERE id=$1`, round)
	})
	var status string
	if err = e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/scanner-app/sessions/"+f.session.String()+"/changes?after="+first.Cursor, nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("restricted frozen HTTP: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, freezePath, nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("restricted freeze event: %d %s", w.Code, w.Body.String())
	}
	var event scannerapp.FreezeStagingEvent
	if err = json.Unmarshal(w.Body.Bytes(), &event); err != nil || event.RoundID != round || event.SessionID != f.session || event.AckEligible || event.State != "staged_unverified" {
		t.Fatalf("invalid freeze event: %+v %v", event, err)
	}
	for _, other := range []string{otherRaw, foreignRaw} {
		denied := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, freezePath, nil)
		request.Header.Set("Authorization", "Bearer "+other)
		router.ServeHTTP(denied, request)
		if denied.Code != http.StatusNotFound {
			t.Fatalf("out-of-scope event: %d %s", denied.Code, denied.Body.String())
		}
	}
	e.exec(t, `DELETE FROM scanner_freeze_roster WHERE round_id=$1 AND device_id=$2`, round, device.ID)
	missing := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, freezePath, nil)
	request.Header.Set("Authorization", "Bearer "+raw)
	router.ServeHTTP(missing, request)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("device outside roster: %d %s", missing.Code, missing.Body.String())
	}
	e.exec(t, `UPDATE scanner_devices SET access_token_hash=$2 WHERE id=$1`, device.ID, scannerapp.HashToken("rotated"))
	rotated := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, freezePath, nil)
	request.Header.Set("Authorization", "Bearer "+raw)
	router.ServeHTTP(rotated, request)
	if rotated.Code != http.StatusUnauthorized {
		t.Fatalf("rotated credential: %d", rotated.Code)
	}
}

func TestScannerFreezeStagingScopeRevokedConcurrently(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "freeze-revoke-scope")
	owner := e.user(t, "owner")
	e.member(t, owner, f.org, "org_admin")
	_, raw := e.organizerDevice(t, f.org, owner)
	device := freezeAuthenticatedDevice(t, e.srv.pgxPool, raw)
	round := uuid.New()
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM scanner_freeze_ack_claims WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_roster WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_rounds WHERE id=$1`, round)
	})
	var status string
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status); err != nil {
		t.Fatal(err)
	}
	tx, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(t.Context(), `UPDATE memberships SET status='revoked' WHERE org_id=$1 AND user_id=$2`, f.org, owner); err != nil {
		t.Fatal(err)
	}
	_, err = scannerapp.CopyFreezeState(t.Context(), e.srv.pgxPool, device, f.session, time.Now())
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("in-flight scope revocation must fail closed: %v", err)
	}
	if err = tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err = scannerapp.CopyFreezeState(t.Context(), e.srv.pgxPool, device, f.session, time.Now())
	if !errors.Is(err, scannerapp.ErrSessionNotFound) {
		t.Fatalf("revoked organizer must not see freeze: %v", err)
	}
}

func TestScannerFreezeStagingScanAndOfflineDrain(t *testing.T) {
	e := newMA13Env(t)
	f := e.fixture(t, "freeze-scans")
	_, device, token := e.passDeviceFor(t, f.org, "Gate", f.session)
	_, code := e.ticket(t, f.org, f.session, f.tier, "A")
	secondTicket, secondCode := e.ticket(t, f.org, f.session, f.tier, "B")
	online := ma13Entry(f.session, code)
	if result := e.one(t, token, online); result.Verdict != "admitted" {
		t.Fatalf("initial scan: %+v", result)
	}
	round := uuid.New()
	openScan, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil { t.Fatal(err) }
	defer openScan.Rollback(context.Background())
	if _, err = openScan.Exec(t.Context(), fenceTestInsertScan, f.org, device.ID, uuid.New()); err != nil { t.Fatal(err) }
	var busy string
	err = e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&busy)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" { t.Fatalf("in-flight online insert must block prepare: %v", err) }
	if err = openScan.Rollback(t.Context()); err != nil { t.Fatal(err) }
	preparing, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil { t.Fatal(err) }
	defer preparing.Rollback(context.Background())
	if err = preparing.QueryRow(t.Context(), `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&busy); err != nil { t.Fatal(err) }
	retryingFact := ma13Entry(f.session, "UNKNOWN-DURING-PREPARE").offline(time.Now(),"refused")
	if status, _, _, err := e.post(token, retryingFact); err != nil || status != http.StatusInternalServerError { t.Fatalf("offline during prepare must fail retryably: %d %v",status,err) }
	if err = preparing.Rollback(t.Context()); err != nil { t.Fatal(err) }
	if result := e.one(t, token, retryingFact); result.Replayed { t.Fatalf("first successful offline upload must be recorded once: %+v", result) }
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM scanner_freeze_ack_claims WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_roster WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_rounds WHERE id=$1`, round)
	})
	var staged string
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	_, err = e.srv.pgxPool.Exec(t.Context(), fenceTestInsertScan, f.org, device.ID, uuid.New())
	if !errors.As(err, &pe) || pe.Code != "23514" { t.Fatalf("direct online SQL must be blocked: %v", err) }
	late, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil { t.Fatal(err) }
	defer late.Rollback(context.Background())
	if _, err = late.Exec(t.Context(), `CREATE FUNCTION public.scanner_test_late_online() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.offline:=false; NEW.offline_verdict:=NULL; RETURN NEW; END $$`); err != nil { t.Fatal(err) }
	if _, err = late.Exec(t.Context(), `CREATE TRIGGER zz_scanner_test_late_online BEFORE INSERT ON scanner_scans FOR EACH ROW EXECUTE FUNCTION public.scanner_test_late_online()`); err != nil { t.Fatal(err) }
	_, err = late.Exec(t.Context(), `INSERT INTO scanner_scans (org_id,device_id,scan_id,kind,scanned_at,received_at,effective_at,clock_synced,time_suspect,offline,offline_verdict,verdict,marked,counts_as_entry) VALUES ($1,$2,$3,'check',now(),now(),now(),true,false,true,'refused','refused',false,false)`, f.org,device.ID,uuid.New())
	if !errors.As(err, &pe) || pe.Code != "23514" { t.Fatalf("late rewrite to online must be blocked: %v", err) }
	if err = late.Rollback(t.Context()); err != nil { t.Fatal(err) }
	for _, record := range []ma13Rec{online, ma13Entry(f.session, secondCode)} {
		status, _, _, err := e.post(token, record)
		if err != nil || status != http.StatusInternalServerError {
			t.Fatalf("online replay/new must be blocked: %d %v", status, err)
		}
	}
	for _, record := range []ma13Rec{
		{"scan_id":uuid.NewString(), "kind":"check", "session_ids":[]string{f.session.String()}, "code":secondCode, "scanned_at":time.Now().UTC().Format(time.RFC3339Nano)},
		{"scan_id":uuid.NewString(), "kind":"manual", "session_ids":[]string{f.session.String()}, "ticket_id":secondTicket.String(), "scanned_at":time.Now().UTC().Format(time.RFC3339Nano)},
		{"scan_id":uuid.NewString(), "kind":"undo", "session_ids":[]string{f.session.String()}, "target_scan_id":online["scan_id"], "scanned_at":time.Now().UTC().Format(time.RFC3339Nano)},
		{"scan_id":uuid.NewString(), "kind":"override", "session_ids":[]string{f.session.String()}, "target_scan_id":online["scan_id"], "decision":"admit", "scanned_at":time.Now().UTC().Format(time.RFC3339Nano)},
	} {
		status, _, _, err := e.post(token, record)
		if err != nil || status != http.StatusInternalServerError { t.Fatalf("online %s must be blocked: %d %v",record["kind"],status,err) }
	}
	spoof := ma13Rec{}
	for k, v := range online {
		spoof[k] = v
	}
	spoof["offline"] = map[string]any{"verdict": "admitted"}
	if status, _, _, err := e.post(token, spoof); err != nil || status != http.StatusInternalServerError {
		t.Fatalf("online replay with offline claim must be blocked: %d %v", status, err)
	}
	fact := ma13Entry(f.session, secondCode).offline(time.Now(), "admitted")
	if result := e.one(t, token, fact); result.Verdict != "admitted" {
		t.Fatalf("offline fact must drain: %+v", result)
	}
	if result := e.one(t, token, fact); !result.Replayed {
		t.Fatalf("offline retry must replay: %+v", result)
	}
	first := ma13Entry(f.session, "UNKNOWN").offline(time.Now(), "refused")
	second := ma13Entry(f.session, "UNKNOWN2")
	status, _, _, err := e.post(token, first, second)
	if err != nil || status != http.StatusInternalServerError {
		t.Fatalf("mixed batch: %d %v", status, err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE device_id=$1 AND scan_id=$2`, device.ID, uuid.MustParse(first["scan_id"].(string))); n != 1 {
		t.Fatalf("earlier offline fact not committed: %d", n)
	}
	if result := e.one(t, token, first); !result.Replayed {
		t.Fatalf("offline retry must retain id: %+v", result)
	}
	third := ma13Entry(f.session, "UNKNOWN3")
	fourth := ma13Entry(f.session, "UNKNOWN4").offline(time.Now(), "refused")
	status, _, _, err = e.post(token, third, fourth)
	if err != nil || status != http.StatusInternalServerError {
		t.Fatalf("online-first batch: %d %v", status, err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE device_id=$1 AND scan_id=$2`, device.ID, uuid.MustParse(fourth["scan_id"].(string))); n != 0 {
		t.Fatalf("later offline fact unexpectedly committed: %d", n)
	}
}

func TestScannerFreezeStagingRechecksCredentialAndOrganization(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "freeze-current-auth")
	_, _, raw := e.tierPass(t, f.org, f.session, nil, false)
	d := freezeAuthenticatedDevice(t, e.srv.pgxPool, raw)
	ctx := t.Context()
	conn, err := e.srv.pgxPool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err = conn.Exec(ctx, `SET TIME ZONE 'Europe/Paris'`); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(context.Background(), `RESET TIME ZONE`)
	if frozen, err := scannerapp.CopyFreezeState(ctx, conn, d, f.session, time.Now()); err != nil || frozen {
		t.Fatalf("current credential: %v %v", frozen, err)
	}
	var expires time.Time
	if err = conn.QueryRow(ctx, `SELECT access_expires_at FROM scanner_devices WHERE id=$1`, d.ID).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if _, err = scannerapp.CopyFreezeState(ctx, conn, d, f.session, expires); !errors.Is(err, scannerapp.ErrSessionNotFound) {
		t.Fatalf("expired credential: %v", err)
	}
	e.exec(t, `UPDATE organizations SET deleted_at=now() WHERE id=$1`, f.org)
	if _, err = scannerapp.CopyFreezeState(ctx, conn, d, f.session, time.Now()); !errors.Is(err, scannerapp.ErrSessionNotFound) {
		t.Fatalf("archived organization: %v", err)
	}
	e.exec(t, `UPDATE organizations SET deleted_at=NULL WHERE id=$1`, f.org)
	dst := time.Date(2027, time.March, 28, 1, 30, 0, 0, time.UTC)
	e.exec(t, `UPDATE scanner_passes SET valid_until=$2 WHERE id=$1`, *d.PassID, dst.Add(time.Hour))
	e.exec(t, `UPDATE scanner_devices SET access_expires_at=$2 WHERE id=$1`, d.ID, dst.Add(30*time.Minute))
	if frozen, err := scannerapp.CopyFreezeState(ctx, conn, d, f.session, dst); err != nil || frozen {
		t.Fatalf("DST transition: %v %v", frozen, err)
	}
	e.exec(t, `UPDATE scanner_devices SET access_token_hash=$2 WHERE id=$1`, d.ID, scannerapp.HashToken("replacement"))
	if _, err = scannerapp.CopyFreezeState(ctx, conn, d, f.session, dst); !errors.Is(err, scannerapp.ErrSessionNotFound) {
		t.Fatalf("rotated credential: %v", err)
	}
}

func TestScannerFreezeStagingBlocksLaterPagesAndChanges(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "freeze-pages")
	owner := e.user(t, "owner")
	e.member(t, owner, f.org, "org_admin")
	_, token := e.organizerDevice(t, f.org, owner)
	_, _, otherToken := e.tierPass(t, f.org, f.session2, nil, false)
	for i := 0; i < 2; i++ {
		e.sell(t, f.org, f.session, &f.tier, "P")
	}
	first, _ := e.copyPage(t, token, f.session, "limit=1")
	if first.NextPageToken == nil {
		t.Fatal("expected later page")
	}
	var status string
	round := uuid.New()
	t.Cleanup(func() {
		e.exec(t, `DELETE FROM scanner_freeze_ack_claims WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_roster WHERE round_id=$1`, round)
		e.exec(t, `DELETE FROM scanner_freeze_rounds WHERE id=$1`, round)
	})
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_prepare_freeze_staging($1,$2,$3,true)`, round, f.org, f.session).Scan(&status); err != nil || status != "staged_unverified" {
		t.Fatalf("stage: %q %v", status, err)
	}
	e.want(t, http.StatusServiceUnavailable, "scanner_app.copy_unavailable", http.MethodGet, copyPath(f.session, "page_token="+*first.NextPageToken), token, "")
	e.want(t, http.StatusServiceUnavailable, "scanner_app.copy_unavailable", http.MethodGet, changesPath(f.session, "after="+first.Cursor), token, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, copyPath(f.session, ""), otherToken, "")
	e.want(t, http.StatusNotFound, "scanner_app.session_not_found", http.MethodGet, changesPath(f.session, "after="+first.Cursor), otherToken, "")
}
