//go:build integration

package httpserver

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// Test the disabled route's internal scan semantics without enabling its HTTP
// handler or disabling the production mode guard. Run only on a fresh local
// arena_codex_exit_proto database migrated up to 238; this test advances it.
func TestScannerAppOfflineExitPrototypeOnIsolatedHead(t *testing.T) {
	if os.Getenv("SCANNER_EXIT_PROTOTYPE_TEST") != "1" {
		t.Skip("requires dedicated local database at migration head 0238")
	}
	cfg, err := pgx.ParseConfig(os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal("invalid prototype-test database configuration")
	}
	isLoopback := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	if cfg.Database != "arena_codex_exit_proto" || !isLoopback(cfg.Host) {
		t.Fatal("requires the disposable local arena_codex_exit_proto database")
	}
	for _, fallback := range cfg.Fallbacks {
		if !isLoopback(fallback.Host) {
			t.Fatal("prototype-test database fallback must also be local")
		}
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	oldTable := goose.TableName()
	goose.SetTableName("schema_migrations")
	t.Cleanup(func() {
		goose.SetTableName(oldTable)
		goose.SetBaseFS(nil)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 238 {
		t.Fatalf("migration version = %d, want 238: %v", got, err)
	}
	e := newMA13Env(t)
	a := e.fixture(t, "isolated prototype")
	b := e.fixture(t, "isolated foreign")
	pass, entryDevice, _ := e.passDeviceFor(t, a.org, "Gate", a.session)
	exitDevice, _ := e.moreDevice(t, a.org, pass, "Exit phone")
	e.exec(t, `UPDATE sessions SET scan_exit_enabled=true WHERE id=$1`, a.session)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Prototype")
	_, foreignCode := e.ticket(t, b.org, b.session, b.tier, "Foreign")
	_, _, enabledToken := e.passDeviceFor(t, a.org, "Online enabled", a.session)
	_, _, disabledToken := e.passDeviceFor(t, b.org, "Online disabled", b.session)
	onlineTicket, onlineCode := e.ticket(t, a.org, a.session, a.tier, "Online")
	_, disabledCode := e.ticket(t, b.org, b.session, b.tier, "Disabled")
	if err := goose.UpToContext(ctx, db, migrations.Dir, 242); err != nil {
		t.Fatalf("migrate isolated fixture to 242: %v", err)
	}
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 242 {
		t.Fatalf("migration version = %d, want 242: %v", got, err)
	}
	t.Run("online MA13 exit and re-entry", func(t *testing.T) {
		exit := func(token string, session uuid.UUID, code string) ma13Result {
			r := ma13Entry(session, code)
			r["kind"] = "exit"
			return e.one(t, token, r)
		}
		if r := exit(disabledToken, b.session, disabledCode); r.Verdict != "refused" || r.reason() != "exit_disabled" {
			t.Fatalf("disabled exit: %+v", r)
		}
		if l := e.sessions(t, disabledToken); len(l) != 1 || l[0].ExitEnabled {
			t.Fatalf("disabled session: %+v", l)
		}
		if l := e.sessions(t, enabledToken); len(l) != 1 || !l[0].ExitEnabled {
			t.Fatalf("enabled session: %+v", l)
		}
		if r := exit(enabledToken, a.session, onlineCode); r.Verdict != "refused" || r.reason() != "not_inside" {
			t.Fatalf("not inside: %+v", r)
		}
		if r := e.one(t, enabledToken, ma13Entry(a.session, onlineCode)); r.Verdict != "admitted" {
			t.Fatalf("entry: %+v", r)
		}
		if r := exit(enabledToken, a.session, onlineCode); r.Verdict != "admitted" || !r.Marked {
			t.Fatalf("exit: %+v", r)
		}
		if r := e.one(t, enabledToken, ma13Entry(a.session, onlineCode)); r.Verdict != "admitted" {
			t.Fatalf("re-entry: %+v", r)
		}
		if e.usedAt(t, onlineTicket) == nil {
			t.Fatal("missing used_at")
		}
	})
	now := time.Now().UTC().Truncate(time.Microsecond)
	exit := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanExit, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now.Add(-time.Minute), ClockSynced: true, Offline: &scannerapp.OfflineDecision{Verdict: scannerapp.OfflineAdmitted}, StrictExitReplay: true}
	if err := scannerapp.ValidateScan(exit, exitDevice.Kind); err != nil {
		t.Fatal(err)
	}
	record := func(t *testing.T, d scannerapp.Device, in scannerapp.ScanInput) scannerapp.ScanResult {
		t.Helper()
		out, err := scannerapp.RecordScans(ctx, e.srv.pgxPool, d, []scannerapp.ScanInput{in}, scannerapp.ScanSinks{}, func() time.Time { return now })
		if err != nil || len(out) != 1 {
			t.Fatalf("record result count=%d err=%v", len(out), err)
		}
		return out[0]
	}
	first := record(t, exitDevice, exit)
	if first.Verdict != scannerapp.VerdictRefused || first.Reason != scannerapp.ScanReasonNotInside || !first.Marked || first.Conflict || !first.DecisionMismatch {
		t.Fatalf("offline exit result: %+v", first)
	}
	entry := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now.Add(-2 * time.Minute), ClockSynced: true, Offline: &scannerapp.OfflineDecision{Verdict: scannerapp.OfflineAdmitted}}
	if got := record(t, entryDevice, entry); got.Verdict != scannerapp.VerdictAdmitted || !got.Marked {
		t.Fatalf("earlier entry: %+v", got)
	}
	var inside bool
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT inside FROM scanner_ticket_states WHERE ticket_id=$1`, ticket).Scan(&inside); err != nil || inside {
		t.Fatalf("entry followed by exit: inside=%v err=%v", inside, err)
	}
	replayed := record(t, exitDevice, exit)
	if !replayed.Replayed || replayed.Verdict != first.Verdict || !replayed.Marked || !replayed.DecisionMismatch {
		t.Fatalf("offline exit replay: %+v", replayed)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1 AND kind='exit'`, ticket); n != 1 {
		t.Fatalf("exit count: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id JOIN scanner_copy_journal j ON j.xid=r.journal_xid AND j.id=r.journal_id JOIN sessions se ON se.id=j.session_id WHERE s.ticket_id=$1 AND j.ticket_id=$1 AND j.session_id=$2 AND r.session_revision=se.scanner_exit_revision`, ticket, a.session); n != 1 {
		t.Fatalf("receipt and journal linkage count: %d", n)
	}
	// A reused entry ID must never be accepted as a replay of an exit.
	crossKind := exit
	crossKind.ScanID = entry.ScanID
	if _, err := scannerapp.RecordScans(ctx, e.srv.pgxPool, entryDevice, []scannerapp.ScanInput{crossKind}, scannerapp.ScanSinks{}, func() time.Time { return now }); !errors.Is(err, scannerapp.ErrScanIdentityMismatch) {
		t.Fatalf("cross-kind replay error: %v", err)
	}
	foreign := exit
	foreign.ScanID = uuid.New()
	foreign.Code = foreignCode
	gotForeign := record(t, exitDevice, foreign)
	if gotForeign.Verdict != scannerapp.VerdictRefused || gotForeign.Reason != scannerapp.ScanReasonNotFound || gotForeign.Ticket != nil || gotForeign.Marked || !gotForeign.DecisionMismatch {
		t.Fatalf("foreign code result: %+v", gotForeign)
	}
	t.Run("offline refusal and replay", func(t *testing.T) {
		ticket, code := e.ticket(t, a.org, a.session, a.tier, "Refused")
		entry := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now.Add(-time.Minute), ClockSynced: true}
		if got := record(t, entryDevice, entry); got.Verdict != scannerapp.VerdictAdmitted || !got.Marked {
			t.Fatalf("entry: %+v", got)
		}
		refused := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanExit, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now, ClockSynced: true, Offline: &scannerapp.OfflineDecision{Verdict: scannerapp.OfflineRefused}, StrictExitReplay: true}
		got := record(t, exitDevice, refused)
		if got.Verdict != scannerapp.VerdictAdmitted || got.Marked || !got.DecisionMismatch {
			t.Fatalf("refused exit: %+v", got)
		}
		replay := record(t, exitDevice, refused)
		if !replay.Replayed || replay.Marked || !replay.DecisionMismatch {
			t.Fatalf("refused exit replay: %+v", replay)
		}
		var inside bool
		if err := e.srv.pgxPool.QueryRow(ctx, `SELECT inside FROM scanner_ticket_states WHERE ticket_id=$1`, ticket).Scan(&inside); err != nil || !inside {
			t.Fatalf("refused exit changed state: inside=%v err=%v", inside, err)
		}
	})
	t.Run("receipt failure rolls back fact", func(t *testing.T) {
		ticket, code := e.ticket(t, a.org, a.session, a.tier, "Receipt failure")
		e.exec(t, `ALTER TABLE scanner_exit_receipts ADD CONSTRAINT test_exit_receipt_failure CHECK (false) NOT VALID`)
		t.Cleanup(func() { e.exec(t, `ALTER TABLE scanner_exit_receipts DROP CONSTRAINT test_exit_receipt_failure`) })
		in := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanExit, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now, ClockSynced: true, Offline: &scannerapp.OfflineDecision{Verdict: scannerapp.OfflineAdmitted}, StrictExitReplay: true}
		if _, err := scannerapp.RecordScans(ctx, e.srv.pgxPool, exitDevice, []scannerapp.ScanInput{in}, scannerapp.ScanSinks{}, func() time.Time { return now }); err == nil {
			t.Fatal("receipt failure unexpectedly succeeded")
		}
		if n := e.count(t, `SELECT count(*) FROM scanner_scans WHERE ticket_id=$1`, ticket); n != 0 {
			t.Fatalf("failed receipt left scans: %d", n)
		}
		if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id WHERE s.ticket_id=$1`, ticket); n != 0 {
			t.Fatalf("failed receipt left receipts: %d", n)
		}
	})
	t.Run("receipt survives journal cleanup", func(t *testing.T) {
		ticket, code := e.ticket(t, a.org, a.session, a.tier, "Receipt retention")
		in := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanExit, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now, ClockSynced: true, Offline: &scannerapp.OfflineDecision{Verdict: scannerapp.OfflineAdmitted}, StrictExitReplay: true}
		first := record(t, exitDevice, in)
		if !first.Marked {
			t.Fatalf("exit was not recorded: %+v", first)
		}
		var journalID int64
		if err := e.srv.pgxPool.QueryRow(ctx, `SELECT r.journal_id FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id WHERE s.ticket_id=$1`, ticket).Scan(&journalID); err != nil {
			t.Fatal(err)
		}
		e.exec(t, `DELETE FROM scanner_copy_journal WHERE id=$1`, journalID)
		if n := e.count(t, `SELECT count(*) FROM scanner_exit_receipts r JOIN scanner_scans s ON s.id=r.scan_record_id WHERE s.ticket_id=$1 AND r.journal_id=$2`, ticket, journalID); n != 1 {
			t.Fatalf("receipt lost: %d", n)
		}
		again := record(t, exitDevice, in)
		if !again.Replayed || again.Verdict != first.Verdict || !again.Marked || again.DecisionMismatch != first.DecisionMismatch {
			t.Fatalf("replay changed: %+v", again)
		}
	})
	t.Run("device deletion preserves minimal facts", func(t *testing.T) {
		pass, first, firstToken := e.passDeviceFor(t, a.org, "Lifecycle", a.session)
		second, _ := e.moreDevice(t, a.org, pass, "Lifecycle exit")
		foreignPass, foreign, _ := e.passDeviceFor(t, b.org, "Foreign", b.session)
		ticket, code := e.ticket(t, a.org, a.session, a.tier, "Lifecycle")
		entry := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanEntry, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now.Add(-time.Minute), ClockSynced: true}
		if got := record(t, first, entry); got.Verdict != scannerapp.VerdictAdmitted || !got.Marked {
			t.Fatalf("entry: %+v", got)
		}
		exit := scannerapp.ScanInput{ScanID: uuid.New(), Kind: scannerapp.ScanExit, SessionIDs: []uuid.UUID{a.session}, Code: code, ScannedAt: now, ClockSynced: true, Offline: &scannerapp.OfflineDecision{Verdict: scannerapp.OfflineAdmitted}, StrictExitReplay: true}
		if got := record(t, second, exit); !got.Marked {
			t.Fatalf("exit: %+v", got)
		}
		_, err := e.srv.pgxPool.Exec(ctx, `UPDATE scanner_scans SET device_id=$2,org_id=$3 WHERE scan_id=$1`, entry.ScanID, foreign.ID, b.org)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("scan identity change: %v", err)
		}
		_, err = e.srv.pgxPool.Exec(ctx, `UPDATE scanner_devices SET org_id=$2 WHERE id=$1`, first.ID, b.org)
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("device organization change: %v", err)
		}
		e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, first.ID)
		e.exec(t, `DELETE FROM scanner_devices WHERE id=$1`, second.ID)
		_, err = e.srv.pgxPool.Exec(ctx, `INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',repeat('a',64),now()+interval '1 hour')`, first.ID, b.org, foreignPass)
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
		if err := e.srv.pgxPool.QueryRow(ctx, `SELECT inside,first_entry_scan::text FROM scanner_ticket_states WHERE ticket_id=$1`, ticket).Scan(&inside, &firstEntry); err != nil {
			t.Fatal(err)
		}
		if inside || firstEntry == nil {
			t.Fatalf("ticket state inside=%v first=%v", inside, firstEntry)
		}
		status, _, _, err := e.post(firstToken, ma13Entry(a.session, code))
		if err != nil || status != 401 {
			t.Fatalf("deleted device status=%d err=%v", status, err)
		}
	})

}
