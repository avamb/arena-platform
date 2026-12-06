//go:build integration

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
)

func TestScannerSectors0236LockPreflight(t *testing.T) {
	raw, err := migrations.FS.ReadFile("sql/0235_scanner_pass_sectors.sql")
	if err != nil {
		t.Fatal(err)
	}

	blockerConn, migrationConn := connectDB(t), connectDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	schema := pgx.Identifier{"sector_lock_" + uuid.NewString()}.Sanitize()
	if _, err := blockerConn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create lock fixture schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := blockerConn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop lock fixture schema: %v", err)
		}
	})
	upTables := []string{"scanner_pass_sessions", "seating_plan_versions", "tickets", "session_seats"}
	downTables := append([]string{"scanner_passes", "scanner_devices"}, upTables...)
	for _, table := range downTables {
		if _, err := blockerConn.Exec(ctx, "CREATE TABLE "+schema+"."+pgx.Identifier{table}.Sanitize()+" (id integer)"); err != nil {
			t.Fatalf("create lock fixture %s: %v", table, err)
		}
	}

	for _, direction := range []struct {
		name   string
		tables []string
	}{{"Up", upTables}, {"Down", downTables}} {
		t.Run(direction.name, func(t *testing.T) {
			prefix := scannerSectorsLockPrefix(t, string(raw), direction.name)
			if err := runScannerSectorsLockPrefix(ctx, migrationConn, schema, prefix); err != nil {
				t.Fatalf("uncontended guard: %v", err)
			}
			for _, table := range direction.tables {
				t.Run(table, func(t *testing.T) {
					holder, err := blockerConn.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer holder.Rollback(context.Background())
					// A reader requires the guard to take AccessExclusive.
					// For the writer-only Up guards, hold a writer's lock.
					mode := "ACCESS SHARE"
					if direction.name == "Up" && table != "scanner_pass_sessions" {
						mode = "ROW EXCLUSIVE"
					}
					if _, err := holder.Exec(ctx, "LOCK TABLE "+schema+"."+pgx.Identifier{table}.Sanitize()+" IN "+mode+" MODE"); err != nil {
						t.Fatal(err)
					}
					err = runScannerSectorsLockPrefix(ctx, migrationConn, schema, prefix)
					var pgErr *pgconn.PgError
					if !errors.As(err, &pgErr) || pgErr.Code != "55P03" ||
						!strings.Contains(pgErr.Message, fmt.Sprintf("could not obtain lock on relation %q", table)) {
						t.Fatalf("guard must reject busy %s with NOWAIT (55P03), got %v", table, err)
					}
				})
			}
		})
	}
}

// scannerSectorsLockPrefix reads only the guards before the first schema or
// data mutation. The test never executes the migration body.
func scannerSectorsLockPrefix(t *testing.T, sql, direction string) []string {
	t.Helper()
	_, block, found := strings.Cut(sql, "-- +goose "+direction)
	if !found {
		t.Fatalf("0235 has no %s section", direction)
	}
	var statements []string
	var pending strings.Builder
	for _, line := range strings.Split(block, "\n") {
		line, _, _ = strings.Cut(line, "--")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if pending.Len() == 0 && !strings.HasPrefix(line, "SET LOCAL ") && !strings.HasPrefix(line, "LOCK TABLE ") {
			break
		}
		pending.WriteString(line)
		if strings.HasSuffix(line, ";") {
			statements = append(statements, pending.String())
			pending.Reset()
		} else {
			pending.WriteByte(' ')
		}
	}
	if pending.Len() != 0 {
		t.Fatalf("unterminated %s guard", direction)
	}
	return statements
}

func runScannerSectorsLockPrefix(ctx context.Context, conn *pgx.Conn, schema string, prefix []string) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+schema); err != nil {
		return err
	}
	// A missing NOWAIT fails as statement timeout, distinct from 55P03.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '2s'"); err != nil {
		return err
	}
	for _, statement := range prefix {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
