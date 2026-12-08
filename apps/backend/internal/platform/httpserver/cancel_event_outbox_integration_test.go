//go:build integration

// cancel_event_outbox_integration_test.go — the cancellation of a ticket and
// its v1.ticket.cancelled outbox event are written in ONE transaction. The
// scanning service learns that a ticket stopped admitting from that event,
// so a cancellation whose event cannot be written must not be committed.
//
// The outbox write is made to fail by a BEFORE INSERT trigger that refuses
// only this ticket's v1.ticket.cancelled row.
package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCancelTicket_EventAndCancellationCommitTogether(t *testing.T) {
	e := newScanEnv(t, "ticket.cancel")
	ctx := context.Background()
	pool := e.srv.pgxPool
	ticket := e.f.tickets[0]

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	fn, trg := "test_refuse_cancel_event_"+suffix, "test_refuse_cancel_event_"+suffix
	e.exec(t, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $f$
		BEGIN
			IF NEW.event_type = 'v1.ticket.cancelled' AND NEW.aggregate_id::text = '%s' THEN
				RAISE EXCEPTION 'test: the outbox refuses this event';
			END IF;
			RETURN NEW;
		END $f$`, fn, ticket))
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		c := context.Background()
		_, _ = pool.Exec(c, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON outbox_events`, trg))
		_, _ = pool.Exec(c, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn))
	}
	t.Cleanup(drop)
	e.exec(t, fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON outbox_events FOR EACH ROW EXECUTE FUNCTION %s()`, trg, fn))

	body := `{"reason":"outbox check","refund_mode":"none"}`
	st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+ticket.String()+"/cancel", e.key, body)
	t.Logf("cancel with a failing outbox: %d %v", st, out)
	if st == http.StatusOK {
		t.Fatalf("cancel = 200 while its event could not be written; want a failure")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM tickets WHERE id = $1`, ticket).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "active" {
		t.Fatalf("ticket status = %s after a failed event write; want active", status)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'v1.ticket.cancelled'`, ticket.String()); n != 0 {
		t.Fatalf("v1.ticket.cancelled events = %d; want 0", n)
	}

	// The outbox works again: the same cancel commits with exactly one event.
	drop()
	st, out = e.pf.do(t, http.MethodPost, "/v1/tickets/"+ticket.String()+"/cancel", e.key, body)
	if st != http.StatusOK {
		t.Fatalf("cancel = %d %v; want 200", st, out)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM tickets WHERE id = $1`, ticket).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" {
		t.Fatalf("ticket status = %s; want cancelled", status)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'v1.ticket.cancelled'`, ticket.String()); n != 1 {
		t.Fatalf("v1.ticket.cancelled events = %d; want exactly 1", n)
	}
}
