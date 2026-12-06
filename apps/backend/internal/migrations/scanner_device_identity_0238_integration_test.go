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

// Run only on a fresh local arena_codex_identity_0238 at migration head 0237.
func TestScannerDeviceIdentity0238BackfillWaitsForInsert(t *testing.T) {
	if os.Getenv("SCANNER_IDENTITY_MIGRATION_TEST") != "1" {
		t.Skip("requires dedicated local head-0237 migration database")
	}
	cfg, err := pgx.ParseConfig(integrationDSN(t))
	if err != nil {
		t.Fatal("invalid migration-test database configuration")
	}
	isLoopback := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	if cfg.Database != "arena_codex_identity_0238" || !isLoopback(cfg.Host) {
		t.Fatal("requires dedicated local arena_codex_identity_0238")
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
	org, pass, device := uuid.New(), uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO organizations (id,name,slug,country) VALUES ($1,'identity test',$2,'EE')`, []any{org, "identity-" + org.String()}},
		{`INSERT INTO scanner_passes (id,org_id,label,kind,max_devices) VALUES ($1,$2,'test','demo',1)`, []any{pass, org}},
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
	hash := strings.Repeat("c", 64)
	if _, err := writer.ExecContext(ctx, `INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, device, org, pass, hash); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- goose.UpToContext(ctx, db, migrations.Dir, 238) }()
	for {
		var waiting bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation='scanner_devices'::regclass AND mode='ShareRowExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("migration did not wait for device: %v", err)
		case <-ctx.Done():
			t.Fatal("migration never reached device lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("migration: %v", err)
	}
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 238 {
		t.Fatalf("version=%d, want 238: %v", got, err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM scanner_device_identities WHERE device_id=$1 AND org_id=$2`, device, org).Scan(&count); err != nil || count != 1 {
		t.Fatalf("identity count=%d err=%v", count, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM scanner_devices WHERE id=$1`, device); err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO scanner_devices (id,org_id,pass_id,platform,access_token_hash,access_expires_at) VALUES ($1,$2,$3,'android',$4,now()+interval '1 hour')`, device, org, pass, strings.Repeat("d", 64))
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "scanner_device_identities_pkey" {
		t.Fatalf("identity reuse: %v", err)
	}
}
