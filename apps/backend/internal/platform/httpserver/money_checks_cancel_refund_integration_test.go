//go:build integration

// money_checks_cancel_refund_integration_test.go — money-checks audit,
// 2026-12, question 3: POST /v1/tickets/{id}/cancel with
// refund_mode=automatic creates the refund AFTER the cancellation committed
// (htickets/cancel.go:206). When that step fails the answer carries
// refund_task_failed=true. What is left behind, and does anything retry it?
//
// The failure is forced the way it happens in production: another refund of
// the same payment (the order-refund route, the refund engine, a second
// operator) takes the payment's refund lock and spends the budget while the
// cancellation is in flight, so insertAutomaticRefundTx refuses with
// errAutomaticRefundExceeds (cancel.go:405).
package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

func TestMoneyChecks_CancelAutomaticRefundTaskFailure_LeavesNoTrace(t *testing.T) {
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

	// Wait until the request is blocked on the refund lock, i.e. the
	// cancellation itself has committed and createAutomaticRefund runs.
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

	// The response: 200, the ticket cancelled, refund_task_failed.
	if r.status != http.StatusOK {
		t.Fatalf("cancel = %d %v; want 200", r.status, r.out)
	}
	if failed, _ := r.out["refund_task_failed"].(bool); !failed || r.out["refund"] != nil {
		t.Fatalf("refund_task_failed=%v refund=%v; want true and null", r.out["refund_task_failed"], r.out["refund"])
	}

	// What remains in the database.
	var status, mode string
	var refundID *uuid.UUID
	var refundDate *time.Time
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(refund_mode, ''), refund_id, refund_date FROM tickets WHERE id = $1`, ticket).
		Scan(&status, &mode, &refundID, &refundDate); err != nil {
		t.Fatal(err)
	}
	if status != "cancelled" || mode != "automatic" || refundID != nil || refundDate != nil {
		t.Fatalf("ticket %s mode %q refund_id %v refund_date %v; want cancelled/automatic with no refund", status, mode, refundID, refundDate)
	}
	if n := e.count(t, `SELECT count(*) FROM refunds WHERE cancelled_ticket_id = $1`, ticket); n != 0 {
		t.Fatalf("refunds naming the ticket = %d; want 0", n)
	}
	// Anything that could retry or surface the failed money task: a worker
	// job naming the ticket, an ops alert, an audit row of the failure.
	jobs := e.count(t, `SELECT count(*) FROM worker_jobs WHERE payload::text LIKE '%' || $1 || '%' AND job_type <> 'ticket.deliver'`, ticket.String())
	alerts := e.count(t, `SELECT count(*) FROM ops_alerts WHERE details::text LIKE '%' || $1 || '%' OR (title ILIKE '%refund%' AND last_seen_at > now() - interval '1 minute')`, ticket.String())
	failAudit := e.count(t, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action ILIKE '%refund%fail%'`, ticket.String())
	cancelAudit := e.count(t, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND metadata->>'refund_mode' = 'automatic'`, ticket.String())
	t.Logf("retry/alert traces: worker_jobs=%d ops_alerts=%d refund-failure audit=%d cancel audit with refund_mode=automatic=%d",
		jobs, alerts, failAudit, cancelAudit)
	if jobs != 0 || alerts != 0 || failAudit != 0 {
		t.Fatalf("a retry or alert trace exists (jobs %d, alerts %d, audit %d); the audit expected none — re-check the finding", jobs, alerts, failAudit)
	}

	t.Skip(fmt.Sprintf("DEFECT: when the post-commit automatic refund fails (cancel.go:206-212) the ticket stays "+
		"cancelled with refund_mode=automatic and refund_id NULL, and the ONLY traces are an ERROR log line "+
		"(cancel.go:208) and refund_task_failed in this one HTTP answer (admin-web tickets.tsx:1042 shows it once). "+
		"No worker job, sweep, watchdog check or alert retries or surfaces it (cancel audit rows: %d, which do not "+
		"say the refund failed). The buyer is owed the money until an operator notices and files POST /v1/refunds "+
		"by hand. In this run the budget was taken by a competing refund, so no money is lost here, but any other "+
		"error at that step (DB blip, scanned-ticket refusal at cancel.go:421) leaves the same silent state.", cancelAudit))
}
