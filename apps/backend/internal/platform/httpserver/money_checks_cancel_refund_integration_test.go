//go:build integration

// money_checks_cancel_refund_integration_test.go — money-checks audit,
// 2026-12, question 3: POST /v1/tickets/{id}/cancel with
// refund_mode=automatic creates the refund AFTER the cancellation committed
// (htickets/cancel.go:206). When that step fails the answer carries
// refund_task_failed=true. What is left behind, and does anything retry it?
// Defect D1 (fixed): nothing surfaced it. The ops watchdog's
// cancel_refund_missing check now alerts on such a ticket until a refund
// speaks for it; there is deliberately no automatic retry.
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
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

func TestMoneyChecks_CancelAutomaticRefundTaskFailure_IsAlerted(t *testing.T) {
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
	competing, err := gen.New(tx).InsertRefund(ctx, e.f.pay, e.org, 5000, "EUR", &reason, &by)
	if err != nil {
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
	// No automatic retry is queued (deliberately, see below) and the
	// watchdog has not run yet.
	if jobs != 0 || alerts != 0 || failAudit != 0 {
		t.Fatalf("unexpected retry or alert trace before the watchdog ran (jobs %d, alerts %d, audit %d)", jobs, alerts, failAudit)
	}

	// D1 fixed: the ops watchdog's cancel_refund_missing check surfaces the
	// owed refund once the cancellation is older than its threshold, with the
	// ticket and order system numbers only, and resolves when a refund speaks
	// for the ticket. No automatic retry (see the check's comment): the
	// operator's own refund of the payment must not race a second one.
	fp := "cancel_refund_missing:" + ticket.String()
	defer func() {
		c := context.Background()
		_, _ = pool.Exec(c, `UPDATE tickets SET refund_id = NULL WHERE id = $1`, ticket)
		_, _ = pool.Exec(c, `DELETE FROM ops_alerts WHERE fingerprint = $1`, fp)
	}()
	// Ten minutes later: move the cancellation back instead of the
	// watchdog's clock, whose cursors live in the shared database. A refund
	// of the payment from 24 hours before the cancellation on counts as the
	// operator's hand refund (dashboard first, cancel second) and settles the
	// alert, so the competing refund is moved out of that window: here it
	// stands for an older, unrelated refund of the same payment.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET cancelled_at = cancelled_at - interval '10 minutes' WHERE id = $1`, ticket); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE refunds SET requested_at = requested_at - interval '25 hours' WHERE id = $1`, competing.ID); err != nil {
		t.Fatal(err)
	}
	notifier := &embeddedRecordingNotifier{}
	watchdog := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: notifier})
	if err := watchdog(ctx, nil); err != nil {
		t.Fatalf("watchdog run: %v", err)
	}
	var ticketNo int64
	if err := pool.QueryRow(ctx, `SELECT system_ticket_id FROM tickets WHERE id = $1`, ticket).Scan(&ticketNo); err != nil {
		t.Fatal(err)
	}
	alert, err := opswatchdog.NewPGAlertStore(pool).Get(ctx, fp)
	if err != nil || alert == nil || alert.ResolvedAt != nil {
		t.Fatalf("ops alert %s = %+v (err %v); want an open alert for the cancelled ticket without its refund", fp, alert, err)
	}
	if alert.Severity != "critical" || fmt.Sprint(alert.Details["ticket"]) != fmt.Sprint(ticketNo) {
		t.Fatalf("alert %+v; want critical naming ticket %d", alert, ticketNo)
	}
	if !notifier.contains(fmt.Sprintf("ticket: %d", ticketNo)) {
		t.Fatalf("no ops message names ticket %d; sent: %v", ticketNo, notifier.all())
	}
	for _, m := range notifier.all() {
		if strings.Contains(m, fmt.Sprintf("ticket: %d", ticketNo)) && (strings.Contains(m, "@") || strings.Contains(m, ticket.String())) {
			t.Fatalf("the alert carries buyer data or the ticket uuid: %s", m)
		}
	}

	// The refund is linked to the ticket: the alert resolves.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET refund_id = $2 WHERE id = $1`, ticket, competing.ID); err != nil {
		t.Fatal(err)
	}
	if err := watchdog(ctx, nil); err != nil {
		t.Fatalf("watchdog run: %v", err)
	}
	alert, err = opswatchdog.NewPGAlertStore(pool).Get(ctx, fp)
	if err != nil || alert == nil || alert.ResolvedAt == nil {
		t.Fatalf("ops alert %s after the refund was linked = %+v (err %v); want resolved", fp, alert, err)
	}
}
