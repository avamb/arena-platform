//go:build integration

// cancel_refund_missing_integration_test.go — the D1 check (money-checks
// 2026-12): a ticket cancelled with refund_mode=automatic whose refund was
// never written raises one CRITICAL, is not repeated, and resolves once a
// refund speaks for the ticket.
package opswatchdog_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

func TestCancelRefundMissing_LiveDB_RaiseDedupResolve(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()

	paidAt := time.Now().UTC().Add(-time.Hour)
	orderID := f.seedOrder(t, ctx, "paid", &paidAt)
	csID := f.checkoutSessionOf(t, ctx, orderID)
	ticketID := f.seedTicket(t, ctx, orderID, csID)
	// A fresh cancellation is not yet an alert (the refund is written right
	// after the cancel commits); an old one is.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET status = 'cancelled', cancelled_at = now(),
		refund_mode = 'automatic' WHERE id = $1`, ticketID); err != nil {
		t.Fatal(err)
	}
	fp := "cancel_refund_missing:" + ticketID.String()
	defer cleanupOpsAlerts(t, ctx, pool, fp)

	var ticketNo int64
	if err := pool.QueryRow(ctx, `SELECT system_ticket_id FROM tickets WHERE id = $1`, ticketID).Scan(&ticketNo); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("ticket: %d", ticketNo)

	notifier := &recordingNotifier{}
	handler := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: notifier, Logger: quietTestLogger()})

	if err := handler(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(notifier.messages(), marker); n != 0 {
		t.Fatalf("a cancellation younger than the threshold alerted (%d messages)", n)
	}

	if _, err := pool.Exec(ctx, `UPDATE tickets SET cancelled_at = now() - interval '10 minutes' WHERE id = $1`, ticketID); err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		if err := handler(ctx, nil); err != nil {
			t.Fatal(err)
		}
		msgs := notifier.messages()
		if n := countContaining(msgs, marker); n != 1 {
			t.Fatalf("run %d: messages naming %q = %d, want 1\n%s", run, marker, n, strings.Join(msgs, "\n---\n"))
		}
		m := oneContaining(msgs, marker)
		if !strings.Contains(m, "CRITICAL") || !strings.Contains(m, "no refund was created") {
			t.Fatalf("run %d: unexpected alert: %s", run, m)
		}
		if strings.Contains(m, "@") {
			t.Fatalf("the alert carries an e-mail address: %s", m)
		}
	}

	// The money went back: the alert resolves.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET refund_date = now(), refund_price = 1500 WHERE id = $1`, ticketID); err != nil {
		t.Fatal(err)
	}
	if err := handler(ctx, nil); err != nil {
		t.Fatal(err)
	}
	row, err := opswatchdog.NewPGAlertStore(pool).Get(ctx, fp)
	if err != nil || row == nil || row.ResolvedAt == nil {
		t.Fatalf("alert %s after the refund: row %+v err %v; want resolved", fp, row, err)
	}
}
