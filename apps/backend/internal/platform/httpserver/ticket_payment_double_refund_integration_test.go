//go:build integration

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
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayrefundsweep"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// dashboardRefund delivers, twice, the notice of a refund somebody made of p
// in the provider's dashboard.
func (f *reviewFixture) dashboardRefund(t *testing.T, ctx context.Context, p parkedPayment, amount int64) {
	t.Helper()
	var charge string
	if err := f.pool.QueryRow(ctx, `SELECT provider_charge_ref FROM payment_intents WHERE id = $1`, p.intent).Scan(&charge); err != nil {
		t.Fatalf("charge of the payment: %v", err)
	}
	re := "re_two_" + uuid.NewString()[:12]
	f.stub.setRefund(re, "succeeded", int(amount), "eur", charge)
	for range 2 {
		f.hook(t, rbiStripeRefundEvent(re, charge, amount))
	}
	var refunded int64
	if err := f.pool.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0) FROM refunds WHERE payment_intent_id = $1 AND state = 'succeeded'`, p.intent).Scan(&refunded); err != nil || refunded != amount {
		t.Fatalf("recorded refunds = %d (%v); want %d", refunded, err, amount)
	}
}

func (f *reviewFixture) sell(t *testing.T, ctx context.Context, p parkedPayment) {
	t.Helper()
	if code, out := f.decide(p.intent, "succeeded"); code != http.StatusOK {
		t.Fatalf("succeeded = %d %v; want 200", code, out)
	}
	runIssueJobs(t, ctx, f.srv, p.cs)
}

const saleStands = "paid completed, tickets 2 active 2 on hold 0, sold places 2, refund events 0, refunded tickets 0"

// saleOf describes the purchase of a checkout in one line.
func saleOf(t *testing.T, ctx context.Context, q gen.DBTX, cs uuid.UUID) string {
	t.Helper()
	var s string
	if err := q.QueryRow(ctx, `SELECT o.status || ' ' || cs.state || ', tickets ' ||
		(SELECT count(*) || ' active ' || count(*) FILTER (WHERE status = 'active') || ' on hold ' || count(*) FILTER (WHERE review_hold) FROM tickets WHERE checkout_session_id = cs.id) ||
		', sold places ' || (SELECT count(*) FROM session_seats WHERE reservation_id = cs.reservation_id AND status = 'sold') ||
		', refund events ' || (SELECT count(*) FROM order_events WHERE order_id = o.id AND type LIKE '%refund%') ||
		', refunded tickets ' || (SELECT count(*) FROM outbox_events WHERE event_type = 'v1.ticket.refunded'
			AND aggregate_id IN (SELECT id::text FROM tickets WHERE checkout_session_id = cs.id))
		FROM orders o JOIN checkout_sessions cs ON cs.id = o.checkout_session_id WHERE cs.id = $1`, cs).Scan(&s); err != nil {
		t.Fatalf("read the sale: %v", err)
	}
	return s
}

func (f *reviewFixture) mustStand(t *testing.T, ctx context.Context, what string, cs uuid.UUID) {
	t.Helper()
	placesOf(t, ctx, f.pool, f.sessionID) // the ledger agrees with the places
	if got := saleOf(t, ctx, f.pool, cs); got != saleStands {
		t.Fatalf("%s:\n got %s\nwant %s", what, got, saleStands)
	}
}

// paidTwice is an ordinary paid order with a second payment beside it.
func (f *reviewFixture) paidTwice(t *testing.T, ctx context.Context) (first, second parkedPayment) {
	t.Helper()
	csID, total, providerID := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	f.hook(t, stripeSessionCompletedWithAmount(providerID, "pi_first_"+uuid.NewString()[:12], total, "eur"))
	runIssueJobs(t, ctx, f.srv, csID)
	first = parkedPayment{cs: csID, total: total, provider: providerID}
	if err := f.pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1`, providerID).Scan(&first.intent); err != nil {
		t.Fatal(err)
	}
	second = f.addReview(t, ctx, first, "manual_review")
	mustExec(t, ctx, f.pool, `UPDATE payment_intents SET failure_code = 'double_payment' WHERE id = $1`, second.intent)
	f.mustStand(t, ctx, "before the refund", csID)
	return first, second
}

// The buyer paid twice. The other payment is returned in the provider's
// dashboard: the tickets that this one did not buy stay valid.
func TestTicketPaymentReview_DashboardRefundOfTheOtherPayment(t *testing.T) {
	f, ctx := newReviewFixture(t, "revn1", 40), t.Context()
	for _, tc := range []struct {
		name string
		part bool
		sale func() (sold, other parkedPayment)
	}{
		{"one of two parked payments sold", false, nil},
		{"a part of it", true, nil},
		{"the other one closed as failed first", false, func() (parkedPayment, parkedPayment) {
			a := f.parked(t, ctx, 0)
			b := f.addReview(t, ctx, a, "manual_review")
			f.mustClose(t, "failed", a)
			f.sell(t, ctx, b)
			return b, a
		}},
		{"a second payment of an ordinary order", false, func() (parkedPayment, parkedPayment) { return f.paidTwice(t, ctx) }},
		{"a part of the second payment of an ordinary order", true, func() (parkedPayment, parkedPayment) { return f.paidTwice(t, ctx) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sale == nil {
				tc.sale = func() (parkedPayment, parkedPayment) {
					a := f.parked(t, ctx, 0)
					b := f.addReview(t, ctx, a, "manual_review")
					f.sell(t, ctx, b)
					return b, a
				}
			}
			sold, other := tc.sale()
			amount := other.total
			if tc.part {
				amount = 1000
			}
			f.dashboardRefund(t, ctx, other, amount)
			f.mustStand(t, ctx, "after the refund", sold.cs)
			// What the instruction says next.
			f.mustClose(t, "failed", other)
			f.mustStand(t, ctx, "after the other payment was closed", sold.cs)
		})
	}
}

// The other payment is returned with arena's own refund.
func TestTicketPaymentReview_ArenaRefundOfTheOtherPayment(t *testing.T) {
	f, ctx := newReviewFixture(t, "revn1a", 40), t.Context()
	calls := f.acceptRefunds()
	sweep := func() {
		t.Helper()
		if _, err := f.srv.refundEngine().Sweep(ctx, time.Now().Add(5*time.Minute), &embeddedRecordingNotifier{}); err != nil {
			t.Fatalf("refund sweep: %v", err)
		}
	}
	for _, name := range []string{"parked", "ordinary order"} {
		t.Run(name, func(t *testing.T) {
			var sold, other parkedPayment
			if name == "parked" {
				other = f.parked(t, ctx, 0)
				sold = f.addReview(t, ctx, other, "manual_review")
				f.sell(t, ctx, sold)
			} else {
				sold, other = f.paidTwice(t, ctx)
			}
			before := *calls
			code, out := f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":1000,"currency":"EUR","reason":"x"}`, other.intent))
			f.mustRefuse(t, "a part of a payment under review", code, out, "payment_intent.full_refund_only")
			f.mustClose(t, "refund", other)
			sweep()
			f.mustStand(t, ctx, "after the refund", sold.cs)
			if m := moneyFootprintOf(t, ctx, f.pool, other.cs, other.provider); m.IntentState != "succeeded" || m.Refunds != 1 || *calls != before+1 {
				t.Fatalf("the returned payment: %+v, %d provider calls", m, *calls-before)
			}
			// The payment that bought the tickets still takes them along.
			f.mustClose(t, "refund", sold)
			sweep()
			if got := saleOf(t, ctx, f.pool, sold.cs); !strings.HasPrefix(got, "refunded completed, tickets 2 active 0 on hold 0, sold places 0") {
				t.Fatalf("after the refund of the payment that bought the tickets: %s", got)
			}
			placesOf(t, ctx, f.pool, f.sessionID)
		})
	}

	// Nobody can say which payment bought the tickets: nothing is returned.
	first, second := f.paidTwice(t, ctx)
	mustExec(t, ctx, f.pool, `UPDATE checkout_sessions SET payment_intent_id = NULL WHERE id = $1`, first.cs)
	mustExec(t, ctx, f.pool, `UPDATE payment_intents SET state = 'failed' WHERE id = $1`, first.intent)
	before := *calls
	code, out := f.closeBy("refund", second)
	f.mustRefuse(t, "a refund that would take the tickets", code, out, "payment_intent.second_payment")
	f.mustStand(t, ctx, "after the refused refund", first.cs)
	if *calls != before {
		t.Fatal("the provider was called")
	}
}

// AllPay announces no refunds: the hourly sweep finds the one made of the
// other payment.
func TestTicketPaymentReview_AllPaySweepOfTheOtherPayment(t *testing.T) {
	s := newRBIServer(t)
	for _, tc := range []struct {
		state string
		part  bool
		want  int
	}{{"succeeded", false, 1}, {"succeeded", true, 1}, {"manual_review", false, 0}, {"failed", false, 0}} {
		t.Run(fmt.Sprintf("%s part %v", tc.state, tc.part), func(t *testing.T) {
			ctx := t.Context()
			e := s.env(t)
			sale := e.sale(t, false, false)
			e.mustIssue(t, sale)
			ref := "two-" + uuid.NewString()
			extra, err := gen.New(e.pool).InsertPaymentIntent(ctx, &sale.cs, e.f.orgID, "allpay", &ref, sale.paid, "ILS", tc.state, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			amount := sale.paid
			if tc.part {
				amount = 1000
			}
			s.stub.paidOrder(e.f.login, ref, sale.paid, "ILS")
			s.stub.set(func(st *stubAllPayServer) { st.ledger[ref].refunded = amount })
			sweeper := allpayrefundsweep.New(allpayrefundsweep.Options{
				Store: allpayrefundsweep.NewPGStore(e.pool), Engine: s.srv.refundEngine(),
				Modules: hcheckout.NewRefundModuleSource(gen.New(e.pool), payments.Options{AllPayAPIBaseURL: s.stub.baseURL()}),
				Apply:   s.srv.checkoutHandler().DashboardApply(),
			})
			for range 2 {
				if _, _, err := sweeper.Run(ctx, uuid.Nil); err != nil {
					t.Fatal(err)
				}
			}
			if n := e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1 AND state = 'succeeded'`, extra.ID); n != int64(tc.want) {
				t.Fatalf("recorded refunds = %d; want %d", n, tc.want)
			}
			if got := saleOf(t, ctx, e.pool, sale.cs); got != saleStands {
				t.Fatalf("after the sweep:\n got %s\nwant %s", got, saleStands)
			}
			e.ledgerAgrees(t)
		})
	}
}

// The provider charged less than the order, or another currency: arena does
// not try to return more than was charged, and the way out it names works.
func TestTicketPaymentReview_UnderpaidIsReturnedAtTheProvider(t *testing.T) {
	f, ctx := newReviewFixture(t, "revless", 20), t.Context()
	calls := f.acceptRefunds()
	for _, tc := range []struct {
		name     string
		delta    int64
		currency string
	}{{"less", -100, "eur"}, {"another currency", 0, "usd"}} {
		t.Run(tc.name, func(t *testing.T) {
			csID, total, providerID := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
			f.hook(t, stripeSessionCompletedWithAmount(providerID, "pi_less_"+uuid.NewString()[:12], total+tc.delta, tc.currency))
			p := parkedPayment{cs: csID, total: total, provider: providerID}
			if err := f.pool.QueryRow(ctx, `SELECT id FROM payment_intents WHERE provider_payment_id = $1 AND failure_code = 'paid_amount_mismatch'`, providerID).Scan(&p.intent); err != nil {
				t.Fatalf("the payment is not parked for its amount: %v", err)
			}
			code, out := f.decide(p.intent, "succeeded")
			f.mustRefuse(t, "succeeded", code, out, "payment_intent.refund_only")
			for _, amount := range []int64{total, total - 100} {
				code, out = f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR","reason":"x"}`, p.intent, amount))
				f.mustRefuse(t, "a refund through arena", code, out, "payment_intent.refund_at_provider")
			}
			// A request written before this rule is refused at its approval.
			var old uuid.UUID
			if err := f.pool.QueryRow(ctx, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency) VALUES ($1, $2, $3, 'EUR') RETURNING id`, p.intent, f.orgID, total).Scan(&old); err != nil {
				t.Fatal(err)
			}
			code, out = f.staff(http.MethodPost, "/v1/refunds/"+old.String()+"/approve", "{}")
			f.mustRefuse(t, "the approval of an old request", code, out, "payment_intent.refund_at_provider")
			if code, out = f.staff(http.MethodPost, "/v1/refunds/"+old.String()+"/reject", "{}"); code != http.StatusOK {
				t.Fatalf("reject = %d %v", code, out)
			}
			if m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); m.IntentState != "manual_review" || *calls != 0 {
				t.Fatalf("after the refusals: %+v, %d provider calls", m, *calls)
			}

			if tc.currency == "eur" {
				f.dashboardRefund(t, ctx, p, total+tc.delta)
			}
			f.mustClose(t, "failed", p)
			f.assertClosedOnce(t, ctx, p, "failed")
		})
	}
}

// The session is being cancelled while an operator takes the places of an
// ended hold again: the decision waits for the cancellation and sees it.
func TestTicketPaymentReview_SessionCancelledMeanwhile(t *testing.T) {
	f, ctx := newReviewFixture(t, "revcanc", 0), t.Context()
	late, _, _ := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
	p := f.parkLate(t, ctx, late)
	before := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE sessions SET status = 'cancelled' WHERE id = $1`, f.sessionID); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		code int
		out  map[string]any
	}
	done := make(chan answer, 1)
	go func() {
		code, out := f.decide(p.intent, "succeeded")
		done <- answer{code, out}
	}()
	for waited := false; !waited; time.Sleep(20 * time.Millisecond) {
		select {
		case a := <-done:
			t.Fatalf("the decision did not wait for the cancellation: %d %v", a.code, a.out)
		default:
		}
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%sessions%')`).Scan(&waited); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	a := <-done
	f.mustRefuse(t, "succeeded for a session cancelled meanwhile", a.code, a.out, "payment_intent.session_closed")
	if after := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); after != before {
		t.Fatalf("a refused decision changed %+v to %+v", before, after)
	}
	if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 0 {
		t.Fatalf("held %d sold %d", held, sold)
	}
}

// An operator says "paid" for a date nobody can go to, whether the date or the
// whole event was cancelled, or the date is over, and whether the hold still
// lives: 409, nothing
// changes and the money can go back.
func TestTicketPaymentReview_DateOrEventGone(t *testing.T) {
	for name, sql := range map[string]string{
		"date cancelled":           `UPDATE sessions SET status = 'cancelled' WHERE id = $1`,
		"event cancelled":          `UPDATE events SET status = 'cancelled' WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"date deleted":             `UPDATE sessions SET deleted_at = now() WHERE id = $1`,
		"event deleted":            `UPDATE events SET deleted_at = now() WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"date over":                `UPDATE sessions SET start_at = now() - interval '3 hours', end_at = now() - interval '1 minute' WHERE id = $1`,
		"cancelled event archived": `UPDATE events SET status = 'archived', cancelled_at = now() WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
	} {
		for _, live := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, live hold %v", name, live), func(t *testing.T) {
				f, ctx := newReviewFixture(t, "revgonedate", 0), t.Context()
				f.acceptRefunds()
				var p parkedPayment
				if live {
					p = f.parked(t, ctx, 0)
				} else {
					late, _, _ := startHostedCheckout(t, ctx, f.srv, f.hostedOrgFixture)
					p = f.parkLate(t, ctx, late)
				}
				mustExec(t, ctx, f.pool, sql, f.sessionID)
				before := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
				code, out := f.decide(p.intent, "succeeded")
				f.mustRefuse(t, "succeeded", code, out, "payment_intent.session_closed")
				if after := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); after != before {
					t.Fatalf("a refused decision changed %+v to %+v", before, after)
				}
				f.refund(t, ctx, p)
			})
		}
	}
}
