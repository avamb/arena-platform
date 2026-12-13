//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Freeze the ticket query after Changes has read scope A. While it waits,
// commit scope A→B→A and move the ticket to B. One response must use a
// coherent snapshot even though the final scope fingerprint equals the first.
func TestScannerAppMA19_ChangesSectorABASnapshot(t *testing.T) {
	t.Setenv("SCANNER_SECTORS_ENABLED", "true")
	e := newMA15Env(t)
	f := e.fix(t, "ABA snapshot")
	version := ma19SectorFixture(t, e, f)
	owner := e.user(t, "ABA owner")
	e.member(t, owner, f.org, "org_admin")
	admin := e.token(t, owner)
	a := ma19SectorSession(f.session, version, `["west|opaque"]`)
	b := ma19SectorSession(f.session, version, `[""]`)
	pass, _ := e.createPass(t, f.org, admin, ma11PassBody("ABA", 2, a))
	_, token := e.moreDevice(t, f.org, uuid.MustParse(pass.ID), "ABA device")
	ticket, _ := e.sell(t, f.org, f.session, &f.tier, "snapshot")
	e.exec(t, `UPDATE tickets SET seat_key='opaque:one' WHERE id=$1`, ticket)
	feed := e.newFeed(t, token, f.session)
	if _, ok := feed.tickets[ticket.String()]; !ok {
		t.Fatal("ticket missing from initial scope A")
	}
	// This committed journal entry makes Changes read the ticket after its cursor.
	e.exec(t, `UPDATE tickets SET holder_name='ABA changed' WHERE id=$1`, ticket)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	var blocker int32
	if err = tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `LOCK TABLE tickets IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	type response struct {
		status int
		body   string
		err    error
	}
	done := make(chan response, 1)
	joined := false
	go func() {
		status, _, body, err := e.raw(http.MethodGet, changesPath(f.session, "after="+feed.cursor), token, "", "", "")
		done <- response{status, body, err}
	}()
	defer func() {
		_ = tx.Rollback(context.Background())
		if !joined {
			select {
			case <-done:
			case <-time.After(4 * time.Second):
				t.Error("changes did not finish after releasing lock")
			}
		}
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err = e.srv.pgxPool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity a WHERE $1=ANY(pg_blocking_pids(a.pid)) AND a.query ILIKE '%tickets t%')`, blocker).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case early := <-done:
			joined = true
			t.Fatalf("changes finished before ticket query blocked: %+v", early)
		case <-ctx.Done():
			t.Fatal("changes did not block on ticket query:", ctx.Err())
		case <-ticker.C:
		}
	}
	path := orgScanner(f.org) + "/passes/" + pass.ID
	for _, session := range []string{b, a} {
		e.want(t, http.StatusOK, "", http.MethodPatch, path, admin, `{"sessions":[`+session+`]}`)
	}
	if _, err = tx.Exec(ctx, `UPDATE tickets SET seat_key='opaque:two' WHERE id=$1`, ticket); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var result response
	select {
	case result = <-done:
		joined = true
	case <-ctx.Done():
		t.Fatal("changes did not finish:", ctx.Err())
	}
	if result.err != nil || result.status != http.StatusOK {
		t.Fatalf("changes HTTP %d: %s (%v)", result.status, result.body, result.err)
	}
	var changes ma15Changes
	if err = json.Unmarshal([]byte(result.body), &changes); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tk := range changes.Tickets {
		if tk.TicketID == ticket.String() {
			found = true
		}
	}
	if !found || strings.Contains(strings.Join(changes.RemovedTicketIDs, ","), ticket.String()) {
		t.Fatalf("response mixed scope A with newer ticket state: %s", result.body)
	}
	feed.cursor = changes.Cursor
	feed.until("post-snapshot removal", func() bool { return feed.removed[ticket.String()] })
}
