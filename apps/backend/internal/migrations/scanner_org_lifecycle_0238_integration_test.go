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

// Run only on a fresh local arena_codex_org_lifecycle_0238 at migration head 0237.
func TestScannerOrganizationLifecycle0238MatchesPreviousSchema(t *testing.T) {
	if os.Getenv("SCANNER_ORG_LIFECYCLE_TEST") != "1" {
		t.Skip("requires dedicated local head-0237 migration database")
	}
	cfg, err := pgx.ParseConfig(integrationDSN(t))
	if err != nil {
		t.Fatal("invalid migration-test database configuration")
	}
	isLoopback := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	if cfg.Database != "arena_codex_org_lifecycle_0238" || !isLoopback(cfg.Host) {
		t.Fatal("requires dedicated local arena_codex_org_lifecycle_0238")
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
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations (id,name,slug,country) VALUES ($1,'lifecycle test',$2,'EE')`, []any{org, "lifecycle-" + org.String()}},
		{`INSERT INTO scanner_passes (id,org_id,label,kind,max_devices) VALUES ($1,$2,'test','demo',1)`, []any{pass, org}},
		{`INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, []any{device, org, pass, strings.Repeat("e", 64)}},
		{`INSERT INTO scanner_scans (id,org_id,device_id,scan_id,kind,scanned_at,received_at,effective_at,clock_synced,time_suspect,offline,offline_verdict,verdict,marked,counts_as_entry) VALUES ($1,$2,$3,$4,'exit',now(),now(),now(),true,false,true,'admitted','admitted',true,false)`, []any{record, org, device, scan}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("fixture: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO scanner_exit_receipts (scan_record_id,journal_xid,journal_id,session_revision) VALUES ($1,pg_current_xact_id(),1,0)`, record); err != nil {
		t.Fatalf("receipt fixture: %v", err)
	}
	tryDelete := func() (string, string) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `DELETE FROM organizations WHERE id=$1`, org)
		if err == nil {
			var remaining int
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM organizations WHERE id=$1)+(SELECT count(*) FROM scanner_passes WHERE id=$2)+(SELECT count(*) FROM scanner_devices WHERE id=$3)+(SELECT count(*) FROM scanner_scans WHERE id=$4)+(SELECT count(*) FROM scanner_exit_receipts WHERE scan_record_id=$4)`, org, pass, device, record).Scan(&remaining); err != nil || remaining != 0 {
				t.Fatalf("organization cascade: remaining=%d err=%v", remaining, err)
			}
			return "", ""
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("delete organization: %v", err)
		}
		return pgErr.Code, pgErr.ConstraintName
	}
	beforeCode, beforeConstraint := tryDelete()
	if err := goose.UpToContext(ctx, db, migrations.Dir, 238); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 238 {
		t.Fatalf("version=%d, want 238: %v", got, err)
	}
	afterCode, afterConstraint := tryDelete()
	if beforeCode != "" || beforeConstraint != "" || afterCode != "" || afterConstraint != "" {
		t.Fatalf("organization deletion changed: before=(%s,%s), after=(%s,%s)", beforeCode, beforeConstraint, afterCode, afterConstraint)
	}
	t.Logf("organization deletion comparison: SQLSTATE=%q constraint=%q", beforeCode, beforeConstraint)
}
