//go:build integration

// hub_integration_test.go — the hint hub (spec 69 MA-16) against a migrated
// database: the journal poller hints a date once the transaction that wrote
// its row ENDED, a row with a lower xid committed later is not skipped, a
// rolled back row is never hinted, and the LISTEN connection of the rare
// writes (0233) survives being killed.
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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// hubCollect gathers what a socket is told for d.
func hubCollect(s *scannerapp.Socket, d time.Duration) (map[uuid.UUID]int, bool) {
	got := map[uuid.UUID]int{}
	recheck := false
	deadline := time.After(d)
	for {
		select {
		case <-s.Wake():
			ev := s.Take()
			for _, id := range ev.Sessions {
				got[id]++
			}
			recheck = recheck || ev.Recheck
		case <-deadline:
			return got, recheck
		}
	}
}

func newLiveHub(t *testing.T, pool *pgxpool.Pool) *scannerapp.Hub {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	h := scannerapp.NewHub(scannerapp.HubOptions{
		Journal:      pool,
		PollEvery:    100 * time.Millisecond,
		Debounce:     50 * time.Millisecond,
		ResyncSpread: 200 * time.Millisecond,
		Connect:      func(ctx context.Context) (*pgx.Conn, error) { return pgx.Connect(ctx, dsn) },
	})
	t.Cleanup(h.Close)
	return h
}

func journalNote(t *testing.T, pool *pgxpool.Pool, session uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(context.Background(), `SELECT scanner_copy_journal_note($1, NULL)`, session); err != nil {
		t.Fatalf("note: %v", err)
	}
	return tx
}

func TestHub_LateCommittedLowerXidIsHinted(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	h := newLiveHub(t, pool)
	early, late, rolled := uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM scanner_copy_journal WHERE session_id = ANY($1)`,
			[]uuid.UUID{early, late, rolled}); err != nil {
			t.Logf("cleanup journal: %v", err)
		}
	})
	s, err := h.Register(ctx, scannerapp.Device{ID: uuid.New(), OrgID: uuid.New(), Kind: scannerapp.KindOrganizer})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	h.SetSessions(s, []uuid.UUID{early, late, rolled})

	// A writes first (lower id and xid) and stays open; B writes later and
	// commits first.
	a := journalNote(t, pool, early)
	b := journalNote(t, pool, late)
	if err := b.Commit(ctx); err != nil {
		t.Fatalf("commit B: %v", err)
	}
	// While A is open nothing past A's xid is final: no hint yet (the change
	// route could not return B's row either).
	if got, _ := hubCollect(s, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("hints while an older transaction is open: %v", got)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatalf("commit A: %v", err)
	}
	got, _ := hubCollect(s, 2*time.Second)
	if got[early] == 0 || got[late] == 0 {
		t.Fatalf("after both commits: %v, want both %s and %s", got, early, late)
	}

	// A rolled back row is never hinted.
	c := journalNote(t, pool, rolled)
	if err := c.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got, _ := hubCollect(s, time.Second); got[rolled] != 0 {
		t.Fatalf("hint of a rolled back row: %v", got)
	}
}

func TestHub_ListenerSurvivesALostConnection(t *testing.T) {
	pool := livePool(t)
	ctx := context.Background()
	h := newLiveHub(t, pool)
	dev := uuid.New()
	s, err := h.Register(ctx, scannerapp.Device{ID: dev, OrgID: uuid.New(), Kind: scannerapp.KindOrganizer})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	notify := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `SELECT pg_notify('scanner_app', $1)`, "d:"+dev.String()); err != nil {
			t.Fatalf("notify: %v", err)
		}
	}
	notify()
	if _, recheck := hubCollect(s, 2*time.Second); !recheck {
		t.Fatal("device notification did not ask a recheck")
	}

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
	// The reconnect asks every socket to re-check (notifications were lost).
	if _, recheck := hubCollect(s, 5*time.Second); !recheck {
		t.Fatal("no recheck after the reconnect")
	}
	notify()
	if _, recheck := hubCollect(s, 2*time.Second); !recheck {
		t.Fatal("device notification after the reconnect did not ask a recheck")
	}
}
