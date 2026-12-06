//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
)

// Run with SCANNER_SECTORS_MIGRATION_TEST=1 on the disposable local
// arena_codex_ma19_lock database after arena-migrate up-to 235.
func TestScannerSectors0236BackfillAndConcurrentIssuance(t *testing.T) {
	if os.Getenv("SCANNER_SECTORS_MIGRATION_TEST") != "1" {
		t.Skip("opt-in migration test on a dedicated local database")
	}
	cfg, err := pgx.ParseConfig(integrationDSN(t))
	if err != nil {
		t.Fatal("invalid migration-test database configuration")
	}
	isLoopback := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	if cfg.Database != "arena_codex_ma19_lock" || !isLoopback(cfg.Host) {
		t.Fatal("requires the disposable local arena_codex_ma19_lock database")
	}
	for _, fallback := range cfg.Fallbacks {
		if !isLoopback(fallback.Host) {
			t.Fatal("migration-test database fallback must also be local")
		}
	}
	observer, issuer := connectDB(t), connectDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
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
	expectVersion := func(want int64) {
		t.Helper()
		if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != want {
			t.Fatalf("migration version = %d, want %d: %v", got, want, err)
		}
	}
	expectVersion(235)

	org, venue, event, session, tier, issuance := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ticketIDs := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	keys := []string{"ga|pool|000001", "ga|pool|000002", "ga|pool|000003"}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := goose.DownToContext(ctx, db, migrations.Dir, 235); err != nil {
			t.Errorf("restore migration version 235: %v", err)
		}
		for _, cleanup := range []struct {
			query string
			arg   any
		}{
			{"DELETE FROM tickets WHERE id=ANY($1)", ticketIDs},
			{"DELETE FROM scanner_copy_journal WHERE session_id=$1", session},
			{"DELETE FROM complimentary_issuances WHERE id=$1", issuance},
			{"DELETE FROM session_seats WHERE session_id=$1", session},
			{"DELETE FROM ticket_tiers WHERE id=$1", tier},
			{"DELETE FROM sessions WHERE id=$1", session},
			{"DELETE FROM events WHERE id=$1", event},
			{"DELETE FROM venues WHERE id=$1", venue},
			{"DELETE FROM organizations WHERE id=$1", org},
		} {
			if _, err := observer.Exec(ctx, cleanup.query, cleanup.arg); err != nil {
				t.Errorf("clean migration fixture %s: %v", cleanup.query, err)
			}
		}
	})
	for _, fixture := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO organizations (id, name, slug, country) VALUES ($1,$2,$2,'EE')", []any{org, "ma19-backfill-" + org.String()}},
		{"INSERT INTO venues (id, org_id, name, timezone) VALUES ($1,$2,'MA19 fixture','Europe/Madrid')", []any{venue, org}},
		{"INSERT INTO events (id, org_id, name) VALUES ($1,$2,'MA19 fixture')", []any{event, org}},
		{`INSERT INTO sessions (id,event_id,venue_id,start_at,end_at,capacity_total,currency,currency_source)
		  VALUES ($1,$2,$3,now()+interval '1 day',now()+interval '2 days',10,'EUR','override')`, []any{session, event, venue}},
		{`INSERT INTO ticket_tiers (id,session_id,name,pricing_mode,currency) VALUES ($1,$2,'General','fixed','EUR')`, []any{tier, session}},
		{`INSERT INTO complimentary_issuances (id,org_id,session_id,tier_id,qty,batch_id) VALUES ($1,$2,$3,$4,3,$5)`, []any{issuance, org, session, tier, issuance.String()}},
		{`INSERT INTO session_seats (session_id,seat_key,sector_name,row_name,seat_number,tier_id,kind,status)
		  SELECT $1,key,'','','',$2,'ga_unit','sold' FROM unnest($3::text[]) AS key`, []any{session, tier, keys}},
	} {
		if _, err := observer.Exec(ctx, fixture.query, fixture.args...); err != nil {
			t.Fatalf("prepare migration fixture: %v", err)
		}
	}

	const issue = `INSERT INTO tickets (id,session_id,tier_id,complimentary_issuance_id,seat_key)
		VALUES ($1,$2,$3,$4,$5)`
	if _, err := observer.Exec(ctx, issue, ticketIDs[0], session, tier, issuance, keys[0]); err != nil {
		t.Fatal(err)
	}

	// Issuance first. The real Goose migration must fail on NOWAIT and
	// leave both its version and the writer's transaction untouched.
	inFlight, err := issuer.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer inFlight.Rollback(context.Background())
	if _, err := inFlight.Exec(ctx, issue, ticketIDs[1], session, tier, issuance, keys[1]); err != nil {
		t.Fatal(err)
	}
	err = goose.UpToContext(ctx, db, migrations.Dir, 236)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" ||
		!strings.Contains(pgErr.Message, `could not obtain lock on relation "tickets"`) {
		t.Fatalf("migration must yield to the live issuer with NOWAIT: %v", err)
	}
	expectVersion(235)
	if err := inFlight.Commit(ctx); err != nil {
		t.Fatalf("migration disturbed the in-flight sale: %v", err)
	}

	// Migration first. Pause the actual Goose commit after its DDL and
	// backfill, then prove a newly arriving writer waits for that backend.
	pause := &scannerSectorsCommitPause{ready: make(chan uint32, 1), release: make(chan struct{})}
	cfg.Tracer = pause
	migrationDB := stdlib.OpenDB(*cfg)
	migrationDB.SetMaxOpenConns(1)
	defer migrationDB.Close()
	migrationDone := make(chan error, 1)
	issuanceDone := make(chan error, 1)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	workers.Add(1)
	go func() {
		defer workers.Done()
		migrationDone <- goose.UpToContext(ctx, migrationDB, migrations.Dir, 236)
	}()
	var migrationPID uint32
	select {
	case migrationPID = <-pause.ready:
	case err := <-migrationDone:
		t.Fatalf("migration finished before the commit barrier: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	issuerPID := int64(issuer.PgConn().PID())
	workers.Add(1)
	go func() {
		defer workers.Done()
		_, err := issuer.Exec(ctx, issue, ticketIDs[2], session, tier, issuance, keys[2])
		issuanceDone <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := observer.QueryRow(ctx, "SELECT $1::bigint = ANY(pg_blocking_pids($2::int4))", int64(migrationPID), issuerPID).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-issuanceDone:
			t.Fatalf("issuance finished while migration still held the ticket lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	close(pause.release)
	for _, worker := range []struct {
		name string
		done <-chan error
	}{{"migration", migrationDone}, {"issuance", issuanceDone}} {
		select {
		case err := <-worker.done:
			if err != nil {
				t.Fatalf("%s after barrier: %v", worker.name, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s after barrier: %v", worker.name, ctx.Err())
		}
	}
	expectVersion(236)
	for i, ticket := range ticketIDs {
		var kind, key string
		var actualSession uuid.UUID
		err := observer.QueryRow(ctx, `SELECT kind, seat_key, session_id
			FROM scanner_ticket_seat_provenance WHERE ticket_id=$1`, ticket).Scan(&kind, &key, &actualSession)
		if err != nil || kind != "ga_unit" || key != keys[i] || actualSession != session {
			t.Fatalf("ticket %s provenance = %q/%q/%s: %v", ticket, kind, key, actualSession, err)
		}
	}
}

type scannerSectorsCommitPause struct {
	ready       chan uint32
	release     chan struct{}
	ranBackfill bool
}

func (p *scannerSectorsCommitPause) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "CREATE FUNCTION scanner_pass_ticket_allowed") {
		p.ranBackfill = true
	}
	if p.ranBackfill && strings.EqualFold(strings.TrimSpace(data.SQL), "commit") {
		p.ranBackfill = false
		p.ready <- conn.PgConn().PID()
		select {
		case <-p.release:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*scannerSectorsCommitPause) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
