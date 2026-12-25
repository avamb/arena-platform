//go:build integration

package himports

// An import of an existing session next to the two other orders in which the
// rows of an event are locked: the event and then the session (publishing), and
// the session and then the event (a sale, through the trigger on sessions).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

func TestEventBundle_LocksFitTheOtherWriters(t *testing.T) {
	pool := import517Pool(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	f := newBundle525Fixture(t, ctx, pool)
	defer f.cleanup()
	h := newBundle525Handler(t, pool)
	rec, created := f.call(h, f.payload())
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	const event = `SELECT 1 FROM events WHERE id = $1 FOR UPDATE`
	const session = `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`
	const sale = `UPDATE sessions SET seat_status_version = seat_status_version + 1 WHERE id = $1`
	for name, c := range map[string]struct {
		first, second     string
		firstID, secondID uuid.UUID
	}{
		"the event, then the session": {event, session, created.EventID, created.SessionID},
		"the session, then the event": {session, sale, created.SessionID, created.SessionID},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, c.first, c.firstID); err != nil {
				t.Fatal(err)
			}
			p := f.payload()
			p.ExternalRef = ""
			p.ActionEvent = bil24compat.ImportSessionActionEvent{ArenaSessionID: created.SessionID.String(), Currency: p.ActionEvent.Currency}
			p.Venue = bil24compat.ImportSessionVenue{}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				rec, _ := f.call(h, p)
				done <- rec
			}()
			// The import has reached the busy row.
			select {
			case rec := <-done:
				t.Fatalf("the import did not wait: %d %s", rec.Code, rec.Body.String())
			case <-time.After(700 * time.Millisecond):
			}
			if _, err := tx.Exec(ctx, c.second, c.secondID); err != nil {
				t.Fatalf("the other transaction: %v", err)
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
		})
	}
}
