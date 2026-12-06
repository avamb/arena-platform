//go:build integration

package httpserver

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// Test against a database migrated through 0238. The later 0239 mode guard
// rejects all mode changes first and would mask a failure in this check.
func TestScannerAppExitRevisionRejectsLateTriggerChange(t *testing.T) {
	e := newMA13Env(t)
	var laterGuard bool
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT EXISTS (
		SELECT 1 FROM pg_trigger WHERE tgrelid='sessions'::regclass
		AND tgname='scanner_block_unproven_mode_change' AND NOT tgisinternal
	)`).Scan(&laterGuard); err != nil {
		t.Fatal(err)
	}
	if laterGuard {
		t.Skip("requires migration head 0238 to isolate the 0237 final revision check")
	}
	f := e.fixture(t, "revision-final")
	t.Run("normal and no-op updates", func(t *testing.T) {
		tx, err := e.srv.pgxPool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		var first, second int64
		if err := tx.QueryRow(t.Context(), `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1 RETURNING scanner_exit_revision`, f.session).Scan(&first); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(t.Context(), `UPDATE sessions SET scan_exit_enabled = true WHERE id = $1 RETURNING scanner_exit_revision`, f.session).Scan(&second); err != nil {
			t.Fatal(err)
		}
		if first != 1 || second != first {
			t.Fatalf("normal/no-op revisions: first=%d second=%d", first, second)
		}
	})
	t.Run("late insert revision", func(t *testing.T) {
		tx, err := e.srv.pgxPool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		_, err = tx.Exec(t.Context(), `CREATE FUNCTION scanner_test_late_insert_revision() RETURNS trigger
			LANGUAGE plpgsql AS $$ BEGIN NEW.scanner_exit_revision := 9; RETURN NEW; END $$`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(t.Context(), `CREATE TRIGGER zz_scanner_test_late_insert_revision BEFORE INSERT ON sessions
			FOR EACH ROW EXECUTE FUNCTION scanner_test_late_insert_revision()`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(t.Context(), `INSERT INTO sessions
			(event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source)
			VALUES ($1, $2, now() + interval '20 days', now() + interval '20 days 2 hours', 100, 'EUR', 'override')`, f.event, f.venue)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Message != "scanner exit revision must start at zero" {
			t.Fatalf("late insert revision must be rejected by final guard: %v", err)
		}
	})
	for _, tc := range []struct {
		name, mutation string
	}{
		{"late mode", "NEW.scan_exit_enabled := NOT OLD.scan_exit_enabled"},
		{"late revision", "NEW.scanner_exit_revision := OLD.scanner_exit_revision + 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := e.srv.pgxPool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			_, err = tx.Exec(t.Context(), `CREATE FUNCTION scanner_test_late_mode_change() RETURNS trigger
				LANGUAGE plpgsql AS $$ BEGIN `+tc.mutation+`; RETURN NEW; END $$`)
			if err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(t.Context(), `CREATE TRIGGER zz_scanner_test_late_mode_change BEFORE UPDATE ON sessions
				FOR EACH ROW EXECUTE FUNCTION scanner_test_late_mode_change()`)
			if err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(t.Context(), `UPDATE sessions SET status = status WHERE id = $1`, f.session)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Message != "scanner exit revision does not match final mode" {
				t.Fatalf("late change must be rejected by final revision guard: %v", err)
			}
		})
	}
}
