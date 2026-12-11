//go:build integration

package httpserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestScannerAppMA1C_TicketMessageIsolation(t *testing.T) {
	e := newMA17Env(t)
	a, b := e.fixture(t, "A"), e.fixture(t, "B")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	token := e.token(t, owner)
	ticket, _ := e.ticket(t, b.org, b.session, b.tier, "Guest")
	path := "/v1/organizations/" + a.org.String() + "/tickets/" + ticket.String() + "/scanner-message"
	e.want(t, http.StatusNotFound, "", http.MethodGet, path, token, "")
	e.want(t, http.StatusNotFound, "", http.MethodPut, path, token, `{"message":"private"}`)
	var msg *string
	if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT scanner_message FROM tickets WHERE id=$1`, ticket).Scan(&msg); err != nil || msg != nil {
		t.Fatalf("foreign ticket message changed: %v, %v", msg, err)
	}
}

func TestScannerAppMA1C_OrderFallbackAndConcurrentAssignment(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "order")
	owner := e.user(t, "owner")
	e.member(t, owner, f.org, "org_admin")
	token := e.token(t, owner)
	_, device := e.organizerDevice(t, f.org, owner)
	ticket, _ := e.sell(t, f.org, f.session, &f.tier, "Guest")
	channel, reservation, checkout, order := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	e.exec(t, `INSERT INTO sales_channels (id,org_id,name,payment_mode) VALUES ($1,$2,'MA1C','merchant_of_record')`, channel, f.org)
	e.exec(t, `INSERT INTO reservations (id,org_id,channel_id,session_id,quantity,state,expires_at) VALUES ($1,$2,$3,$4,1,'converted',now()+interval '1 hour')`, reservation, f.org, channel, f.session)
	e.exec(t, `INSERT INTO checkout_sessions (id,org_id,channel_id,reservation_id,state) VALUES ($1,$2,$3,$4,'completed')`, checkout, f.org, channel, reservation)
	e.exec(t, `INSERT INTO orders (id,org_id,channel_id,event_id,session_id,checkout_session_id,reservation_id,source,status,currency,subtotal,discount,charge,total) VALUES ($1,$2,$3,$4,$5,$6,$7,'public_feed','paid','EUR',0,0,0,0)`, order, f.org, channel, f.event, f.session, checkout, reservation)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = e.srv.pgxPool.Exec(ctx, `UPDATE tickets SET order_id=NULL WHERE order_id=$1`, order)
		_, _ = e.srv.pgxPool.Exec(ctx, `DELETE FROM orders WHERE id=$1`, order)
		_, _ = e.srv.pgxPool.Exec(ctx, `DELETE FROM checkout_sessions WHERE id=$1`, checkout)
		_, _ = e.srv.pgxPool.Exec(ctx, `DELETE FROM reservations WHERE id=$1`, reservation)
		_, _ = e.srv.pgxPool.Exec(ctx, `DELETE FROM sales_channels WHERE id=$1`, channel)
	})
	// An actual INSERT has no visible ticket row for an order-first reissue
	// to lock, so it waits for an order update instead of returning 55P03.
	insertTx, err := e.srv.pgxPool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer insertTx.Rollback(context.Background())
	if _, err = insertTx.Exec(context.Background(), `UPDATE orders SET scanner_message='during insert' WHERE id=$1`, order); err != nil {
		t.Fatal(err)
	}
	insertCtx, cancelInsert := context.WithTimeout(context.Background(), 15*time.Second)
	insertDone := make(chan error, 1)
	insertWorkerDone := make(chan struct{})
	newTicket := uuid.New()
	e.tickets = append(e.tickets, newTicket)
	defer func() {
		cancelInsert()
		_ = insertTx.Rollback(context.Background())
		select {
		case <-insertWorkerDone:
		case <-time.After(5 * time.Second):
			t.Error("insert worker did not stop")
		}
	}()
	go func() {
		defer close(insertWorkerDone)
		_, err := e.srv.pgxPool.Exec(insertCtx, `INSERT INTO tickets (id,session_id,tier_id,status,complimentary_issuance_id,order_id,ordinal) SELECT $1,session_id,tier_id,'active',complimentary_issuance_id,$2,42 FROM tickets WHERE id=$3`, newTicket, order, ticket)
		insertDone <- err
	}()
	select {
	case err := <-insertDone:
		t.Fatalf("insert did not wait for note update: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err = insertTx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-insertDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("insert did not resume")
	}
	path := "/v1/organizations/" + f.org.String() + "/orders/" + order.String() + "/scanner-message"
	other := e.org(t, "other")
	e.member(t, owner, other, "org_admin")
	foreignPath := "/v1/organizations/" + other.String() + "/orders/" + order.String() + "/scanner-message"
	e.want(t, http.StatusNotFound, "", http.MethodGet, foreignPath, token, "")
	e.want(t, http.StatusNotFound, "", http.MethodPut, foreignPath, token, `{"message":"foreign"}`)
	e.want(t, http.StatusNoContent, "", http.MethodPut, path, token, `{"message":"order note"}`)
	e.exec(t, `UPDATE tickets SET order_id=$1 WHERE id=$2`, order, ticket)
	body := e.want(t, http.StatusOK, "", http.MethodGet, copyPath(f.session, ""), device, "")
	if !strings.Contains(body, `"message":"order note"`) {
		t.Fatalf("order fallback missing: %s", body)
	}
	ticketPath := "/v1/organizations/" + f.org.String() + "/tickets/" + ticket.String() + "/scanner-message"
	e.want(t, http.StatusNoContent, "", http.MethodPut, ticketPath, token, `{"message":"ticket note"}`)
	body = e.want(t, http.StatusOK, "", http.MethodGet, copyPath(f.session, ""), device, "")
	if !strings.Contains(body, `"message":"ticket note"`) {
		t.Fatalf("ticket override missing: %s", body)
	}
	e.want(t, http.StatusNoContent, "", http.MethodPut, ticketPath, token, `{"message":null}`)
	body = e.want(t, http.StatusOK, "", http.MethodGet, copyPath(f.session, ""), device, "")
	if !strings.Contains(body, `"message":"order note"`) {
		t.Fatalf("fallback after clear missing: %s", body)
	}

	// An assignment that starts after the order lock waits for the update;
	// once it commits, the assignment itself journals the ticket.
	e.exec(t, `UPDATE tickets SET order_id=NULL WHERE id=$1`, ticket)
	journalBeforeAssignment := e.count(t, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id=$1`, ticket)
	ctx := context.Background()
	tx, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `UPDATE orders SET scanner_message='updated note' WHERE id=$1`, order); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	assignDone := make(chan struct{})
	assignCtx, cancelAssign := context.WithCancel(ctx)
	defer func() {
		cancelAssign()
		_ = tx.Rollback(context.Background())
		select {
		case <-assignDone:
		case <-time.After(5 * time.Second):
			t.Error("ticket assignment worker did not stop")
		}
	}()
	go func() {
		defer close(assignDone)
		_, err := e.srv.pgxPool.Exec(assignCtx, `UPDATE tickets SET order_id=$1 WHERE id=$2`, order, ticket)
		done <- err
	}()
	select {
	case err := <-done:
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("assignment should fail fast with lock unavailable: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("assignment did not fail fast")
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE tickets SET order_id=$1 WHERE id=$2`, order, ticket)
	if got := e.count(t, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id=$1`, ticket); got <= journalBeforeAssignment {
		t.Fatalf("concurrent assignment did not journal ticket: %d <= %d", got, journalBeforeAssignment)
	}
	body = e.want(t, http.StatusOK, "", http.MethodGet, copyPath(f.session, ""), device, "")
	if !strings.Contains(body, `"message":"updated note"`) {
		t.Fatalf("concurrent assignment missed message: %s", body)
	}

	// An order update started while the move is open must wait; the cursor may
	// observe the old message after the move commits and before the update does.
	page, _ := e.copyPage(t, device, f.session2, "")
	move, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer move.Rollback(ctx)
	if _, err = move.Exec(ctx, `UPDATE tickets SET session_id=$2,tier_id=$3 WHERE id=$1`, ticket, f.session2, f.tier2); err != nil {
		t.Fatal(err)
	}
	updated := make(chan error, 1)
	commitOrder := make(chan struct{})
	orderDone := make(chan error, 1)
	workerDone := make(chan struct{})
	workerCtx, cancelWorker := context.WithCancel(ctx)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(commitOrder) }) }
	defer func() {
		cancelWorker()
		_ = move.Rollback(context.Background())
		release()
		select {
		case <-workerDone:
		case <-time.After(5 * time.Second):
			t.Error("order update worker did not stop")
		}
	}()
	go func() {
		defer close(workerDone)
		tx, err := e.srv.pgxPool.Begin(workerCtx)
		if err != nil {
			updated <- err
			return
		}
		defer tx.Rollback(context.Background())
		if _, err = tx.Exec(workerCtx, `SELECT id FROM orders WHERE id=$1 FOR UPDATE`, order); err == nil {
			_, err = tx.Exec(workerCtx, `UPDATE orders SET scanner_message='moved note' WHERE id=$1`, order)
		}
		updated <- err
		if err != nil {
			return
		}
		select {
		case <-commitOrder:
			orderDone <- tx.Commit(workerCtx)
		case <-workerCtx.Done():
		}
	}()
	select {
	case err := <-updated:
		t.Fatalf("order update did not wait for move: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err = move.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-updated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("order update remained blocked")
	}
	beforeBody := e.want(t, http.StatusOK, "", http.MethodGet, changesPath(f.session2, "after="+page.Cursor), device, "")
	var before ma15Changes
	ma11Decode(t, beforeBody, &before)
	if !strings.Contains(beforeBody, `"message":"updated note"`) {
		t.Fatalf("cursor did not see moved ticket with old message: %s", beforeBody)
	}
	release()
	select {
	case err = <-orderDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("order update commit did not complete")
	}
	deadline := time.Now().Add(20 * time.Second)
	cursor := before.Cursor
	for {
		body = e.want(t, http.StatusOK, "", http.MethodGet, changesPath(f.session2, "after="+cursor), device, "")
		var changes ma15Changes
		ma11Decode(t, body, &changes)
		if strings.Contains(body, `"message":"moved note"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cursor skipped moved ticket: %s", body)
		}
		cursor = changes.Cursor
		time.Sleep(50 * time.Millisecond)
	}
	// Reissue takes order then ticket. A concurrent move already owns the
	// ticket before its trigger sees the order: it must fail rather than
	// wait in the reverse order, so reissue can lock the ticket and finish.
	reissue, err := e.srv.pgxPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reissue.Rollback(ctx)
	if _, err = reissue.Exec(ctx, `SELECT id FROM orders WHERE id=$1 FOR UPDATE`, order); err != nil {
		t.Fatal(err)
	}
	_, err = e.srv.pgxPool.Exec(ctx, `UPDATE tickets SET session_id=$2,tier_id=$3 WHERE id=$1`, ticket, f.session, f.tier)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("move must fail fast rather than deadlock with reissue: %v", err)
	}
	if _, err = reissue.Exec(ctx, `SELECT id FROM tickets WHERE id=$1 FOR UPDATE`, ticket); err != nil {
		t.Fatal(err)
	}
	if err = reissue.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	beforeRetry := e.count(t, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id=$1`, ticket)
	e.exec(t, `UPDATE tickets SET session_id=$2,tier_id=$3 WHERE id=$1`, ticket, f.session, f.tier)
	if got := e.count(t, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id=$1`, ticket); got <= beforeRetry {
		t.Fatalf("retried move was not journaled: %d <= %d", got, beforeRetry)
	}
}

func TestScannerAppMA1C_RestrictedGateAndReplay(t *testing.T) {
	e := newMA15Env(t)
	f := e.fix(t, "scope")
	ticket, code := e.sell(t, f.org, f.session, &f.tier, "Guest")
	e.exec(t, `UPDATE tickets SET scanner_message='private message' WHERE id=$1`, ticket)
	pass, _, token := e.tierPass(t, f.org, f.session, []uuid.UUID{f.tier}, false)
	record := ma13Entry(f.session, code)
	first := e.one(t, token, record)
	if first.Ticket["message"] != "private message" {
		t.Fatalf("allowed message missing: %+v", first.Ticket)
	}
	e.exec(t, `DELETE FROM scanner_pass_tiers WHERE pass_id=$1 AND session_id=$2`, pass, f.session)
	e.exec(t, `INSERT INTO scanner_pass_tiers (pass_id, session_id, tier_id) VALUES ($1,$2,$3)`, pass, f.session, f.tierB)
	replay := e.one(t, token, record)
	if replay.Ticket["message"] != nil {
		t.Fatalf("replay leaked message: %+v", replay.Ticket)
	}
	wrong := e.one(t, token, ma13Entry(f.session, code))
	if wrong.Ticket["message"] != nil {
		t.Fatalf("wrong gate leaked message: %+v", wrong.Ticket)
	}
	e.exec(t, `DELETE FROM scanner_pass_tiers WHERE pass_id=$1 AND session_id=$2`, pass, f.session)
	e.exec(t, `INSERT INTO scanner_pass_tiers (pass_id, session_id, tier_id) VALUES ($1,$2,$3)`, pass, f.session, f.tier)
	e.exec(t, `UPDATE scanner_passes SET revoked_at=now() WHERE id=$1`, pass)
	closedReplay := e.one(t, token, record)
	if closedReplay.Ticket["message"] != nil {
		t.Fatalf("upload-only replay leaked message: %+v", closedReplay.Ticket)
	}
}

func TestScannerAppMA1C_InconsistentOwnerHidesMessage(t *testing.T) {
	e := newMA15Env(t)
	a, b := e.fix(t, "A"), e.fix(t, "B")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	token := e.token(t, owner)
	_, device := e.organizerDevice(t, a.org, owner)
	ticket, code := e.sell(t, a.org, a.session, &a.tier, "Guest")
	e.exec(t, `UPDATE tickets SET scanner_message='owner private' WHERE id=$1`, ticket)
	e.exec(t, `UPDATE complimentary_issuances SET org_id=$1 WHERE id=(SELECT complimentary_issuance_id FROM tickets WHERE id=$2)`, b.org, ticket)
	t.Cleanup(func() {
		_, _ = e.srv.pgxPool.Exec(context.Background(), `UPDATE complimentary_issuances SET org_id=$1 WHERE id=(SELECT complimentary_issuance_id FROM tickets WHERE id=$2)`, a.org, ticket)
	})
	path := "/v1/organizations/" + a.org.String() + "/tickets/" + ticket.String() + "/scanner-message"
	e.want(t, http.StatusNotFound, "", http.MethodGet, path, token, "")
	e.want(t, http.StatusNotFound, "", http.MethodPut, path, token, `{"message":"overwrite"}`)
	body := e.want(t, http.StatusOK, "", http.MethodGet, copyPath(a.session, ""), device, "")
	if strings.Contains(body, "owner private") {
		t.Fatal("copy exposed inconsistent owner's message")
	}
	result := e.one(t, device, ma13Entry(a.session, code))
	if result.Ticket["message"] != nil {
		t.Fatalf("scan exposed inconsistent owner's message: %+v", result.Ticket)
	}
}

func TestScannerAppMA1C_MessageDeliveredAndJournaled(t *testing.T) {
	e := newMA17Env(t)
	a := e.fixture(t, "A")
	owner := e.user(t, "owner")
	e.member(t, owner, a.org, "org_admin")
	token := e.token(t, owner)
	_, device := e.organizerDevice(t, a.org, owner)
	ticket, code := e.ticket(t, a.org, a.session, a.tier, "Guest")
	before := e.count(t, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id=$1`, ticket)
	path := "/v1/organizations/" + a.org.String() + "/tickets/" + ticket.String() + "/scanner-message"
	e.want(t, http.StatusBadRequest, "", http.MethodPut, path, token, `{}`)
	e.want(t, http.StatusBadRequest, "", http.MethodPut, path, token, `{"message":"a\u0000b"}`)
	e.want(t, http.StatusBadRequest, "", http.MethodPut, path, token, `{"message":"`+strings.Repeat("я", 501)+`"}`)
	e.want(t, http.StatusNoContent, "", http.MethodPut, path, token, `{"message":"Use side entrance"}`)
	if got := e.count(t, `SELECT count(*) FROM scanner_copy_journal WHERE ticket_id=$1`, ticket); got <= before {
		t.Fatalf("journal not updated: %d <= %d", got, before)
	}
	body := e.want(t, http.StatusOK, "", http.MethodGet, copyPath(a.session, ""), device, "")
	if !strings.Contains(body, `"message":"Use side entrance"`) {
		t.Fatalf("copy did not carry message: %s", body)
	}
	result := e.one(t, device, ma13Entry(a.session, code))
	if result.Ticket["message"] != "Use side entrance" {
		t.Fatalf("scan did not carry message: %+v", result.Ticket)
	}
	e.want(t, http.StatusNoContent, "", http.MethodPut, path, token, `{"message":null}`)
	body = e.want(t, http.StatusOK, "", http.MethodGet, path, token, "")
	if !strings.Contains(body, `"message":null`) {
		t.Fatalf("message not cleared: %s", body)
	}
}
