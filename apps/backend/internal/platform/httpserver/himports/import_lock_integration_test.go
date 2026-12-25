//go:build integration

package himports

// An import next to another writer of the same event. Publishing and deleting
// lock the sessions and then write the events row, and so does a sale, through
// the trigger on sessions: an import must fit that order and must see what the
// other one wrote.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

// whileLocked starts the import while another transaction holds the sessions
// of the event, lets that transaction finish its work and answers the import.
func whileLocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, eventID uuid.UUID, send func() *httptest.ResponseRecorder, work ...string) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM sessions WHERE event_id = $1 ORDER BY id FOR NO KEY UPDATE`, eventID); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- send() }()
	select {
	case rec := <-done:
		t.Fatalf("the import did not wait: %d %s", rec.Code, rec.Body.String())
	case <-time.After(700 * time.Millisecond):
	}
	for _, q := range work {
		if _, err := tx.Exec(ctx, q, eventID); err != nil {
			t.Fatalf("the other transaction: %v", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("the import: %d %s", rec.Code, rec.Body.String())
		}
	case <-ctx.Done():
		t.Fatal("the import did not finish")
	}
}

const (
	writeEvent = `UPDATE events SET updated_at = now() WHERE id = $1`
	moveDates  = `UPDATE sessions SET start_at = start_at + interval '5 days', end_at = end_at + interval '5 days' WHERE event_id = $1`
)

// keepsTimes is a bundle for a stored session that leaves its times out.
func (f *bundle525Fixture) keepsTimes(sessionID uuid.UUID) bil24compat.ImportSessionRequest {
	p := f.payload()
	p.ExternalRef = ""
	p.ActionEvent = bil24compat.ImportSessionActionEvent{ArenaSessionID: sessionID.String(), Currency: p.ActionEvent.Currency}
	p.Venue = bil24compat.ImportSessionVenue{}
	return p
}

func TestImport_SessionsThenTheEvent(t *testing.T) {
	pool := import517Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newBundle525Handler(t, pool)

	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	rec, created := f.call(h, f.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	t.Run("a stored session", func(t *testing.T) {
		whileLocked(t, ctx, pool, created.EventID, func() *httptest.ResponseRecorder {
			rec, _ := f.call(h, f.keepsTimes(created.SessionID))
			return rec
		}, writeEvent)
	})
	t.Run("a new session of a stored event", func(t *testing.T) {
		whileLocked(t, ctx, pool, created.EventID, func() *httptest.ResponseRecorder {
			p := f.payload()
			p.ExternalRef += "-second"
			p.Action.ArenaEventID = created.EventID.String()
			p.ActionEvent.Day = "28.04.2026"
			rec, _ := f.call(h, p)
			return rec
		}, writeEvent)
	})

	b := newImport517Fixture(t, ctx, pool)
	defer b.cleanup()
	rec, stored := b.call(h, b.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create from another system: %d %s", rec.Code, rec.Body.String())
	}
	t.Run("a repeat from another system", func(t *testing.T) {
		whileLocked(t, ctx, pool, stored.EventID, func() *httptest.ResponseRecorder {
			rec, _ := b.call(h, b.payload())
			return rec
		}, writeEvent)
	})
}

// A sale checks its foreign keys against the session with a key share lock: an
// import that leaves the currency as it is does not wait for it.
func TestImport_DoesNotWaitForAForeignKeyCheck(t *testing.T) {
	pool := import517Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	beside := func(t *testing.T, eventID uuid.UUID, send func() *httptest.ResponseRecorder) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(ctx, `SELECT id FROM sessions WHERE event_id = $1 FOR KEY SHARE`, eventID); err != nil {
			t.Fatal(err)
		}
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- send() }()
		select {
		case rec := <-done:
			if rec.Code != http.StatusOK {
				t.Fatalf("the import: %d %s", rec.Code, rec.Body.String())
			}
		case <-time.After(10 * time.Second):
			_ = tx.Rollback(ctx)
			<-done
			t.Fatal("the import waited")
		}
	}
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	rec, created := f.call(h, f.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	t.Run("arena", func(t *testing.T) {
		beside(t, created.EventID, func() *httptest.ResponseRecorder {
			rec, _ := f.call(h, f.keepsTimes(created.SessionID))
			return rec
		})
	})
	b := newImport517Fixture(t, ctx, pool)
	defer b.cleanup()
	rec, stored := b.call(h, b.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create from another system: %d %s", rec.Code, rec.Body.String())
	}
	t.Run("another system", func(t *testing.T) {
		beside(t, stored.EventID, func() *httptest.ResponseRecorder {
			rec, _ := b.call(h, b.payload())
			return rec
		})
	})
}

// A move committed while the import waits is what the import keeps.
func TestImport_KeepsAMoveItWaitedFor(t *testing.T) {
	pool := import517Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h := newBundle525Handler(t, pool)
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	rec, created := f.call(h, f.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	before := readTimes(t, pool, created.SessionID)
	whileLocked(t, ctx, pool, created.EventID, func() *httptest.ResponseRecorder {
		rec, _ := f.call(h, f.keepsTimes(created.SessionID))
		return rec
	}, moveDates)
	after := readTimes(t, pool, created.SessionID)
	if want := before.Start.AddDate(0, 0, 5); !after.Start.Equal(want) || after.End.Sub(after.Start) != before.End.Sub(before.Start) || after.Changes != 0 {
		t.Fatalf("after = %+v, want the start %s", after, want)
	}
}
