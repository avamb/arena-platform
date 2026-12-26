//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/migrations"
)

// A payment writes its date, whose trigger writes the event, and then
// late_payments. Migration 0266 alters events and late_payments, so in both
// directions it must take events first. The whole body of the file runs
// against small tables of its own schema while such a payment is open.
func TestLatePaymentDateCancelled0266_LockOrder(t *testing.T) {
	raw, err := migrations.FS.ReadFile("sql/0266_late_payment_date_cancelled.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(raw), "-- +goose Up")
	up, down, found := strings.Cut(body, "-- +goose Down")
	if !found {
		t.Fatal("0266 has no Down section")
	}

	payment, migration, observer := connectDB(t), connectDB(t), connectDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	schema := pgx.Identifier{"late_lock_" + uuid.NewString()}.Sanitize()
	run := func(conn *pgx.Conn, sql string) error {
		_, err := conn.PgConn().Exec(ctx, sql).ReadAll()
		return err
	}
	must := func(conn *pgx.Conn, sql string) {
		t.Helper()
		if err := run(conn, sql); err != nil {
			t.Fatal(err)
		}
	}
	must(observer, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = payment.Exec(c, "ROLLBACK")
		_, _ = migration.Exec(c, "ROLLBACK")
		if _, err := observer.Exec(c, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop the schema: %v", err)
		}
	})
	must(payment, "SET search_path TO "+schema)
	must(migration, "SET search_path TO "+schema)
	must(payment, `
		CREATE TABLE events (id int PRIMARY KEY, touched int NOT NULL DEFAULT 0);
		CREATE TABLE sessions (id int PRIMARY KEY, event_id int NOT NULL, version int NOT NULL DEFAULT 0);
		CREATE TABLE late_payments (
			order_id int,
			late_case text NOT NULL CONSTRAINT late_payments_case_check CHECK (late_case <> ''),
			outcome text NOT NULL CONSTRAINT late_payments_outcome_check CHECK (outcome <> ''));
		CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN UPDATE events SET touched = touched + 1 WHERE id = NEW.event_id; RETURN NULL; END $$;
		CREATE TRIGGER touch AFTER UPDATE ON sessions FOR EACH ROW EXECUTE FUNCTION touch();
		INSERT INTO events (id) VALUES (1);
		INSERT INTO sessions (id, event_id) VALUES (1, 1);`)

	pid := migration.PgConn().PID()
	for _, direction := range []struct{ name, sql string }{{"Up", up}, {"Down", down}} {
		must(payment, "BEGIN; UPDATE sessions SET version = version + 1 WHERE id = 1")
		done := make(chan error, 1)
		go func() { done <- run(migration, "BEGIN;"+direction.sql+";COMMIT") }()
		for waits := false; !waits; {
			if err := observer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE pid = $1 AND wait_event_type = 'Lock')`, pid).Scan(&waits); err != nil {
				t.Fatalf("%s does not wait for the payment: %v", direction.name, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := run(payment, "INSERT INTO late_payments (order_id, late_case, outcome) VALUES (1, 'after_window', 'operator_review'); COMMIT"); err != nil {
			t.Errorf("%s: the payment failed: %v", direction.name, err)
			_ = run(payment, "ROLLBACK")
		}
		if err := <-done; err != nil {
			t.Fatalf("%s: the migration failed: %v", direction.name, err)
		}
	}
}
