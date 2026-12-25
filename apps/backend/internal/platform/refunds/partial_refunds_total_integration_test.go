//go:build integration

package refunds_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// Refunds that name no ticket and return the whole ticket money piece by
// piece end as one full refund does: the last one cancels what is left and
// the order is refunded. The sums before it only hold the tickets.
func TestEngine_PartialRefundsThatReturnEverythingCancelTheTickets(t *testing.T) {
	for _, tc := range []struct {
		name  string
		named bool // the first part is ticket 0's own refund
		parts []int64
	}{{"three_parts", false, []int64{1000, 1500, 2500}}, {"one_ticket_and_the_rest", true, []int64{2500, 2500}}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t, testPool(t), "pay03fake")
			m := &fakeModule{partial: true}
			announced := map[string]int{}
			e := f.engineWith(m, true, func(o *refunds.Options) {
				o.AppendRefunded = func(_ context.Context, _ pgx.Tx, ids []string, _, _, _ string, _ int64) error {
					for _, id := range ids {
						announced[id]++
					}
					return nil
				}
			})
			state := func(want string, active, held int) {
				t.Helper()
				var status string
				var a, h int
				if err := f.pool.QueryRow(ctx, `SELECT status, (SELECT count(*) FROM tickets WHERE order_id = o.id AND status = 'active'),
					(SELECT count(*) FROM tickets WHERE order_id = o.id AND status = 'active' AND review_hold) FROM orders o WHERE id = $1`, f.order).Scan(&status, &a, &h); err != nil {
					t.Fatal(err)
				}
				if status != want || a != active || h != held {
					t.Fatalf("order %s, %d active tickets, %d on hold; want %s, %d, %d", status, a, h, want, active, held)
				}
			}
			var done []refunds.Refund
			for i, amount := range tc.parts {
				var id uuid.UUID
				if tc.named && i == 0 {
					res, err := e.CreateBatch(ctx, f.batch("k-total", true, refunds.Item{TicketID: f.tickets[0]}))
					if err != nil {
						t.Fatal(err)
					}
					id = res.Refunds[0].ID
				} else {
					if err := f.pool.QueryRow(ctx, `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider, approved_at)
						VALUES ($1, $2, $3, $4, 'EUR', 'part', 'provider_pending', 'provider', 'pay03fake', now()) RETURNING id`,
						f.payment, f.org, f.order, amount).Scan(&id); err != nil {
						t.Fatal(err)
					}
				}
				r, err := e.Drive(ctx, id)
				if err != nil || r.State != refunds.StateSucceeded {
					t.Fatalf("part %d = %s, %v", i, r.State, err)
				}
				done = append(done, r)
				switch {
				case i == len(tc.parts)-1:
					state("refunded", 0, 0)
				case tc.named:
					state("partially_refunded", 1, 0)
				default:
					state("partially_refunded", 2, 2)
				}
			}
			calls := m.callCount()
			for _, r := range done {
				if err := e.SettleForTest(ctx, r); err != nil {
					t.Fatal(err)
				}
				if again, err := e.Drive(ctx, r.ID); err != nil || again.State != refunds.StateSucceeded {
					t.Fatalf("repeat = %s, %v", again.State, err)
				}
			}
			state("refunded", 0, 0)
			if m.callCount() != calls || calls != len(tc.parts) {
				t.Errorf("%d provider calls, then %d; want %d", calls, m.callCount(), len(tc.parts))
			}
			for _, id := range f.tickets {
				if n := announced[id.String()]; n != 1 {
					t.Errorf("ticket %s was announced refunded %d times", id, n)
				}
			}
			if n := f.count(t, `SELECT capacity_sold FROM inventory_ledger l JOIN sessions s ON s.id = l.session_id JOIN events ev ON ev.id = s.event_id WHERE ev.org_id = $1`); n != 0 {
				t.Errorf("%d places still sold", n)
			}
		})
	}
}
