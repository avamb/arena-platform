//go:build integration

package refunds_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// announcements collects v1.ticket.refunded: the amounts sent per ticket.
type announcements map[string][]int64

func (f *fixture) announcing(m *fakeModule) (*refunds.Engine, announcements) {
	got := announcements{}
	return f.engineWith(m, true, func(o *refunds.Options) {
		o.AppendRefunded = func(_ context.Context, _ pgx.Tx, ids []string, _, _, _ string, amount int64) error {
			for _, id := range ids {
				got[id] = append(got[id], amount)
			}
			return nil
		}
	}), got
}

func (a announcements) want(t *testing.T, ticket uuid.UUID, amounts ...int64) {
	t.Helper()
	got := a[ticket.String()]
	if len(got) != len(amounts) {
		t.Errorf("ticket %s announced with %v, want %v", ticket, got, amounts)
		return
	}
	for i := range got {
		if got[i] != amounts[i] {
			t.Errorf("ticket %s announced with %v, want %v", ticket, got, amounts)
		}
	}
}

// row writes a refund of ticket money as the given columns say, approved and
// ready to be driven unless extra sets another state.
func (f *fixture) row(t *testing.T, amount int64, extraCols, extraVals string, args ...any) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, settlement, provider, approved_at`+extraCols+`)
		VALUES ($1, $2, $3, $4, 'EUR', 'row', 'provider', 'pay03fake', now()`+extraVals+`) RETURNING id`,
		append([]any{f.payment, f.org, f.order, amount}, args...)...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) usedTicketIsKept(t *testing.T, sold int) {
	t.Helper()
	var status, reason string
	var held bool
	var capacity int
	if err := f.pool.QueryRow(context.Background(), `SELECT status, review_hold, COALESCE(review_hold_reason, ''),
		(SELECT capacity_sold FROM inventory_ledger WHERE session_id = t.session_id) FROM tickets t WHERE id = $1`, f.tickets[1]).
		Scan(&status, &held, &reason, &capacity); err != nil {
		t.Fatal(err)
	}
	if status != "active" || !held || !strings.Contains(reason, "already used at the gate") {
		t.Errorf("the used ticket is %s, hold %v %q; want active on a hold that says why", status, held, reason)
	}
	if capacity != sold {
		t.Errorf("%d places sold, want %d", capacity, sold)
	}
}

// The refund of ticket A returns the last of the money. Ticket B was used at
// the gate: nobody asked to refund B, so it is not cancelled, its place is not
// sold again and a person decides.
func TestEngine_LastRefundKeepsAUsedTicket(t *testing.T) {
	used := map[string]string{
		"used_at": `UPDATE tickets SET used_at = now() WHERE id = $1`,
		"barcode": `INSERT INTO barcodes (ticket_id, authority_id, external_ref, status, scanned_at)
			SELECT $1, id, gen_random_uuid()::text, 'scanned', now() FROM barcode_authorities WHERE type = 'platform'`,
		"scan_event": `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, result)
			SELECT ev.org_id, t.session_id, t.id, 'x-' || t.id, now(), 'admitted' FROM tickets t
			JOIN sessions s ON s.id = t.session_id JOIN events ev ON ev.id = s.event_id WHERE t.id = $1`,
	}
	for how, sql := range used {
		t.Run(how, func(t *testing.T) {
			f := newFixture(t, testPool(t), "pay03fake")
			t.Cleanup(func() {
				f.exec(t, `DELETE FROM scan_events WHERE ticket_id = $1`, f.tickets[1])
				f.exec(t, `DELETE FROM barcodes WHERE ticket_id = $1`, f.tickets[1])
			})
			e, got := f.announcing(&fakeModule{partial: true})
			f.drive(t, e, f.part(t, 2500))
			f.exec(t, `UPDATE tickets SET review_hold = false, review_hold_reason = NULL WHERE order_id = $1`, f.order)
			f.exec(t, sql, f.tickets[1])
			res, err := e.CreateBatch(t.Context(), f.batch("k-used", true, refunds.Item{TicketID: f.tickets[0]}))
			if err != nil || res.Refunds[0].State != refunds.StateSucceeded {
				t.Fatalf("refund of A = %+v, %v", res, err)
			}
			f.usedTicketIsKept(t, 1)
			f.wantTickets(t, "refunded", 1, 1) // all the money is back
			got.want(t, f.tickets[0], 2500)
			got.want(t, f.tickets[1])
			if n := f.count(t, `SELECT count(*) FROM refunds WHERE org_id = $1 AND settled_at IS NULL`); n != 0 {
				t.Errorf("%d refunds were not settled", n)
			}
		})
	}
	t.Run("ticket_cancel_route", func(t *testing.T) {
		f := newFixture(t, testPool(t), "pay03fake")
		e, _ := f.announcing(&fakeModule{partial: true})
		f.drive(t, e, f.part(t, 2500))
		f.exec(t, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, f.tickets[0])
		f.exec(t, `UPDATE inventory_ledger SET capacity_sold = 1 WHERE session_id = $1`, f.session)
		f.exec(t, used["used_at"], f.tickets[1])
		id := f.row(t, 2500, `, state, cancelled_ticket_id`, `, 'provider_pending', $5`, f.tickets[0])
		t.Cleanup(func() { f.exec(t, `UPDATE refunds SET cancelled_ticket_id = NULL WHERE id = $1`, id) })
		f.drive(t, e, id)
		f.usedTicketIsKept(t, 1)
	})
	t.Run("scanned_while_the_provider_is_called", func(t *testing.T) {
		f := newFixture(t, testPool(t), "pay03fake")
		m := &fakeModule{partial: true}
		e, _ := f.announcing(m)
		f.drive(t, e, f.part(t, 2500))
		m.beforeRefund = func(payments.RefundRequest) bool {
			f.exec(t, used["used_at"], f.tickets[1])
			return true
		}
		f.drive(t, e, f.part(t, 2500)) // names no ticket: both are "the rest"
		f.usedTicketIsKept(t, 1)
	})
	// The cancellation cannot tell whether the ticket was used: nothing is
	// decided until the sweep repeats it.
	t.Run("the_check_fails_once", func(t *testing.T) {
		f := newFixture(t, testPool(t), "pay03fake")
		failed := false
		e := f.engineWith(&fakeModule{partial: true}, true, func(o *refunds.Options) {
			real := o.CancelTicket
			o.CancelTicket = func(ctx context.Context, req refunds.CancelRequest) error {
				if req.TicketID == f.tickets[1] && !failed {
					failed = true
					return errors.New("the scan state could not be read")
				}
				return real(ctx, req)
			}
		})
		f.drive(t, e, f.part(t, 2500))
		f.exec(t, `UPDATE tickets SET review_hold = false, review_hold_reason = NULL WHERE order_id = $1`, f.order)
		f.exec(t, used["used_at"], f.tickets[1])
		res, err := e.CreateBatch(t.Context(), f.batch("k-check", true, refunds.Item{TicketID: f.tickets[0]}))
		if err != nil {
			t.Fatal(err)
		}
		f.wantTickets(t, "partially_refunded", 1, 0)
		f.sweepRepairs(t, e, res.Refunds[0].ID)
		f.usedTicketIsKept(t, 1)
	})
}

// The refund that returns the last of the money names a ticket another refund
// cancelled and announced: that ticket is not announced again, and the ticket
// it takes along is announced with its own money.
func TestEngine_LastRefundAnnouncesEachTicketOnceWithItsOwnMoney(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	e, got := f.announcing(&fakeModule{partial: true})
	if _, err := e.CreateBatch(t.Context(), f.batch("k-once", true, refunds.Item{TicketID: f.tickets[0], Amount: new(int64(1000))})); err != nil {
		t.Fatal(err)
	}
	f.drive(t, e, f.part(t, 2500))
	f.wantTickets(t, "partially_refunded", 1, 1)
	f.drive(t, e, f.row(t, 1500, `, state, ticket_id`, `, 'provider_pending', $5`, f.tickets[0]))
	f.wantTickets(t, "refunded", 0, 0)
	got.want(t, f.tickets[0], 1000)
	got.want(t, f.tickets[1], 2500)
}

// Goods money that names nothing in a mixed cart is not a refund of tickets:
// two money-only refunds that return the ticket money keep both tickets.
func TestEngine_UnallocatedGoodsMoneyDoesNotCancelMoneyOnlyTickets(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	e, _ := f.announcing(&fakeModule{partial: true})
	f.exec(t, `UPDATE payment_intents SET amount = 6000, shop_amount = 1000 WHERE id = $1`, f.payment)
	f.row(t, 500, `, state, origin, settled_at, provider_refund_id`, `, 'succeeded', 'provider_dashboard', now(), $5`, "re_goods_"+uuid.NewString())
	for _, ticket := range f.tickets {
		f.drive(t, e, f.row(t, 2500, `, state, ticket_id`, `, 'provider_pending', $5`, ticket))
	}
	f.wantTickets(t, "partially_refunded", 2, 0)
}

// A cashback is money of the payment too: with it the whole payment is back,
// so the ticket money is, whichever of the two came last.
func TestEngine_CashbackCompletesTheReturn(t *testing.T) {
	for _, cashbackLast := range []bool{false, true} {
		name := "cashback_first"
		if cashbackLast {
			name = "cashback_last"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testPool(t), "pay03fake")
			e, got := f.announcing(&fakeModule{partial: true})
			cashback := func() {
				f.drive(t, e, f.row(t, 500, `, state, origin, ticket_id`, `, 'provider_pending', 'referral_cashback', $5`, f.tickets[0]))
			}
			if !cashbackLast {
				cashback()
				f.wantTickets(t, "paid", 2, 0)
			}
			f.drive(t, e, f.part(t, 4500))
			if cashbackLast {
				f.wantTickets(t, "partially_refunded", 2, 2)
				cashback()
			}
			f.wantTickets(t, "refunded", 0, 0)
			got.want(t, f.tickets[0], 2500)
			got.want(t, f.tickets[1], 2500)
		})
	}
}

// A cashback the provider has only accepted may still fail, and nobody is told
// when it does: until it succeeds it completes nothing.
func TestEngine_PendingCashbackCancelsNothing(t *testing.T) {
	for _, outcome := range []payments.RefundStatus{payments.RefundSucceeded, payments.RefundFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			f := newFixture(t, testPool(t), "pay03fake")
			m := &fakeModule{partial: true}
			e, got := f.announcing(m)
			f.drive(t, e, f.part(t, 4500))
			m.answers = []func(payments.RefundRequest) (payments.RefundResult, error){pending}
			id := f.row(t, 500, `, state, origin, ticket_id`, `, 'provider_pending', 'referral_cashback', $5`, f.tickets[0])
			if r, err := e.Drive(t.Context(), id); err != nil || !r.Accepted() || r.State != refunds.StateProviderPending {
				t.Fatalf("cashback = %s, %v; want accepted and pending", r.State, err)
			}
			f.wantTickets(t, "partially_refunded", 2, 2)
			res := payments.RefundResult{ProviderRefundID: "re_" + id.String(), Status: outcome}
			m.lookup = res // the event is read back
			if found, err := e.ApplyProviderRefund(t.Context(), f.org, "pay03fake", res.ProviderRefundID, res); err != nil || !found {
				t.Fatalf("provider answer: %v, %v", found, err)
			}
			if r, err := e.GetRefund(t.Context(), id); err != nil || r.State != string(outcome) {
				t.Fatalf("cashback after the answer = %s, %v; want %s", r.State, err, outcome)
			}
			if outcome == payments.RefundFailed {
				f.wantTickets(t, "partially_refunded", 2, 2)
				got.want(t, f.tickets[0])
				return
			}
			f.wantTickets(t, "refunded", 0, 0)
			got.want(t, f.tickets[0], 2500)
			got.want(t, f.tickets[1], 2500)
		})
	}
}

// The cashback of a used ticket returns the last of the money: the used ticket
// stays and is not announced as refunded, the other one goes.
func TestEngine_CashbackOfAUsedTicketDoesNotAnnounceIt(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	e, got := f.announcing(&fakeModule{partial: true})
	f.drive(t, e, f.part(t, 4500))
	f.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, f.tickets[0])
	f.drive(t, e, f.row(t, 500, `, state, origin, ticket_id`, `, 'provider_pending', 'referral_cashback', $5`, f.tickets[0]))
	got.want(t, f.tickets[0])
	got.want(t, f.tickets[1], 2500)
	f.wantTickets(t, "refunded", 1, 1)
}
