//go:build integration

// collect_no_tickets_integration_test.go: an order paid after its date was
// cancelled (package dategone) has no tickets, so it costs the organizer no
// fee and the reconcile misses nothing, before and after a full refund.
package collect_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/billing/reconcile"
)

func TestCollectRate_OrderWithoutTicketsIsFree(t *testing.T) {
	f := newFixture(t, "CZ")
	since := time.Now().UTC().Add(-48 * time.Hour)
	paidAt := time.Now().UTC().Add(-3 * time.Hour)
	_, sold, _ := f.paidOrder("public_feed", "EUR", paidAt, line{price: 1500})
	order, _, tickets := f.paidOrder("public_feed", "EUR", paidAt, line{price: 1500}, line{price: 1500})
	f.must(`UPDATE order_items SET ticket_id = NULL WHERE order_id = $1`, order)
	f.must(`DELETE FROM tickets WHERE id = ANY($1)`, tickets)
	pay := uuid.New()
	f.must(`INSERT INTO payment_intents (id, checkout_session_id, org_id, amount, currency, state, provider, provider_payment_id, succeeded_at)
	        SELECT $1, checkout_session_id, org_id, 3000, 'EUR', 'succeeded', 'stripe', $2, now() FROM orders WHERE id = $3`, pay, "pi_"+pay.String(), order)
	f.must(`INSERT INTO late_payments (payment_intent_id, org_id, checkout_session_id, order_id, late_case, outcome, amount, currency)
	        SELECT $1, org_id, checkout_session_id, id, 'date_cancelled', 'organizer_decides', 3000, 'EUR' FROM orders WHERE id = $2`, pay, order)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM late_payments WHERE org_id = $1`, f.orgID)
	})

	check := func(when string) {
		t.Helper()
		pass(t, f.collector(since))
		f.rateAll()
		if ev := f.events("ticket_sold"); len(ev) != 1 || ev[0].SubjectID != sold[0] {
			t.Errorf("%s: %d ticket_sold events, want only the order with a ticket: %+v", when, len(ev), ev)
		}
		var fees int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM charges c JOIN billable_events e ON e.id = c.billable_event_id
			WHERE e.order_id = $1 AND c.amount_minor <> 0`, order).Scan(&fees); err != nil {
			t.Fatal(err)
		}
		if fees != 0 {
			t.Errorf("%s: %d fees for an order without tickets", when, fees)
		}
		rep, err := reconcile.New(f.pool, reconcile.Options{Since: since, OrgFilter: []uuid.UUID{f.orgID}, CursorPrefix: f.prefix}).Run(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range rep.Findings {
			t.Errorf("%s: reconcile found %+v", when, x)
		}
	}
	check("paid")
	f.must(`INSERT INTO refunds (settlement, org_id, order_id, payment_intent_id, amount, currency, reason, requested_by, state, provider, approved_at, succeeded_at, settled_at)
	        VALUES ('provider', $1, $2, $3, 3000, 'EUR', 'r', 'test', 'succeeded', 'stripe', now(), now(), now())`, f.orgID, order, pay)
	f.must(`UPDATE orders SET status = 'refunded' WHERE id = $1`, order)
	check("refunded")
}
