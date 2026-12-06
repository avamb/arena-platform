//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
)

// Run on a dedicated local database after arena-migrate up-to 240.
// This supplements the normal head-242 gate and must never mutate its DB.
func TestScannerGrantHistory0240DownRejectsUnverifiedHistory(t *testing.T) {
	if os.Getenv("SCANNER_GRANT_HISTORY_MIGRATION_TEST") != "1" {
		t.Skip("requires the dedicated local head-0240 migration database")
	}
	cfg, err := pgx.ParseConfig(integrationDSN(t))
	if err != nil {
		t.Fatal("invalid migration-test database configuration")
	}
	isLoopback := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	if cfg.Database != "arena_codex_0240_guard" || !isLoopback(cfg.Host) {
		t.Fatal("requires the disposable local arena_codex_0240_guard database")
	}
	for _, fallback := range cfg.Fallbacks {
		if !isLoopback(fallback.Host) {
			t.Fatal("migration-test database fallback must also be local")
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
	t.Cleanup(func() {
		goose.SetTableName(oldTable)
		goose.SetBaseFS(nil)
	})
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 240 {
		t.Fatalf("migration version = %d, want 240: %v", got, err)
	}
	err = goose.DownContext(ctx, db, migrations.Dir)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "P0001" || !strings.Contains(err.Error(), "scanner grant history cannot be rolled back") {
		t.Fatalf("0240 down guard: %v", err)
	}
	if got, err := goose.GetDBVersionContext(ctx, db); err != nil || got != 240 {
		t.Fatalf("migration version after rejected down = %d, want 240: %v", got, err)
	}
}
