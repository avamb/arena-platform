//go:build integration

package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func exitV1(t *testing.T, e *ma13Env, token string, rec ma13Rec) ma13Result {
	t.Helper()
	body, err := json.Marshal(map[string]any{"scans": []ma13Rec{rec}})
	if err != nil {
		t.Fatal(err)
	}
	status, _, out, err := e.raw(http.MethodPost, "/v1/scanner-app/scans-exit-v1", token, "", "", string(body))
	if err != nil || status != http.StatusOK {
		t.Fatalf("versioned exit: status=%d err=%v", status, err)
	}
	var response struct {
		Results []ma13Result `json:"results"`
	}
	ma11Decode(t, out, &response)
	if len(response.Results) != 1 {
		t.Fatalf("exit results: %d", len(response.Results))
	}
	return response.Results[0]
}

func TestScannerAppOfflineExitFactAndReplay(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	pass, _, tokA := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, tokB := e.moreDevice(t, a.org, pass, "Gate B")
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1`, a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Exit test")
	now := time.Now().UTC()
	exit := ma13Entry(a.session, code).offline(now.Add(-time.Minute), "admitted")
	exit["kind"] = "exit"
	got := exitV1(t, e, tokB, exit)
	if got.Verdict != "refused" || got.reason() != "not_inside" || !got.Marked || got.Conflict || !got.DecisionMismatch {
		t.Fatalf("offline fact result: %+v", got)
	}
	entry := ma13Entry(a.session, code).offline(now.Add(-2*time.Minute), "admitted")
	if r := e.one(t, tokA, entry); r.Verdict != "admitted" || !r.Marked {
		t.Fatalf("earlier entry: %+v", r)
	}
	var inside bool
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT inside FROM scanner_ticket_states WHERE ticket_id = $1`, ticket).Scan(&inside); err != nil {
		t.Fatal(err)
	}
	if inside {
		t.Fatal("earlier entry followed by exit must leave ticket outside")
	}
	again := exitV1(t, e, tokB, exit)
	if !again.Replayed || again.Verdict != got.Verdict || !again.Marked || !again.DecisionMismatch {
		t.Fatalf("replay: %+v", again)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id = $1 AND kind = 'exit'`, ticket); n != 1 {
		t.Fatalf("exit count: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id JOIN scanner_copy_journal j ON j.xid=r.journal_xid AND j.id=r.journal_id JOIN sessions se ON se.id=j.session_id WHERE s.ticket_id=$1 AND j.ticket_id=$1 AND j.session_id=$2 AND r.session_revision=se.scanner_exit_revision`, ticket, a.session); n != 1 {
		t.Fatalf("receipt count: %d", n)
	}
}

func TestScannerAppOfflineExitRevisionRejectsABAAndTampering(t *testing.T) {
	e := newMA13Env(t)
	_, insertErr := e.srv.pgxPool.Exec(t.Context(), `INSERT INTO sessions (scanner_exit_revision) VALUES (9)`)
	var pgErr *pgconn.PgError
	if !errors.As(insertErr, &pgErr) || pgErr.Code != "P0001" {
		t.Fatalf("initial revision guard: %v", insertErr)
	}
	a := e.fixture(t, "A")
	read := func() int64 {
		var revision int64
		if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_exit_revision FROM sessions WHERE id=$1`, a.session).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	if got := read(); got != 0 {
		t.Fatalf("initial revision %d", got)
	}
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	if got := read(); got != 1 {
		t.Fatalf("enabled revision %d", got)
	}
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	if got := read(); got != 1 {
		t.Fatalf("no-op revision %d", got)
	}
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=false WHERE id=$1`, a.session)
	if got := read(); got != 2 {
		t.Fatalf("ABA revision %d", got)
	}
	if _, err := e.srv.pgxPool.Exec(t.Context(), `UPDATE sessions SET scanner_exit_revision=0 WHERE id=$1`, a.session); err == nil {
		t.Fatal("direct revision update was accepted")
	}
}

func TestScannerAppOfflineExitRevisionLockBlocksConcurrentUpdate(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	ctx := t.Context()
	first, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(context.Background())
	var before int64
	if err := first.QueryRow(ctx, `SELECT scanner_exit_revision FROM sessions WHERE id=$1 FOR SHARE`, a.session).Scan(&before); err != nil {
		t.Fatal(err)
	}
	second, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Rollback(context.Background())
	if _, err := second.Exec(ctx, `SET LOCAL lock_timeout='150ms'`); err != nil {
		t.Fatal(err)
	}
	_, err = second.Exec(ctx, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("concurrent update err=%v", err)
	}
	if err := second.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	var after int64
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT scanner_exit_revision FROM sessions WHERE id=$1`, a.session).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("revision before=%d after=%d", before, after)
	}
}

func TestScannerAppOfflineExitRefusalDoesNotChangeState(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1`, a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Exit test")
	if r := e.one(t, token, ma13Entry(a.session, code)); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	exit := ma13Entry(a.session, code).offline(time.Now().UTC(), "refused")
	exit["kind"] = "exit"
	got := exitV1(t, e, token, exit)
	if got.Verdict != "admitted" || got.Marked || !got.DecisionMismatch {
		t.Fatalf("offline refusal: %+v", got)
	}
	if r := exitV1(t, e, token, exit); !r.Replayed || r.Marked || !r.DecisionMismatch {
		t.Fatalf("replay: %+v", r)
	}
	var inside bool
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT inside FROM scanner_ticket_states WHERE ticket_id = $1`, ticket).Scan(&inside); err != nil {
		t.Fatal(err)
	}
	if !inside {
		t.Fatal("refused exit changed the state")
	}
}

func TestScannerAppOfflineExitV1RejectsWrongBatchAndCrossKindReplay(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, code := e.ticket(t, a.org, a.session, a.tier, "Replay test")
	entry := ma13Entry(a.session, code)
	if r := e.one(t, token, entry); r.Verdict != "admitted" {
		t.Fatalf("entry: %+v", r)
	}
	cross := ma13Rec{}
	for key, value := range entry {
		cross[key] = value
	}
	cross["kind"] = "exit"
	cross["offline"] = map[string]any{"verdict": "admitted"}
	body, err := json.Marshal(map[string]any{"scans": []ma13Rec{cross}})
	if err != nil {
		t.Fatal(err)
	}
	status, _, _, err := e.raw(http.MethodPost, "/v1/scanner-app/scans-exit-v1", token, "", "", string(body))
	if err != nil || status != http.StatusConflict {
		t.Fatalf("cross-kind status %d, err %v", status, err)
	}
	online := ma13Entry(a.session, code)
	online["kind"] = "exit"
	body, _ = json.Marshal(map[string]any{"scans": []ma13Rec{online}})
	status, _, _, err = e.raw(http.MethodPost, "/v1/scanner-app/scans-exit-v1", token, "", "", string(body))
	if err != nil || status != http.StatusBadRequest {
		t.Fatalf("online status %d, err %v", status, err)
	}
	mixed := ma13Entry(a.session, code).offline(time.Now().UTC(), "admitted")
	body, _ = json.Marshal(map[string]any{"scans": []ma13Rec{cross, mixed}})
	status, _, _, err = e.raw(http.MethodPost, "/v1/scanner-app/scans-exit-v1", token, "", "", string(body))
	if err != nil || status != http.StatusBadRequest {
		t.Fatalf("mixed status %d, err %v", status, err)
	}
}

func TestScannerAppOfflineExitV1KeepsOrganizationScope(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	b := e.fixture(t, "B")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, foreignCode := e.ticket(t, b.org, b.session, b.tier, "Foreign")
	rec := ma13Entry(a.session, foreignCode).offline(time.Now().UTC(), "admitted")
	rec["kind"] = "exit"
	got := exitV1(t, e, token, rec)
	if got.Verdict != "refused" || got.reason() != "not_found" || got.Ticket != nil || got.Marked || !got.DecisionMismatch {
		t.Fatalf("scope: %+v", got)
	}
}

func TestScannerAppOfflineExitReceiptBlocksRollback(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1`, a.session)
	_, code := e.ticket(t, a.org, a.session, a.tier, "Rollback protection")
	rec := ma13Entry(a.session, code).offline(time.Now().UTC(), "admitted")
	rec["kind"] = "exit"
	if r := exitV1(t, e, token, rec); !r.Marked {
		t.Fatalf("fact: %+v", r)
	}
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	ctx := context.Background()
	if err := goose.DownContext(ctx, db, migrations.Dir); err == nil {
		t.Fatal("rollback removed a still-needed receipt")
	}
	version, err := goose.GetDBVersionContext(ctx, db)
	if err != nil || version != 237 {
		t.Fatalf("schema version=%d err=%v", version, err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts`); n != 1 {
		t.Fatalf("receipts: %d", n)
	}
}

func TestScannerAppOfflineExitRollbackWaitsForUncommittedReceipt(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	_, code := e.ticket(t, a.org, a.session, a.tier, "Rollback race")
	entry := ma13Entry(a.session, code)
	if r := e.one(t, token, entry); !r.Marked {
		t.Fatalf("entry: %+v", r)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	writer, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.Background())
	if _, err := writer.Exec(ctx, `INSERT INTO scanner_exit_receipts (scan_record_id, journal_xid, journal_id, session_revision) SELECT id, pg_current_xact_id(), 1, 0 FROM scanner_scans WHERE scan_id=$1`, entry["scan_id"]); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	result := make(chan error, 1)
	go func() { result <- goose.DownContext(ctx, db, migrations.Dir) }()
	for {
		var waiting bool
		err := e.srv.pgxPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation='scanner_exit_receipts'::regclass AND mode='AccessExclusiveLock' AND NOT granted)`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("rollback did not wait for receipt: %v", err)
		case <-ctx.Done():
			t.Fatal("rollback never reached the receipt lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil {
		t.Fatal("rollback removed a committed receipt")
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts`); n != 1 {
		t.Fatalf("receipts: %d", n)
	}
}

func TestScannerAppOfflineExitReceiptFailureRollsBackFact(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1`, a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Rollback test")
	e.exec(t, `ALTER TABLE scanner_exit_receipts ADD CONSTRAINT test_exit_receipt_failure CHECK (false) NOT VALID`)
	t.Cleanup(func() { e.exec(t, `ALTER TABLE scanner_exit_receipts DROP CONSTRAINT test_exit_receipt_failure`) })
	rec := ma13Entry(a.session, code).offline(time.Now().UTC(), "admitted")
	rec["kind"] = "exit"
	body, err := json.Marshal(map[string]any{"scans": []ma13Rec{rec}})
	if err != nil {
		t.Fatal(err)
	}
	status, _, _, err := e.raw(http.MethodPost, "/v1/scanner-app/scans-exit-v1", token, "", "", string(body))
	if err != nil || status != http.StatusInternalServerError {
		t.Fatalf("status=%d err=%v", status, err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1`, ticket); n != 0 {
		t.Fatalf("rolled back scans: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts`); n != 0 {
		t.Fatalf("rolled back receipts: %d", n)
	}
}

func TestScannerAppOfflineExitReceiptSurvivesJournalCleanup(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	_, _, token := e.passDeviceFor(t, a.org, "Gate A", a.session)
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1`, a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Retention")
	rec := ma13Entry(a.session, code).offline(time.Now().UTC(), "admitted")
	rec["kind"] = "exit"
	first := exitV1(t, e, token, rec)
	if !first.Marked {
		t.Fatalf("record: %+v", first)
	}
	var journalID int64
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT r.journal_id FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id WHERE s.ticket_id=$1`, ticket).Scan(&journalID); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `DELETE FROM scanner_copy_journal WHERE id=$1`, journalID)
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id WHERE s.ticket_id=$1 AND r.journal_id=$2`, ticket, journalID); n != 1 {
		t.Fatalf("receipt lost after journal cleanup: %d", n)
	}
	replay := exitV1(t, e, token, rec)
	if !replay.Replayed || replay.Verdict != first.Verdict || !replay.Marked || replay.DecisionMismatch != first.DecisionMismatch {
		t.Fatalf("replay changed: %+v", replay)
	}
}

func TestScannerAppIdentityCannotChangeInBeforeTriggers(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "identity trigger")
	pass, device, token := e.passDeviceFor(t, a.org, "Gate", a.session)
	_, code := e.ticket(t, a.org, a.session, a.tier, "Identity")
	rec := ma13Entry(a.session, code)
	if r := e.one(t, token, rec); !r.Marked {
		t.Fatalf("entry: %+v", r)
	}
	checkUpdate := func(table, update, mutation string, arg any) {
		t.Helper()
		tx, err := e.srv.pgxPool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		if _, err := tx.Exec(t.Context(), `CREATE FUNCTION scanner_test_mutate_identity() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+mutation+`; RETURN NEW; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), `CREATE TRIGGER scanner_test_mutate_identity BEFORE UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION scanner_test_mutate_identity()`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(t.Context(), update, arg)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("identity mutation on %s: %v", table, err)
		}
	}
	checkUpdate("scanner_devices", `UPDATE scanner_devices SET label=label WHERE id=$1`, `NEW.id := gen_random_uuid()`, device.ID)
	checkUpdate("scanner_scans", `UPDATE scanner_scans SET gate=gate WHERE scan_id=$1`, `NEW.scan_id := gen_random_uuid()`, rec["scan_id"])
	b := e.fixture(t, "identity foreign")
	_, foreignDevice, _ := e.passDeviceFor(t, b.org, "Foreign", b.session)
	insertTx, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer insertTx.Rollback(context.Background())
	if _, err := insertTx.Exec(t.Context(), `SELECT set_config('scanner_test.target',$1,true)`, foreignDevice.ID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := insertTx.Exec(t.Context(), `CREATE FUNCTION scanner_test_mutate_scan_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.device_id := current_setting('scanner_test.target')::uuid; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := insertTx.Exec(t.Context(), `CREATE TRIGGER z_scanner_test_mutate_scan_insert BEFORE INSERT ON scanner_scans FOR EACH ROW EXECUTE FUNCTION scanner_test_mutate_scan_insert()`); err != nil {
		t.Fatal(err)
	}
	_, err = insertTx.Exec(t.Context(), `INSERT INTO scanner_scans(id,org_id,device_id,scan_id,kind,scanned_at,received_at,effective_at,clock_synced,time_suspect,offline,verdict,marked,counts_as_entry,gate,controller_name) VALUES ($1,$2,$3,$4,'entry',now(),now(),now(),true,false,false,'refused',false,false,'','')`, uuid.New(), a.org, device.ID, uuid.New())
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("final inserted scan identity: %v", err)
	}
	if err := insertTx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, device.ID)
	e.exec(t, `UPDATE scanner_scans SET conflict=true WHERE device_id=$1`, device.ID)
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE device_id=$1 AND conflict AND code IS NULL AND gate='' AND controller_name=''`, device.ID); n != 1 {
		t.Fatalf("orphan conflict update or scrub failed: %d", n)
	}
	previousHistory := e.count(t, `SELECT count(*) FROM scanner_device_grant_history WHERE device_id=$1`, device.ID)
	tx, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `SELECT set_config('scanner_test.target',$1,true)`, device.ID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `CREATE FUNCTION scanner_test_mutate_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.id := current_setting('scanner_test.target')::uuid; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `CREATE TRIGGER z_scanner_test_mutate_insert BEFORE INSERT ON scanner_devices FOR EACH ROW EXECUTE FUNCTION scanner_test_mutate_insert()`); err != nil {
		t.Fatal(err)
	}
	attemptID := uuid.New()
	_, err = tx.Exec(t.Context(), `INSERT INTO scanner_devices(id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, attemptID, a.org, pass, strings.Repeat("e", 64))
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "scanner_device_identities_pkey" {
		t.Fatalf("final inserted device identity: %v", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_devices WHERE id IN ($1,$2)`, device.ID, attemptID); n != 0 {
		t.Fatalf("device insert was not rolled back: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_device_grant_history WHERE device_id=$1`, device.ID); n != previousHistory {
		t.Fatalf("history changed after failed insert: %d", n)
	}
}

func TestScannerAppRefoldsOrphanAfterEarlierOfflineEntry(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "orphan refold")
	pass, oldDevice, oldToken := e.passDeviceFor(t, a.org, "Old", a.session)
	_, newToken := e.moreDevice(t, a.org, pass, "New")
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Refold")
	now := time.Now().UTC()
	late := ma13Entry(a.session, code).offline(now.Add(-time.Minute), "admitted")
	if r := e.one(t, oldToken, late); !r.Marked {
		t.Fatalf("late entry: %+v", r)
	}
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, oldDevice.ID)
	earlyAt := now.Add(-3 * time.Minute)
	early := ma13Entry(a.session, code).offline(earlyAt, "admitted")
	if r := e.one(t, newToken, early); !r.Marked {
		t.Fatalf("early entry: %+v", r)
	}
	if at := e.usedAt(t, ticket); at == nil || at.Sub(earlyAt).Abs() > time.Second {
		t.Fatalf("used_at after refold: %v", at)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1 AND device_id=$2 AND conflict AND code IS NULL AND gate='' AND controller_name=''`, ticket, oldDevice.ID); n != 1 {
		t.Fatalf("orphan conflict/scrub: %d", n)
	}
}

func TestScannerAppGrantHistorySurvivesRevocation(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "grant history")
	pass, device, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	if n := e.count(t, `SELECT count(*) FROM scanner_device_grant_history WHERE org_id=$1 AND device_id=$2 AND pass_id=$3`, a.org, device.ID, pass); n != 1 {
		t.Fatalf("device grant history: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_pass_session_history WHERE pass_id=$1 AND session_id=$2`, pass, a.session); n != 1 {
		t.Fatalf("pass scope history: %d", n)
	}
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, device.ID)
	e.exec(t, `DELETE FROM scanner_pass_sessions WHERE pass_id=$1 AND session_id=$2`, pass, a.session)
	if n := e.count(t, `SELECT count(*) FROM scanner_device_grant_history WHERE org_id=$1 AND device_id=$2 AND pass_id=$3`, a.org, device.ID, pass); n != 1 {
		t.Fatalf("device grant history lost: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_pass_session_history WHERE pass_id=$1 AND session_id=$2`, pass, a.session); n != 1 {
		t.Fatalf("pass scope history lost: %d", n)
	}
	_, err := e.srv.pgxPool.Exec(t.Context(), `DELETE FROM scanner_pass_session_history WHERE pass_id=$1 AND session_id=$2`, pass, a.session)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("history deletion: %v", err)
	}
}

func TestScannerAppGrantHistoryKeepsOrganizationOnPassIDReuse(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "grant reuse A")
	b := e.fixture(t, "grant reuse B")
	pass, device, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	e.exec(t, `DELETE FROM scanner_passes WHERE id=$1`, pass)
	e.exec(t, `INSERT INTO scanner_passes(id,org_id,label,kind,max_devices) VALUES ($1,$2,'Reused','demo',1)`, pass, b.org)
	e.exec(t, `INSERT INTO scanner_pass_sessions(pass_id,session_id,all_tiers) VALUES ($1,$2,true)`, pass, b.session)
	newDevice := uuid.New()
	hash := strings.Repeat(strings.ReplaceAll(uuid.NewString(), "-", ""), 2)
	e.exec(t, `INSERT INTO scanner_devices(id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, newDevice, b.org, pass, hash)
	if n := e.count(t, `SELECT count(*) FROM scanner_device_grant_history d JOIN scanner_pass_session_history s ON s.org_id=d.org_id AND s.pass_id=d.pass_id WHERE d.device_id=$1 AND s.session_id=$2`, device.ID, b.session); n != 0 {
		t.Fatalf("old device joined foreign scope: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_device_grant_history d JOIN scanner_pass_session_history s ON s.org_id=d.org_id AND s.pass_id=d.pass_id WHERE d.device_id=$1 AND s.session_id=$2`, newDevice, b.session); n != 1 {
		t.Fatalf("new device scope missing: %d", n)
	}
}

func TestScannerAppConcurrentGrantEdgesRecorded(t *testing.T) {
	for _, deviceFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("device_first_%v", deviceFirst), func(t *testing.T) {
			testConcurrentGrantEdges(t, deviceFirst)
		})
	}
}

func testConcurrentGrantEdges(t *testing.T, deviceFirst bool) {
	t.Helper()
	e := newMA13Env(t)
	a := e.fixture(t, "grant concurrency")
	pass, _, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	ctx := t.Context()
	deviceTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deviceTx.Rollback(context.Background())
	scopeTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer scopeTx.Rollback(context.Background())
	deviceID := uuid.New()
	tokenHash := strings.Repeat(strings.ReplaceAll(uuid.NewString(), "-", ""), 2)
	if _, err := deviceTx.Exec(ctx, `INSERT INTO scanner_devices(id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, deviceID, a.org, pass, tokenHash); err != nil {
		t.Fatal(err)
	}
	if _, err := scopeTx.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id,all_tiers) VALUES ($1,$2,true)`, pass, a.session2); err != nil {
		t.Fatal(err)
	}
	if deviceFirst {
		if err := deviceTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := scopeTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := scopeTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := deviceTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_device_grant_history d JOIN scanner_pass_session_history s ON s.org_id=d.org_id AND s.pass_id=d.pass_id WHERE d.device_id=$1 AND s.session_id=$2`, deviceID, a.session2); n != 1 {
		t.Fatalf("concurrent grant edges: %d", n)
	}
}

// Run only on a dedicated database at migration 0239. Earlier writers must
// make the migration fail immediately without leaving partial schema.
func TestScannerAppGrantHistoryMigrationLockCycle(t *testing.T) {
	e := newMA13Env(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var version int64
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT max(version_id) FROM schema_migrations WHERE is_applied`).Scan(&version); err != nil || version != 239 {
		t.Fatalf("dedicated database must be at 0239: version=%d err=%v", version, err)
	}
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	for _, table := range []string{"organizations", "sessions", "scanner_devices", "scanner_passes", "scanner_pass_sessions"} {
		t.Run(table, func(t *testing.T) {
			tx, err := e.srv.pgxPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, `LOCK TABLE `+table+` IN ROW EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			migrationErr := goose.UpContext(ctx, db, migrations.Dir)
			var pgErr *pgconn.PgError
			if !errors.As(migrationErr, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("expected fail-fast lock refusal: %v", migrationErr)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := e.srv.pgxPool.QueryRow(ctx, `SELECT max(version_id) FROM schema_migrations WHERE is_applied`).Scan(&version); err != nil {
				t.Fatal(err)
			}
			var historyExists bool
			if err := e.srv.pgxPool.QueryRow(ctx, `SELECT to_regclass('scanner_device_grant_history') IS NOT NULL`).Scan(&historyExists); err != nil {
				t.Fatal(err)
			}
			if version != 239 || historyExists {
				t.Fatalf("failed migration left partial state: version=%d table=%v", version, historyExists)
			}
		})
	}
}

func TestScannerAppGrantHistoryMigrationParentRowLock(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "migration parent lock")
	e.passDeviceFor(t, a.org, "Gate", a.session)
	ctx := t.Context()
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	for _, target := range []struct {
		table string
		id    uuid.UUID
	}{{"organizations", a.org}, {"sessions", a.session}} {
		t.Run(target.table, func(t *testing.T) {
			tx, err := e.srv.pgxPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, `SELECT 1 FROM `+target.table+` WHERE id=$1 FOR UPDATE`, target.id); err != nil {
				t.Fatal(err)
			}
			err = goose.UpContext(ctx, db, migrations.Dir)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("expected fail-fast parent lock: %v", err)
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			var version int64
			if err := e.srv.pgxPool.QueryRow(ctx, `SELECT max(version_id) FROM schema_migrations WHERE is_applied`).Scan(&version); err != nil || version != 239 {
				t.Fatalf("partial migration: version=%d err=%v", version, err)
			}
		})
	}
}

func TestScannerAppGrantHistoryMigrationLocksBeforeWriter(t *testing.T) {
	e := newMA13Env(t)
	ctx := t.Context()
	migrationTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer migrationTx.Rollback(context.Background())
	for _, table := range []string{"organizations", "sessions", "scanner_devices", "scanner_passes", "scanner_pass_sessions"} {
		if _, err := migrationTx.Exec(ctx, `LOCK TABLE `+table+` IN SHARE ROW EXCLUSIVE MODE NOWAIT`); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"organizations", "sessions", "scanner_devices", "scanner_passes", "scanner_pass_sessions"} {
		t.Run(table, func(t *testing.T) {
			writer, err := e.srv.pgxPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback(context.Background())
			_, err = writer.Exec(ctx, `LOCK TABLE `+table+` IN ROW EXCLUSIVE MODE NOWAIT`)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("writer was not blocked: %v", err)
			}
		})
	}
	if err := migrationTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	writer, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.Background())
	if _, err := writer.Exec(ctx, `LOCK TABLE organizations, sessions, scanner_devices, scanner_passes, scanner_pass_sessions IN ROW EXCLUSIVE MODE NOWAIT`); err != nil {
		t.Fatal(err)
	}
}

func TestScannerAppGrantScopeRetriesAfterPassOwnerChange(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "grant owner A")
	b := e.fixture(t, "grant owner B")
	pass, device, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, device.ID)
	e.exec(t, `DELETE FROM scanner_pairing_codes WHERE pass_id=$1`, pass)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	ownerTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ownerTx.Rollback(context.Background())
	if _, err := ownerTx.Exec(ctx, `UPDATE scanner_passes SET org_id=$2 WHERE id=$1`, pass, b.org); err != nil {
		t.Fatal(err)
	}
	// The history trigger uses NOWAIT so the caller must retry the entire
	// transaction after the competing owner update commits.
	scopeTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = scopeTx.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id,all_tiers) VALUES ($1,$2,true)`, pass, b.session2)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		_ = scopeTx.Rollback(context.Background())
		t.Fatalf("scope should fail fast with 55P03: %v", err)
	}
	if err := scopeTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ownerTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.pgxPool.Exec(ctx, `INSERT INTO scanner_pass_sessions(pass_id,session_id,all_tiers) VALUES ($1,$2,true)`, pass, b.session2); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_pass_session_history WHERE org_id=$1 AND pass_id=$2 AND session_id=$3`, b.org, pass, b.session2); n != 1 {
		t.Fatalf("scope recorded for wrong owner: %d", n)
	}
}

func TestScannerAppGrantUpdateFailsFastOnOrganizationLock(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "grant org lock")
	first := e.user(t, "grant owner first")
	second := e.user(t, "grant owner second")
	e.member(t, first, a.org, "org_admin")
	e.member(t, second, a.org, "org_admin")
	device, _ := e.organizerDevice(t, a.org, first)
	ctx := t.Context()
	orgTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer orgTx.Rollback(context.Background())
	if _, err := orgTx.Exec(ctx, `SELECT 1 FROM organizations WHERE id=$1 FOR UPDATE`, a.org); err != nil {
		t.Fatal(err)
	}
	deviceTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer deviceTx.Rollback(context.Background())
	_, err = deviceTx.Exec(ctx, `UPDATE scanner_devices SET user_id=$2 WHERE id=$1`, device.ID, second)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("device update did not fail fast: %v", err)
	}
	if err := deviceTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := orgTx.Exec(ctx, `UPDATE scanner_devices SET label=label WHERE id=$1`, device.ID); err != nil {
		t.Fatal(err)
	}
	if err := orgTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE scanner_devices SET user_id=$2 WHERE id=$1`, device.ID, second)
}

func TestScannerAppGrantScopeFailsFastOnPassLock(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "grant lock")
	pass, _, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	ctx := t.Context()
	passTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer passTx.Rollback(context.Background())
	if _, err := passTx.Exec(ctx, `SELECT 1 FROM scanner_passes WHERE id=$1 FOR UPDATE`, pass); err != nil {
		t.Fatal(err)
	}
	scopeTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer scopeTx.Rollback(context.Background())
	_, err = scopeTx.Exec(ctx, `UPDATE scanner_pass_sessions SET session_id=$2 WHERE pass_id=$1 AND session_id=$3`, pass, a.session2, a.session)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("scope did not fail fast: %v", err)
	}
	if err := scopeTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := passTx.Exec(ctx, `DELETE FROM scanner_pass_sessions WHERE pass_id=$1 AND session_id=$2`, pass, a.session); err != nil {
		t.Fatal(err)
	}
	if err := passTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE scanner_pass_sessions SET session_id=$2 WHERE pass_id=$1 AND session_id=$3`, pass, a.session2, a.session)
	if n := e.count(t, `SELECT count(*) FROM scanner_pass_session_history WHERE org_id=$1 AND pass_id=$2 AND session_id=$3`, a.org, pass, a.session2); n != 1 {
		t.Fatalf("retry history: %d", n)
	}
}

func TestScannerAppGrantScopeLocksBeforePassWriter(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "grant inverse lock")
	pass, _, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	ctx := t.Context()
	scopeTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer scopeTx.Rollback(context.Background())
	if _, err := scopeTx.Exec(ctx, `UPDATE scanner_pass_sessions SET session_id=$2 WHERE pass_id=$1 AND session_id=$3`, pass, a.session2, a.session); err != nil {
		t.Fatal(err)
	}
	passTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer passTx.Rollback(context.Background())
	_, err = passTx.Exec(ctx, `SELECT 1 FROM scanner_passes WHERE id=$1 FOR UPDATE NOWAIT`, pass)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("pass lock should wait for scope: %v", err)
	}
	if err := passTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := scopeTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `SELECT 1 FROM scanner_passes WHERE id=$1 FOR UPDATE NOWAIT`, pass)
}

func TestScannerAppUnprovenModeChangesFailClosed(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "mode guard")
	assertBlocked := func(query string, args ...any) {
		t.Helper()
		_, err := e.srv.pgxPool.Exec(t.Context(), query, args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.Message != "scanner mode transition requires verified participant history" {
			t.Fatalf("expected fail-closed guard: %v", err)
		}
	}
	assertBlocked(`UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	assertBlocked(`INSERT INTO sessions(event_id,venue_id,start_at,end_at,capacity_total,currency,currency_source,sales_end_at,scan_exit_enabled) SELECT event_id,venue_id,start_at,end_at,capacity_total,currency,currency_source,sales_end_at,true FROM sessions WHERE id=$1`, a.session)
	var enabled bool
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT scan_exit_enabled FROM sessions WHERE id=$1`, a.session).Scan(&enabled); err != nil || enabled {
		t.Fatalf("mode changed: enabled=%v err=%v", enabled, err)
	}
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=false WHERE id=$1`, a.session)
	tx, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `CREATE FUNCTION scanner_test_change_mode() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.scan_exit_enabled := true; RETURN NEW; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `CREATE TRIGGER scanner_test_change_mode BEFORE UPDATE OF capacity_total ON sessions FOR EACH ROW EXECUTE FUNCTION scanner_test_change_mode()`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(t.Context(), `UPDATE sessions SET capacity_total=capacity_total WHERE id=$1`, a.session)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.Message != "scanner mode transition requires verified participant history" {
		t.Fatalf("before-trigger change escaped guard: %v", err)
	}
}

func TestScannerAppCopyParticipantRetainedAfterDeviceDeletion(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "participant")
	_, device, token := e.passDeviceFor(t, a.org, "Gate", a.session)
	status, _, _, err := e.raw(http.MethodGet, copyPath(a.session, ""), token, "", "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("copy status=%d err=%v", status, err)
	}
	e.exec(t, `INSERT INTO scanner_copy_downloads (org_id,device_id,session_id,horizon,scope,names,tickets_total,started_at) VALUES ($1,$2,$3,pg_current_xact_id(),'test',false,0,now())`, a.org, device.ID, a.session)
	if n := e.count(t, `SELECT count(*) FROM scanner_copy_participants WHERE org_id=$1 AND session_id=$2 AND device_id=$3`, a.org, a.session, device.ID); n != 1 {
		t.Fatalf("participant count: %d", n)
	}
	_, err = e.srv.pgxPool.Exec(t.Context(), `DELETE FROM scanner_copy_participants WHERE org_id=$1 AND session_id=$2 AND device_id=$3`, a.org, a.session, device.ID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("participant deletion: %v", err)
	}
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, device.ID)
	if n := e.count(t, `SELECT count(*) FROM scanner_copy_participants WHERE org_id=$1 AND session_id=$2 AND device_id=$3`, a.org, a.session, device.ID); n != 1 {
		t.Fatalf("participant lost on device deletion: %d", n)
	}
	tx, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `DELETE FROM sessions WHERE id=$1`, a.session); err != nil {
		t.Fatalf("session cascade: %v", err)
	}
	var remaining int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM scanner_copy_participants WHERE session_id=$1`, a.session).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("session cascade retained=%d err=%v", remaining, err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	if err := goose.DownContext(t.Context(), db, migrations.Dir); err == nil || !strings.Contains(err.Error(), "freeze staging requires an audited rollback procedure") {
		t.Fatalf("expected 0242 rollback guard: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_copy_participants WHERE org_id=$1 AND session_id=$2 AND device_id=$3`, a.org, a.session, device.ID); n != 1 {
		t.Fatalf("failed rollback changed registry: %d", n)
	}
}

func TestScannerAppOfflineExitDeviceDeletionKeepsMinimalFacts(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "A")
	b := e.fixture(t, "B")
	pass, firstDevice, firstToken := e.passDeviceFor(t, a.org, "Gate A", a.session)
	secondDevice, secondToken := e.moreDevice(t, a.org, pass, "Gate B")
	foreignPass, foreignDevice, _ := e.passDeviceFor(t, b.org, "Gate C", b.session)
	e.exec(t, `UPDATE sessions SET scan_exit_enabled = true WHERE id=$1`, a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Lifecycle")
	entry := ma13Entry(a.session, code)
	if r := e.one(t, firstToken, entry); !r.Marked {
		t.Fatalf("entry: %+v", r)
	}
	exit := ma13Entry(a.session, code).offline(time.Now().UTC(), "admitted")
	exit["kind"] = "exit"
	if r := exitV1(t, e, secondToken, exit); !r.Marked {
		t.Fatalf("exit: %+v", r)
	}
	_, err := e.srv.pgxPool.Exec(t.Context(), `UPDATE scanner_scans SET device_id=$2,org_id=$3 WHERE scan_id=$1`, entry["scan_id"], foreignDevice.ID, b.org)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("identity change: %v", err)
	}
	_, err = e.srv.pgxPool.Exec(t.Context(), `UPDATE scanner_devices SET org_id=$2 WHERE id=$1`, firstDevice.ID, b.org)
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("device organization change: %v", err)
	}
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, firstDevice.ID)
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, secondDevice.ID)
	_, err = e.srv.pgxPool.Exec(t.Context(), `INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',repeat('a',64),now()+interval '1 hour')`, firstDevice.ID, b.org, foreignPass)
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "scanner_device_identities_pkey" {
		t.Fatalf("device identity reuse: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1`, ticket); n != 2 {
		t.Fatalf("facts after deletion: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1 AND (code IS NOT NULL OR gate<>'' OR controller_name<>'')`, ticket); n != 0 {
		t.Fatalf("unscrubbed fields: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id WHERE s.ticket_id=$1`, ticket); n != 1 {
		t.Fatalf("receipts: %d", n)
	}
	var inside bool
	var firstEntry *string
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT inside,first_entry_scan::text FROM scanner_ticket_states WHERE ticket_id=$1`, ticket).Scan(&inside, &firstEntry); err != nil {
		t.Fatal(err)
	}
	if inside || firstEntry == nil {
		t.Fatalf("ticket state inside=%v first=%v", inside, firstEntry)
	}
	status, _, _, err := e.post(firstToken, ma13Entry(a.session, code))
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("deleted device status=%d err=%v", status, err)
	}
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	var migrationVersion int64
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT max(version_id) FROM schema_migrations WHERE is_applied`).Scan(&migrationVersion); err != nil {
		t.Fatal(err)
	}
	downErr := goose.DownContext(t.Context(), db, migrations.Dir)
	if migrationVersion == 238 {
		var pgErr *pgconn.PgError
		if !errors.As(downErr, &pgErr) || pgErr.Code != "23503" {
			t.Fatalf("expected 0238 orphan rollback refusal: %v", downErr)
		}
	} else if downErr == nil || !strings.Contains(downErr.Error(), "scanner grant history cannot be rolled back") {
		t.Fatalf("expected 0240 rollback guard: %v", downErr)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1`, ticket); n != 2 {
		t.Fatalf("rollback removed facts: %d", n)
	}
}

func TestScannerAppOfflineExitOrganizationDeletionAndUserLifecycle(t *testing.T) {
	e := newMA13Env(t)
	org := e.org(t, "Lifecycle")
	owner := e.user(t, "lifecycle")
	e.member(t, owner, org, "org_admin")
	device, _ := e.organizerDevice(t, org, owner)
	scanID := uuid.New()
	e.exec(t, `INSERT INTO scanner_scans (id,org_id,device_id,scan_id,kind,code,scanned_at,received_at,effective_at,clock_synced,time_suspect,offline,verdict,marked,counts_as_entry,gate,controller_name) VALUES ($1,$2,$3,$4,'entry','sensitive',now(),now(),now(),true,false,false,'refused',false,false,'Gate','Name')`, uuid.New(), org, device.ID, scanID)
	ctx := t.Context()
	userTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer userTx.Rollback(context.Background())
	if _, err := userTx.Exec(ctx, `DELETE FROM users WHERE id=$1`, owner); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	var kept int
	if err := userTx.QueryRow(ctx, `SELECT count(*) FROM scanner_scans WHERE scan_id=$1 AND code IS NULL AND gate='' AND controller_name=''`, scanID).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("user delete retained=%d err=%v", kept, err)
	}
	if err := userTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	orgTx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer orgTx.Rollback(context.Background())
	if _, err := orgTx.Exec(ctx, `DELETE FROM organizations WHERE id=$1`, org); err != nil {
		t.Fatalf("delete organization: %v", err)
	}
	if err := orgTx.QueryRow(ctx, `SELECT count(*) FROM scanner_scans WHERE scan_id=$1`, scanID).Scan(&kept); err != nil || kept != 0 {
		t.Fatalf("org delete retained=%d err=%v", kept, err)
	}
	if err := orgTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestScannerAppOfflineExitOrganizationDeletionMatchesPreviousSchema(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "Org compare")
	_, _, token := e.passDeviceFor(t, a.org, "Gate", a.session)
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	_, code := e.ticket(t, a.org, a.session, a.tier, "Org compare")
	if r := e.one(t, token, ma13Entry(a.session, code)); !r.Marked {
		t.Fatalf("entry: %+v", r)
	}
	exit := ma13Entry(a.session, code).offline(time.Now().UTC(), "admitted")
	exit["kind"] = "exit"
	if r := exitV1(t, e, token, exit); !r.Marked {
		t.Fatalf("exit: %+v", r)
	}
	tryDelete := func() (string, string) {
		tx, err := e.srv.pgxPool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		_, err = tx.Exec(t.Context(), `DELETE FROM organizations WHERE id=$1`, a.org)
		if err == nil {
			return "", ""
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("delete organization: %v", err)
		}
		return pgErr.Code, pgErr.ConstraintName
	}
	newCode, newConstraint := tryDelete()
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	if err := goose.DownContext(t.Context(), db, migrations.Dir); err != nil {
		t.Fatalf("down 0238: %v", err)
	}
	defer func() {
		if err := goose.UpContext(context.Background(), db, migrations.Dir); err != nil {
			t.Errorf("restore 0238: %v", err)
		}
	}()
	oldCode, oldConstraint := tryDelete()
	t.Logf("organization deletion: SQLSTATE=%q constraint=%q", oldCode, oldConstraint)
	if oldCode != newCode || oldConstraint != newConstraint {
		t.Fatalf("organization deletion changed: new=(%s,%s), old=(%s,%s)", newCode, newConstraint, oldCode, oldConstraint)
	}
}

func TestScannerAppOfflineExitDeviceIdentityBackfillWaitsForInsert(t *testing.T) {
	e := newMA13Env(t)
	a := e.fixture(t, "Registry")
	pass, _, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	goose.SetTableName("schema_migrations")
	if err := goose.DownContext(t.Context(), db, migrations.Dir); err != nil {
		t.Fatalf("down 0238: %v", err)
	}
	defer func() {
		if err := goose.UpContext(context.Background(), db, migrations.Dir); err != nil {
			t.Errorf("restore 0238: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	writer, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.Background())
	id := uuid.New()
	if _, err := writer.Exec(ctx, `INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',repeat('c',64),now()+interval '1 hour')`, id, a.org, pass); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- goose.UpContext(ctx, db, migrations.Dir) }()
	for {
		var waiting bool
		err := e.srv.pgxPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation='scanner_devices'::regclass AND mode='ShareRowExclusiveLock' AND NOT granted)`).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("migration did not wait for device insertion: %v", err)
		case <-ctx.Done():
			t.Fatal("migration never reached device table lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("migration: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_device_identities WHERE device_id=$1 AND org_id=$2`, id, a.org); n != 1 {
		t.Fatalf("identity reservation count=%d", n)
	}
	e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, id)
	_, err = e.srv.pgxPool.Exec(ctx, `INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',repeat('d',64),now()+interval '1 hour')`, id, a.org, pass)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "scanner_device_identities_pkey" {
		t.Fatalf("reused identity: %v", err)
	}
}
