//go:build integration

package opswatchdog_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// An order that lost a part of its money before its tickets were issued still
// waits for them; one whose issuance was given up never gets any.
func TestPaidNoTickets_LiveDB_RefundsBeforeTheTickets(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()

	paidAt := time.Now().UTC().Add(-10 * time.Minute)
	marker := map[string]string{}
	for _, name := range []string{"partially_refunded", "voided"} {
		status := name
		if name == "voided" {
			status = "paid"
		}
		id := f.seedOrder(t, ctx, status, &paidAt)
		if name == "voided" {
			cs := f.checkoutSessionOf(t, ctx, id).String()
			if _, err := pool.Exec(ctx, `INSERT INTO audit_events (occurred_at, actor_type, action, resource_type, resource_id)
				VALUES (now(), 'system', $1, 'checkout_session', $2)`, refunds.AuditIssuanceVoided, cs); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM audit_events WHERE resource_type = 'checkout_session' AND resource_id = $1`, cs)
			})
		}
		var number int64
		if err := pool.QueryRow(ctx, `SELECT system_id FROM orders WHERE id = $1`, id).Scan(&number); err != nil {
			t.Fatal(err)
		}
		marker[name] = fmt.Sprintf("order: %d", number)
	}
	notifier := &recordingNotifier{}
	if err := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: notifier, Logger: quietTestLogger()})(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(notifier.messages(), marker["partially_refunded"]); n != 1 {
		t.Errorf("%d alerts about the partially refunded order, want 1", n)
	}
	if n := countContaining(notifier.messages(), marker["voided"]); n != 0 {
		t.Errorf("%d alerts about the voided order, want 0", n)
	}
}
