//go:build integration

// hub_integration_test.go — the fan-out of the hint socket (migration 0232,
// spec 69 MA-16) against a migrated database: a journal note is announced
// only when its transaction commits, and the hub survives a lost LISTEN
// connection.
//
// Skips when DATABASE_URL is unset.
package scannerapp_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

func hubWait(s *scannerapp.Socket, d time.Duration) scannerapp.SocketEvents {
	select {
	case <-s.Wake():
		return s.Take()
	case <-time.After(d):
		return scannerapp.SocketEvents{}
	}
}

func TestHub_NotifiesOnlyCommittedJournalRows_AndSurvivesALostListener(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	dsn := os.Getenv("DATABASE_URL")
	h := scannerapp.NewHub(scannerapp.HubOptions{
		Debounce: 50 * time.Millisecond,
		Connect:  func(ctx context.Context) (*pgx.Conn, error) { return pgx.Connect(ctx, dsn) },
	})
	t.Cleanup(h.Close)

	date := uuid.New()
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM scanner_copy_journal WHERE session_id = $1`, date); err != nil {
			t.Logf("cleanup journal: %v", err)
		}
	})
	s, err := h.Register(ctx, scannerapp.Device{ID: uuid.New(), OrgID: uuid.New(), Kind: scannerapp.KindOrganizer})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	h.SetSessions(s, []uuid.UUID{date})

	note := func(commit bool) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := tx.Exec(ctx, `SELECT scanner_copy_journal_note($1, NULL)`, date); err != nil {
			t.Fatalf("note: %v", err)
		}
		// Not yet committed: nothing may be announced.
		if ev := hubWait(s, 300*time.Millisecond); len(ev.Sessions) != 0 {
			t.Fatalf("hint before the commit: %+v", ev)
		}
		if commit {
			err = tx.Commit(ctx)
		} else {
			err = tx.Rollback(ctx)
		}
		if err != nil {
			t.Fatalf("end tx: %v", err)
		}
	}

	note(false)
	if ev := hubWait(s, 500*time.Millisecond); len(ev.Sessions) != 0 {
		t.Fatalf("hint of a rolled back note: %+v", ev)
	}
	note(true)
	if ev := hubWait(s, 2*time.Second); len(ev.Sessions) != 1 || ev.Sessions[0] != date {
		t.Fatalf("committed note: %+v, want one hint of %s", ev, date)
	}

	// Kill the LISTEN connection: the hub reconnects, asks a recheck and
	// hints every date (notifications may have been lost meanwhile).
	var killed int
	if err := pool.QueryRow(ctx, `
		SELECT count(pg_terminate_backend(pid))
		FROM   pg_stat_activity
		WHERE  datname = current_database() AND query = 'LISTEN scanner_app' AND pid <> pg_backend_pid()`).Scan(&killed); err != nil {
		t.Fatalf("terminate listener: %v", err)
	}
	if killed == 0 {
		t.Fatal("no LISTEN connection found")
	}
	ev := hubWait(s, 10*time.Second)
	if !ev.Recheck || len(ev.Sessions) != 1 {
		t.Fatalf("after reconnect: %+v, want a recheck and the date", ev)
	}
	time.Sleep(100 * time.Millisecond)
	note(true)
	if ev := hubWait(s, 2*time.Second); len(ev.Sessions) != 1 || ev.Sessions[0] != date {
		t.Fatalf("note after reconnect: %+v", ev)
	}
}
