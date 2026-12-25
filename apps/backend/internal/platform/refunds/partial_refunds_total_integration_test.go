//go:build integration

package refunds_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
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

// part writes an approved refund of the payment that names no ticket.
func (f *fixture) part(t *testing.T, amount int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement, provider, approved_at)
		VALUES ($1, $2, $3, $4, 'EUR', 'part', 'provider_pending', 'provider', 'pay03fake', now()) RETURNING id`,
		f.payment, f.org, f.order, amount).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) drive(t *testing.T, e *refunds.Engine, id uuid.UUID) {
	t.Helper()
	if r, err := e.Drive(context.Background(), id); err != nil || r.State != refunds.StateSucceeded {
		t.Fatalf("refund = %s, %v", r.State, err)
	}
}

// tickets: the order's status, its active tickets and those on hold.
func (f *fixture) wantTickets(t *testing.T, status string, active, held int) {
	t.Helper()
	var s string
	var a, h int
	if err := f.pool.QueryRow(context.Background(), `SELECT status, (SELECT count(*) FROM tickets WHERE order_id = o.id AND status = 'active'),
		(SELECT count(*) FROM tickets WHERE order_id = o.id AND status = 'active' AND review_hold) FROM orders o WHERE id = $1`, f.order).Scan(&s, &a, &h); err != nil {
		t.Fatal(err)
	}
	if s != status || a != active || h != held {
		t.Fatalf("order %s, %d active tickets, %d on hold; want %s, %d, %d", s, a, h, status, active, held)
	}
}

// reversed: the provider took the money of a done refund back.
func (f *fixture) reversed(t *testing.T, id uuid.UUID) {
	t.Helper()
	f.exec(t, `UPDATE refunds SET state = 'manual_review', provider_status = 'failed', failure_code = 'reversed_after_success' WHERE id = $1`, id)
}

func (f *fixture) sweepRepairs(t *testing.T, e *refunds.Engine, id uuid.UUID) {
	t.Helper()
	f.exec(t, `UPDATE refunds SET updated_at = now() - interval '10 minutes', repair_attempted_at = NULL WHERE id = $1`, id)
	if _, err := e.Sweep(context.Background(), time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM refunds WHERE org_id = $1 AND id = '`+id.String()+`' AND settled_at IS NOT NULL`); n != 1 {
		t.Fatal("the sweep did not finish the refund")
	}
}

// Whichever refund comes last, also one that names a ticket: once the ticket
// money is back in full no ticket stays active.
func TestEngine_LastRefundNamesATicket(t *testing.T) {
	t.Run("ticket_refund", func(t *testing.T) {
		f := newFixture(t, testPool(t), "pay03fake")
		e := f.engine(&fakeModule{partial: true}, true)
		f.drive(t, e, f.part(t, 2500))
		f.wantTickets(t, "partially_refunded", 2, 2)
		// The organizer looked at the holds and refunds a ticket.
		f.exec(t, `UPDATE tickets SET review_hold = false, review_hold_reason = NULL WHERE order_id = $1`, f.order)
		if _, err := e.CreateBatch(t.Context(), f.batch("k-last", true, refunds.Item{TicketID: f.tickets[0]})); err != nil {
			t.Fatal(err)
		}
		f.wantTickets(t, "refunded", 0, 0)
		var got string
		if err := f.pool.QueryRow(t.Context(), `SELECT string_agg(refund_price::text, ' ' ORDER BY ordinal) FROM tickets WHERE order_id = $1`, f.order).Scan(&got); err != nil || got != "2500 2500" {
			t.Errorf("refund prices = %q, %v", got, err)
		}
	})
	t.Run("ticket_cancelled_first", func(t *testing.T) {
		f := newFixture(t, testPool(t), "pay03fake")
		e := f.engine(&fakeModule{partial: true}, true)
		f.drive(t, e, f.part(t, 2500))
		f.exec(t, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, f.tickets[0])
		f.exec(t, `UPDATE inventory_ledger SET capacity_sold = 1 WHERE session_id = $1`, f.session)
		id := f.part(t, 2500)
		f.exec(t, `UPDATE refunds SET cancelled_ticket_id = $2 WHERE id = $1`, id, f.tickets[0])
		t.Cleanup(func() { f.exec(t, `UPDATE refunds SET cancelled_ticket_id = NULL WHERE id = $1`, id) })
		f.drive(t, e, id)
		f.wantTickets(t, "refunded", 0, 0)
	})
	// Money only, ticket by ticket: the organizer said that each stays valid.
	t.Run("money_only_keeps_the_tickets", func(t *testing.T) {
		f := newFixture(t, testPool(t), "pay03fake")
		e := f.engine(&fakeModule{partial: true}, true)
		if _, err := e.CreateBatch(t.Context(), f.batch("k-money", false, refunds.Item{TicketID: f.tickets[0]}, refunds.Item{TicketID: f.tickets[1]})); err != nil {
			t.Fatal(err)
		}
		f.wantTickets(t, "partially_refunded", 2, 0)
	})
}

// The last refund cancelled the tickets, its announcement failed, and an
// earlier refund was reversed before the sweep: the tickets are still
// announced, once.
func TestEngine_ReversalInBetweenKeepsTheAnnouncement(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	announced, down := map[string]int{}, false
	e := f.engineWith(&fakeModule{partial: true}, true, func(o *refunds.Options) {
		o.AppendRefunded = func(_ context.Context, _ pgx.Tx, ids []string, _, _, _ string, _ int64) error {
			if down {
				return errors.New("the outbox is down")
			}
			for _, id := range ids {
				announced[id]++
			}
			return nil
		}
	})
	first, last := f.part(t, 2500), f.part(t, 2500)
	f.drive(t, e, first)
	down = true
	f.drive(t, e, last)
	f.wantTickets(t, "refunded", 0, 0)
	down = false
	f.reversed(t, first)
	f.sweepRepairs(t, e, last)
	for _, id := range f.tickets {
		if n := announced[id.String()]; n != 1 {
			t.Errorf("ticket %s was announced refunded %d times", id, n)
		}
	}
}

// The refund that completes the sum was accepted, the process stopped before
// it cancelled the rest, and an earlier refund failed: the ticket stays, on
// review hold.
func TestEngine_CompletingRefundStoppedBeforeSettleHoldsTheTickets(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	m := &fakeModule{partial: true}
	e := f.engine(m, true)
	res, err := e.CreateBatch(t.Context(), f.batch("k-first", true, refunds.Item{TicketID: f.tickets[0]}))
	if err != nil {
		t.Fatal(err)
	}
	f.wantTickets(t, "partially_refunded", 1, 0)
	last := f.part(t, 2500)
	ctx, stop := context.WithCancel(t.Context())
	m.answers = []func(payments.RefundRequest) (payments.RefundResult, error){func(r payments.RefundRequest) (payments.RefundResult, error) {
		stop() // the answer is recorded, no cancellation starts any more
		return succeeded(r)
	}}
	if r, err := e.Drive(ctx, last); err != nil || r.State != refunds.StateSucceeded {
		t.Fatalf("refund = %s, %v", r.State, err)
	}
	f.wantTickets(t, "partially_refunded", 1, 1)
	f.reversed(t, res.Refunds[0].ID)
	f.sweepRepairs(t, e, last)
	f.wantTickets(t, "partially_refunded", 1, 1)
}
