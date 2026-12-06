//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
)

// Run only on a fresh local arena_codex_receipts_0237 at migration head 0237.
func TestScannerExitReceipts0237RollbackProtectsFacts(t *testing.T) {
	if os.Getenv("SCANNER_RECEIPTS_MIGRATION_TEST") != "1" {
		t.Skip("requires dedicated local head-0237 migration database")
	}
	cfg, err := pgx.ParseConfig(integrationDSN(t))
	if err != nil {
		t.Fatal("invalid migration-test database configuration")
	}
	isLoopback := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	if cfg.Database != "arena_codex_receipts_0237" || !isLoopback(cfg.Host) {
		t.Fatal("requires dedicated local arena_codex_receipts_0237")
	}
	for _, fallback := range cfg.Fallbacks {
		if !isLoopback(fallback.Host) {
			t.Fatal("fallback must also be local")
		}
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	oldTable := goose.TableName()
	goose.SetTableName("schema_migrations")
	t.Cleanup(func() { goose.SetTableName(oldTable); goose.SetBaseFS(nil) })
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 237 {
		t.Fatalf("version=%d, want 237: %v", got, err)
	}
	org, pass, device, record, scan := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tokenHash := strings.Repeat(strings.ReplaceAll(uuid.NewString(), "-", ""), 2)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations (id,name,slug,country) VALUES ($1,'receipt test',$2,'EE')`, []any{org, "receipt-" + org.String()}},
		{`INSERT INTO scanner_passes (id,org_id,label,kind,max_devices) VALUES ($1,$2,'test','demo',1)`, []any{pass, org}},
		{`INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, []any{device, org, pass, tokenHash}},
		{`INSERT INTO scanner_scans (id,org_id,device_id,scan_id,kind,scanned_at,received_at,effective_at,clock_synced,time_suspect,offline,verdict,marked,counts_as_entry) VALUES ($1,$2,$3,$4,'entry',now(),now(),now(),true,false,false,'refused',false,false)`, []any{record, org, device, scan}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `INSERT INTO scanner_exit_receipts (scan_record_id,journal_xid,journal_id,session_revision) VALUES ($1,pg_current_xact_id(),1,0)`, record); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- goose.DownContext(ctx, db, migrations.Dir) }()
	for {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation='scanner_exit_receipts'::regclass AND mode='AccessExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("rollback did not wait for receipt: %v", err)
		case <-ctx.Done():
			t.Fatal("rollback never reached receipt lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-result
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || !strings.Contains(err.Error(), "scanner exit receipts exist") {
		t.Fatalf("rollback guard: %v", err)
	}
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 237 {
		t.Fatalf("version after rejected down=%d, want 237: %v", got, err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM scanner_exit_receipts WHERE scan_record_id=$1`, record).Scan(&count); err != nil || count != 1 {
		t.Fatalf("receipt count=%d err=%v", count, err)
	}
}
