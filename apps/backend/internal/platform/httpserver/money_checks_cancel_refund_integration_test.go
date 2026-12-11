//go:build integration

// money_checks_cancel_refund_integration_test.go — money-checks audit,
// 2026-12, question 3: POST /v1/tickets/{id}/cancel with
// refund_mode=automatic. The cancellation and the refund row it owes are
// written in ONE transaction: the payment's refund lock is taken first, then
// the ticket is cancelled, then the refund is booked under the same lock. A
// cancellation that cannot book its refund is not committed at all, so a
// ticket is never left cancelled without the refund the operator asked for.
//
// The refusal is forced the way it happens in production: another refund of
// the same payment (the order-refund route, the refund engine, a second
// operator) holds the payment's refund lock and spends the budget while the
// cancellation is in flight.
package httpserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

func TestMoneyChecks_CancelAutomaticRefund_LockRaceRefusesTheWholeCancel(t *testing.T) {
	e := newScanEnv(t, "ticket.cancel", "refund.read")
	ctx := context.Background()
	pool := e.srv.pgxPool
	ticket := e.f.tickets[0]

	// The competing refund: holds the payment's refund lock and spends the
	// whole 5000 budget, uncommitted, so the cancel route's up-front check
	// (resolveAutomaticRefundTarget) still sees the full balance.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := refunds.LockPayment(ctx, tx, e.f.pay); err != nil {
		t.Fatal(err)
	}
	reason, by := "competing refund", "money-checks"
	if _, err := gen.New(tx).InsertRefund(ctx, e.f.pay, e.org, 5000, "EUR", &reason, &by); err != nil {
		t.Fatalf("competing refund: %v", err)
	}

	type result struct {
		status int
		out    map[string]any
	}
	done := make(chan result, 1)
	go func() {
		st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+ticket.String()+"/cancel", e.key,
			`{"reason":"money-checks","refund_mode":"automatic","refund_amount":2500}`)
		done <- result{st, out}
	}()

	// Wait until the request is blocked on the payment's refund lock.
	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting)
		if waiting > 0 {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("the cancel answered before reaching the refund lock: %d %v", r.status, r.out)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the cancel never waited on the payment's refund lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var r result
	select {
	case r = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the cancel did not answer after the competing refund committed")
	}
	t.Logf("cancel answer: %d %v", r.status, r.out)

	// The answer: 422, nothing cancelled.
	if r.status != http.StatusUnprocessableEntity || prom0113Code(r.out) != "ticket.refund_amount_exceeds_refundable" {
		t.Fatalf("cancel = %d %v; want 422 ticket.refund_amount_exceeds_refundable", r.status, r.out)
	}

	// What remains in the database: the ticket is still active, no refund
	// names it, and no cancellation event went out.
	var status string
	var refundID *uuid.UUID
	var refundDate *time.Time
	if err := pool.QueryRow(ctx, `SELECT status, refund_id, refund_date FROM tickets WHERE id = $1`, ticket).
		Scan(&status, &refundID, &refundDate); err != nil {
		t.Fatal(err)
	}
	if status != "active" || refundID != nil || refundDate != nil {
		t.Fatalf("ticket %s refund_id %v refund_date %v; want active with no refund", status, refundID, refundDate)
	}
	if n := e.count(t, `SELECT count(*) FROM refunds WHERE cancelled_ticket_id = $1`, ticket); n != 0 {
		t.Fatalf("refunds naming the ticket = %d; want 0", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'v1.ticket.cancelled'`, ticket.String()); n != 0 {
		t.Fatalf("v1.ticket.cancelled events = %d; want 0", n)
	}
	if n := e.count(t, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action = 'v1.ticket.cancel'`, ticket.String()); n != 0 {
		t.Fatalf("cancel audit rows = %d; want 0", n)
	}
}

func TestMoneyChecks_CancelAutomaticRefund_CancelsAndBooksTheRefundTogether(t *testing.T) {
	e := newScanEnv(t, "ticket.cancel", "refund.read")
	ctx := context.Background()
	pool := e.srv.pgxPool
	ticket := e.f.tickets[1]

	st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+ticket.String()+"/cancel", e.key,
		`{"reason":"money-checks","refund_mode":"automatic","refund_amount":2500}`)
	if st != http.StatusOK {
		t.Fatalf("cancel = %d %v; want 200", st, out)
	}
	if failed, _ := out["refund_task_failed"].(bool); failed {
		t.Fatalf("refund_task_failed = true; want false: %v", out)
	}
	summary, _ := out["refund"].(map[string]any)
	if summary == nil {
		t.Fatalf("refund = null; want the booked refund: %v", out)
	}
	refundID, err := uuid.Parse(summary["id"].(string))
	if err != nil {
		t.Fatalf("refund id: %v", err)
	}

	var status, mode string
	var linked *uuid.UUID
	var price *int64
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(refund_mode, ''), refund_id, refund_price FROM tickets WHERE id = $1`, ticket).
		Scan(&status, &mode, &linked, &price); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" || mode != "automatic" || linked == nil || *linked != refundID || price == nil || *price != 2500 {
		t.Fatalf("ticket %s mode %q refund_id %v price %v; want cancelled/automatic linked to %s for 2500", status, mode, linked, price, refundID)
	}
	var marker *uuid.UUID
	var amount int64
	if err := pool.QueryRow(ctx, `SELECT cancelled_ticket_id, amount FROM refunds WHERE id = $1`, refundID).Scan(&marker, &amount); err != nil {
		t.Fatal(err)
	}
	if marker == nil || *marker != ticket || amount != 2500 {
		t.Fatalf("refund marker %v amount %d; want %s and 2500", marker, amount, ticket)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'v1.ticket.cancelled'`, ticket.String()); n != 1 {
		t.Fatalf("v1.ticket.cancelled events = %d; want exactly 1", n)
	}
}
