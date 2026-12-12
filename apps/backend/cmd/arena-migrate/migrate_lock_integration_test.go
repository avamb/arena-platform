//go:build integration

package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
	"github.com/pressly/goose/v3"
)

// lockTestDSN creates a brand-new database next to DATABASE_URL's one (never
// touching the shared database itself) and returns its DSN.
func lockTestDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" || !strings.HasPrefix(dsn, "postgres") {
		t.Skip("DATABASE_URL not set to a Postgres DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	name := fmt.Sprintf("%s_lock_%d", strings.TrimPrefix(u.Path, "/"), time.Now().UnixNano())
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open admin: %v", err)
	}
	defer admin.Close() //nolint:errcheck
	if _, err := admin.Exec(fmt.Sprintf(`CREATE DATABASE %q`, name)); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		a, err := sql.Open("pgx", dsn)
		if err != nil {
			return
		}
		defer a.Close() //nolint:errcheck
		_, _ = a.Exec(fmt.Sprintf(`DROP DATABASE IF EXISTS %q WITH (FORCE)`, name))
	})
	u.Path = "/" + name
	return u.String()
}

func openLockTestDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func lockTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestMigrateUp_TwoConcurrentRunsSerialize: two runs of the locked "up" path on
// a fresh database both succeed and the schema ends at one head.
func TestMigrateUp_TwoConcurrentRunsSerialize(t *testing.T) {
	dsn := lockTestDSN(t)
	configureGooseIntegration(t)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db := openLockTestDB(t, dsn)
			release, err := acquireMigrateLock(ctx, db, lockTestLogger())
			if err != nil {
				errs[i] = err
				return
			}
			defer release()
			errs[i] = goose.UpContext(ctx, db, migrations.Dir)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}

	db := openLockTestDB(t, dsn)
	var dup int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM (SELECT version_id FROM schema_migrations WHERE is_applied GROUP BY version_id HAVING count(*) > 1) d`).Scan(&dup); err != nil {
		t.Fatalf("count duplicates: %v", err)
	}
	if dup != 0 {
		t.Fatalf("duplicate applied versions: %d", dup)
	}
	// Lock must be free again.
	var free bool
	if err := db.QueryRowContext(ctx, `SELECT count(*) = 0 FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&free); err != nil || !free {
		t.Fatalf("advisory lock still held (err=%v)", err)
	}
}

// TestMigrateLock_SecondRunWaitsForFirst: while one session holds the lock a
// second acquire blocks, and succeeds right after release.
func TestMigrateLock_SecondRunWaitsForFirst(t *testing.T) {
	dsn := lockTestDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	releaseFirst, err := acquireMigrateLock(ctx, openLockTestDB(t, dsn), lockTestLogger())
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}

	got := make(chan error, 1)
	go func() {
		rel, err := acquireMigrateLock(ctx, openLockTestDB(t, dsn), lockTestLogger())
		if err == nil {
			rel()
		}
		got <- err
	}()

	select {
	case err := <-got:
		t.Fatalf("second run did not wait for the first (err=%v)", err)
	case <-time.After(2 * time.Second):
	}
	releaseFirst()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("second lock after release: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("second run did not proceed after the first released the lock")
	}
}
