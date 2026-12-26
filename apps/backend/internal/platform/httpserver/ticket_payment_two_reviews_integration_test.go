//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// addReview files one more parked payment of p's checkout, full or not.
func (f *reviewFixture) addReview(t *testing.T, ctx context.Context, p parkedPayment, state string) parkedPayment {
	t.Helper()
	q := parkedPayment{cs: p.cs, total: p.total, provider: "cs_test_two_" + uuid.NewString()}
	if err := f.pool.QueryRow(ctx, `INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, provider_charge_ref, amount, currency, state, failure_code)
		VALUES ($1, $2, 'stripe', $3, $4, $5, 'EUR', $6::text, CASE WHEN $6::text = 'manual_review' THEN 'paid_after_failure' END) RETURNING id`,
		p.cs, f.orgID, q.provider, "pi_two_"+uuid.NewString(), p.total, state).Scan(&q.intent); err != nil {
		t.Fatal(err)
	}
	return q
}

// closeBy ends a parked payment without tickets and returns the HTTP status
// of the deciding request.
func (f *reviewFixture) closeBy(way string, p parkedPayment) (int, map[string]any) {
	if way == "failed" {
		return f.decide(p.intent, "failed")
	}
	code, out := f.staff(http.MethodPost, "/v1/refunds", fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR","reason":"review"}`, p.intent, p.total))
	if code != http.StatusCreated {
		return code, out
	}
	return f.staff(http.MethodPost, "/v1/refunds/"+out["refund"].(map[string]any)["id"].(string)+"/approve", "{}")
}

func (f *reviewFixture) mustClose(t *testing.T, way string, p parkedPayment) {
	t.Helper()
	if code, out := f.closeBy(way, p); code != http.StatusOK {
		t.Fatalf("closing by %s = %d %v; want 200", way, code, out)
	}
}

func (f *reviewFixture) assertClosedOnce(t *testing.T, ctx context.Context, p parkedPayment, wantIntent string) {
	t.Helper()
	m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider)
	if m.IntentState != wantIntent || m.Checkout != "abandoned" || m.Order != "cancelled" || m.IssueJobs != 0 {
		t.Fatalf("after the last decision: %+v; want the payment %s, the checkout and the order closed", m, wantIntent)
	}
	var cancelled int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM order_events e JOIN orders o ON o.id = e.order_id
		WHERE o.checkout_session_id = $1 AND e.type = 'cancelled'`, p.cs).Scan(&cancelled)
	if held, sold := placesOf(t, ctx, f.pool, f.sessionID); held != 0 || sold != 0 || cancelled != 1 {
		t.Fatalf("held %d sold %d, order cancelled %d times; want 0, 0 and once", held, sold, cancelled)
	}
}

var closedAs = map[string]string{"failed": "failed", "refund": "succeeded"}

// Two payments of one checkout wait for an operator. Either is closed first,
// in either way; the checkout, the order and the places stay for the other
// one, and the last decision closes them.
func TestTicketPaymentReview_TwoParkedPayments(t *testing.T) {
	f, ctx := newReviewFixture(t, "revtwo", 40), t.Context()
	f.acceptRefunds()
	for _, swap := range []bool{false, true} {
		for _, ways := range [][2]string{{"failed", "failed"}, {"failed", "refund"}, {"refund", "failed"}, {"refund", "refund"}} {
			t.Run(fmt.Sprintf("%s then %s, swapped %v", ways[0], ways[1], swap), func(t *testing.T) {
				a := f.parked(t, ctx, 0)
				b := f.addReview(t, ctx, a, "manual_review")
				if swap {
					a, b = b, a
				}
				f.mustClose(t, ways[0], a)
				if m := moneyFootprintOf(t, ctx, f.pool, b.cs, b.provider); m.IntentState != "manual_review" || m.Checkout != "manual_review" || m.Order != "manual_review" {
					t.Fatalf("after the first decision: %+v; want everything kept for the other payment", m)
				}
				if held, _ := placesOf(t, ctx, f.pool, f.sessionID); held != 2 {
					t.Fatalf("held %d after the first decision; want 2", held)
				}
				f.mustClose(t, ways[1], b)
				f.assertClosedOnce(t, ctx, b, closedAs[ways[1]])
			})
		}
	}
}

// Two operators close the two payments at the same moment.
func TestTicketPaymentReview_TwoParkedPaymentsAtOnce(t *testing.T) {
	const rounds = 16
	f, ctx := newReviewFixture(t, "revtwor", 20), t.Context()
	f.acceptRefunds()
	for i := range rounds {
		a := f.parked(t, ctx, 0)
		b := f.addReview(t, ctx, a, "manual_review")
		ways := [2]string{[]string{"failed", "refund"}[i%2], []string{"failed", "refund"}[i/2%2]}
		var codes [2]int
		var wg sync.WaitGroup
		for j, p := range []parkedPayment{a, b} {
			wg.Add(1)
			go func() { defer wg.Done(); codes[j], _ = f.closeBy(ways[j], p) }()
		}
		wg.Wait()
		if codes != [2]int{http.StatusOK, http.StatusOK} {
			t.Fatalf("round %d %v: codes %v; want both decided", i, ways, codes)
		}
		f.assertClosedOnce(t, ctx, a, closedAs[ways[0]])
		f.assertClosedOnce(t, ctx, b, closedAs[ways[1]])
	}
}

// A payment that was returned in full does not keep a later one from being
// closed, nor from being sold while the checkout is still open.
func TestTicketPaymentReview_AfterAReturnedPayment(t *testing.T) {
	f, ctx := newReviewFixture(t, "revaft", 20), t.Context()
	f.acceptRefunds()
	for _, way := range []string{"failed", "refund"} {
		a := f.parked(t, ctx, 0)
		f.mustClose(t, "refund", a)
		b := f.addReview(t, ctx, a, "manual_review")
		f.mustClose(t, way, b)
		f.assertClosedOnce(t, ctx, b, closedAs[way])
	}

	a := f.parked(t, ctx, 0)
	b := f.addReview(t, ctx, a, "manual_review")
	f.mustClose(t, "refund", a)
	// The refund is accepted, its own steps are not finished: they would
	// cancel the tickets of the checkout.
	mustExec(t, ctx, f.pool, `UPDATE refunds SET settled_at = NULL WHERE payment_intent_id = $1`, a.intent)
	code, out := f.decide(b.intent, "succeeded")
	f.mustRefuse(t, "succeeded next to an unfinished refund", code, out, "payment_intent.another_payment")
	mustExec(t, ctx, f.pool, `UPDATE refunds SET settled_at = now() WHERE payment_intent_id = $1`, a.intent)
	if code, out = f.decide(b.intent, "succeeded"); code != http.StatusOK {
		t.Fatalf("succeeded after the other payment was returned = %d %v; want 200", code, out)
	}
	runIssueJobs(t, ctx, f.srv, b.cs)
	if m := moneyFootprintOf(t, ctx, f.pool, b.cs, b.provider); m.Checkout != "completed" || m.Order != "paid" {
		t.Fatalf("after the sale: %+v", m)
	}
	var active int
	_ = f.pool.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, b.cs).Scan(&active)
	if active != 2 {
		t.Fatalf("active tickets = %d; want 2", active)
	}
}

// A payment that can still sell keeps the checkout open.
func TestTicketPaymentReview_AnotherPaymentMayStillSell(t *testing.T) {
	f, ctx := newReviewFixture(t, "revopen", 20), t.Context()
	for _, state := range []string{"requires_action", "processing", "authorized", "succeeded"} {
		a := f.parked(t, ctx, 0)
		other := f.addReview(t, ctx, a, state)
		before := moneyFootprintOf(t, ctx, f.pool, a.cs, a.provider)
		for _, decision := range []string{"failed", "succeeded"} {
			code, out := f.decide(a.intent, decision)
			f.mustRefuse(t, decision+" next to a payment in "+state, code, out, "payment_intent.another_payment")
		}
		if after := moneyFootprintOf(t, ctx, f.pool, a.cs, a.provider); after != before {
			t.Fatalf("a refused decision changed %+v to %+v", before, after)
		}
		mustExec(t, ctx, f.pool, `UPDATE payment_intents SET state = 'failed' WHERE id = $1`, other.intent)
		f.mustClose(t, "failed", a)
	}
}

// A failing event read while the payment was under review comes second to the
// operator who has just sold it.
func TestTicketPaymentReview_StaleFailureNeverOverwritesTheDecision(t *testing.T) {
	f, ctx := newReviewFixture(t, "revstale", 0), t.Context()
	p := f.parked(t, ctx, -100)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE payment_intents SET state = 'succeeded', succeeded_at = now() WHERE id = $1`, p.intent); err != nil {
		t.Fatal(err)
	}
	event := []byte(strings.Replace(string(stripeSessionEvent("checkout.session.expired", p.provider, "expired", "unpaid")), "evt_mc_", "evt_stale_", 1))
	done := make(chan int, 1)
	go func() {
		code, _ := postSignedWebhookTo(t, f.srv, f.configWebhookPath(), event, f.webhookSecret)
		done <- code
	}()
	// The event has read the payment as parked and waits for its row.
	for waited := false; !waited; time.Sleep(20 * time.Millisecond) {
		select {
		case code := <-done:
			t.Fatalf("the event did not wait for the decision (%d)", code)
		default:
		}
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%payment_intents%')`).Scan(&waited); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusInternalServerError {
		t.Errorf("the overtaken event = %d; want 500, so the provider sends it again", code)
	}
	if m := moneyFootprintOf(t, ctx, f.pool, p.cs, p.provider); m.IntentState != "succeeded" {
		t.Fatalf("the event overwrote the decision: %+v", m)
	}
	if code, body := postSignedWebhookTo(t, f.srv, f.configWebhookPath(), event, f.webhookSecret); code != http.StatusOK || processed(t, body) {
		t.Fatalf("the event sent again = %d %s; want 200 processed:false", code, body)
	}
}

// A payment no money stands behind can only be closed as failed: neither sold
// nor returned, so it never blocks the other payment of the checkout.
func TestTicketPaymentReview_NoMoneyBehindIt(t *testing.T) {
	f, ctx := newReviewFixture(t, "revnom", 40), t.Context()
	calls := f.acceptRefunds()
	for _, code := range []string{"allpay_test_payment_on_live_config"} { // allpay_order_not_found: TestTicketPaymentReview_UnknownOrder
		t.Run(code, func(t *testing.T) {
			empty := f.parked(t, ctx, 0)
			paid := f.addReview(t, ctx, empty, "manual_review")
			mustExec(t, ctx, f.pool, `UPDATE payment_intents SET failure_code = $2 WHERE id = $1`, empty.intent, code)
			var old uuid.UUID // a request written before this rule
			if err := f.pool.QueryRow(ctx, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency) VALUES ($1, $2, $3, 'EUR') RETURNING id`,
				empty.intent, f.orgID, empty.total).Scan(&old); err != nil {
				t.Fatal(err)
			}
			for what, do := range map[string]func() (int, map[string]any){
				"succeeded": func() (int, map[string]any) { return f.decide(empty.intent, "succeeded") },
				"a refund":  func() (int, map[string]any) { return f.closeBy("refund", empty) },
				"its approval": func() (int, map[string]any) {
					return f.staff(http.MethodPost, "/v1/refunds/"+old.String()+"/approve", "{}")
				},
			} {
				if st, out := do(); st != http.StatusConflict || prom0113Code(out) != "payment_intent.no_money" {
					t.Errorf("%s = %d %v; want 409 payment_intent.no_money", what, st, out)
				}
			}
			f.mustClose(t, "failed", empty)
			f.sell(t, ctx, paid)
			f.mustStand(t, ctx, "the other payment was sold", paid.cs)
			// Sold after a failure: the order card does not repeat the old reason.
			if p := f.cardPayment(t, ctx, paid.cs); p["state"] != "succeeded" || p["failure_code"] != nil || p["failure_message"] != nil {
				t.Errorf("order card: payment %v; want a succeeded one without a failure", p)
			}
		})
	}
	if *calls != 0 {
		t.Errorf("%d refunds were sent", *calls)
	}
}

// cardPayment is the payment the order card shows.
func (f *reviewFixture) cardPayment(t *testing.T, ctx context.Context, cs uuid.UUID) map[string]any {
	t.Helper()
	var order uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT id FROM orders WHERE checkout_session_id = $1`, cs).Scan(&order); err != nil {
		t.Fatal(err)
	}
	st, card := f.staff(http.MethodGet, "/v1/organizations/"+f.orgID.String()+"/orders/"+order.String(), "")
	p, _ := card["payment"].(map[string]any)
	if st != http.StatusOK || p == nil {
		t.Fatalf("order card = %d %v", st, card)
	}
	return p
}

// A payment that became succeeded only to be returned bought nothing: the
// order card goes on saying why it was parked.
func TestTicketPaymentReview_ReturnedPaymentKeepsItsReason(t *testing.T) {
	f, ctx := newReviewFixture(t, "revwhy", 20), t.Context()
	f.acceptRefunds()
	over := f.parked(t, ctx, 100)
	f.mustClose(t, "refund", over)
	first, second := f.paidTwice(t, ctx)
	f.mustClose(t, "refund", second)
	for what, p := range map[string]parkedPayment{"overpaid": over, "second payment": second} {
		var code string
		if err := f.pool.QueryRow(ctx, `SELECT failure_code FROM payment_intents WHERE id = $1`, p.intent).Scan(&code); err != nil {
			t.Fatal(err)
		}
		if c := f.cardPayment(t, ctx, p.cs); c["id"] != p.intent.String() || c["state"] != "succeeded" || c["failure_code"] != code {
			t.Errorf("%s: the card shows %v; want payment %s with %s", what, c, p.intent, code)
		}
	}
	f.mustStand(t, ctx, "the second payment was returned", first.cs)
}

// AllPay did not know the order when the notice came. Before the payment is
// sold or returned, the order is read there once more.
func TestTicketPaymentReview_UnknownOrder(t *testing.T) {
	rs := newRBIServer(t)
	for _, tc := range []struct {
		name  string
		goods bool
		way   string // how the payment ends once AllPay knows the order
	}{{"tickets, sold", false, "succeeded"}, {"tickets, returned", false, "refund"}, {"a cart with goods, sold", true, "succeeded"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := rs.env(t)
			s, _ := e.pacStart(t, tc.goods)
			id := s.cs.String()
			e.stub.set(func(st *stubAllPayServer) { delete(st.ledger, id) })
			if code, body := e.pacPay(t, s); code != http.StatusOK {
				t.Fatalf("notice = %d %s", code, body)
			}
			row := func() string {
				return e.str(t, `SELECT p.state || ' ' || COALESCE(p.failure_code, '') || ' ' || c.state || ' ' || o.status || ' ' ||
					(SELECT count(*) FROM refunds WHERE payment_intent_id = p.id AND state <> 'requested') || ' ' || (SELECT count(*) FROM payment_intent_events WHERE payment_intent_id = p.id)
					FROM payment_intents p JOIN checkout_sessions c ON c.id = p.checkout_session_id JOIN orders o ON o.checkout_session_id = c.id WHERE p.id = $1`, s.pay)
			}
			// Only an active hold lets an operator sell a cart with goods.
			if tc.goods {
				e.exec(t, `UPDATE reservations SET state = 'active' WHERE id = $1`, s.reservation)
			}
			before := row()
			if !strings.HasPrefix(before, "manual_review allpay_order_not_found ") {
				t.Fatalf("parked: %s", before)
			}
			old := e.str(t, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency) VALUES ($1, $2, $3, 'ILS') RETURNING id::text`, s.pay, e.f.orgID, s.paid)
			decide := func(state string) (int, map[string]any) {
				return e.call(http.MethodPost, "/v1/payment-intents/"+s.pay.String()+"/transition", map[string]any{"state": state})
			}
			refused := func(when, want string) {
				t.Helper()
				for what, do := range map[string]func() (int, map[string]any){
					"succeeded": func() (int, map[string]any) { return decide("succeeded") },
					"a refund": func() (int, map[string]any) {
						return e.call(http.MethodPost, "/v1/refunds", map[string]any{"payment_intent_id": s.pay, "amount": s.paid, "currency": "ILS"})
					},
					"its approval": func() (int, map[string]any) {
						return e.call(http.MethodPost, "/v1/refunds/"+old+"/approve", map[string]any{})
					},
				} {
					if code, out := do(); code != http.StatusConflict || prom0113Code(out) != "payment_intent."+want {
						t.Errorf("%s, %s = %d %v; want 409 %s", when, what, code, out, want)
					}
				}
				if after := row(); after != before {
					t.Fatalf("%s: a refusal changed %s to %s", when, before, after)
				}
			}
			refused("still unknown", "no_money")
			e.stub.set(func(st *stubAllPayServer) { st.down = true })
			refused("no answer", "provider_unreachable")
			e.stub.set(func(st *stubAllPayServer) { st.down = false })
			e.stub.paidOrder(e.f.login, id, s.paid-100, "ILS")
			refused("another amount", "refund_at_provider")
			if code, out := decide("failed"); code != http.StatusConflict || prom0113Code(out) != "payment_intent.provider_reports_paid" || row() != before {
				t.Fatalf("failed with another amount paid = %d %v; want 409 provider_reports_paid", code, out)
			}

			e.stub.paidOrder(e.f.login, id, s.paid, "ILS")
			if tc.way == "refund" {
				if err := e.approveRefund(old); err != nil {
					t.Fatal(err)
				}
				if st, code := refundOutcome(t, e.pool, old); st != "succeeded" || len(e.stub.refundsOf(id)) != 1 {
					t.Fatalf("refund = %s %s, AllPay returned %v", st, code, e.stub.refundsOf(id))
				}
				return
			}
			e.exec(t, `UPDATE refunds SET state = 'rejected' WHERE id = $1`, old)
			if code, out := decide("succeeded"); code != http.StatusOK {
				t.Fatalf("succeeded once AllPay knows the order = %d %v", code, out)
			}
			e.mustIssue(t, s)
			if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != 2 {
				t.Errorf("%d tickets; want 2", n)
			}
			if tc.goods && e.str(t, `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, s.cs) != "paid" {
				t.Error("the goods were not sold")
			}
		})
	}
}

// unknownOrder parks the payment of a new order AllPay does not know.
func (e *rbiEnv) unknownOrder(t *testing.T) rbiSale {
	t.Helper()
	s, _ := e.pacStart(t, false)
	e.stub.set(func(st *stubAllPayServer) { delete(st.ledger, s.cs.String()) })
	if code, body := e.pacPay(t, s); code != http.StatusOK {
		t.Fatalf("notice = %d %s", code, body)
	}
	if got := e.payState(t, s); got != "manual_review allpay_order_not_found" {
		t.Fatalf("parked: %s", got)
	}
	return s
}

func (e *rbiEnv) payState(t *testing.T, s rbiSale) string {
	return e.str(t, `SELECT state || ' ' || COALESCE(failure_code, '') FROM payment_intents WHERE id = $1`, s.pay)
}

func (e *rbiEnv) decidePay(s rbiSale, state string) (int, map[string]any) {
	return e.call(http.MethodPost, "/v1/payment-intents/"+s.pay.String()+"/transition", map[string]any{"state": state})
}

func (e *rbiEnv) askRefund(s rbiSale) (int, map[string]any) {
	return e.call(http.MethodPost, "/v1/refunds", map[string]any{"payment_intent_id": s.pay, "amount": s.paid, "currency": "ILS"})
}

// Another AllPay account, or a configuration nobody recorded, does not know the
// order: that is no answer.
func TestTicketPaymentReview_UnknownOrderAnotherAccount(t *testing.T) {
	rs := newRBIServer(t)
	for _, how := range []string{"keys edited in place", "configuration not recorded"} {
		t.Run(how, func(t *testing.T) {
			e := rs.env(t)
			s := e.unknownOrder(t)
			if how == "keys edited in place" {
				login := "exc-other-" + uuid.NewString()[:8]
				e.stub.account(login, "exc-other-key")
				e.exec(t, `UPDATE payment_provider_configs SET secrets = secrets || jsonb_build_object('merchant_id', $2::text, 'secret_key', 'exc-other-key'),
					updated_at = clock_timestamp() WHERE id = $1`, e.f.configID, login)
				e.stub.paidOrder(e.f.login, s.cs.String(), s.paid, "ILS") // in the old account
			} else {
				e.exec(t, `UPDATE payment_intents SET provider_config_id = NULL WHERE id = $1`, s.pay)
			}
			for what, do := range map[string]func() (int, map[string]any){
				"succeeded": func() (int, map[string]any) { return e.decidePay(s, "succeeded") },
				"a refund":  func() (int, map[string]any) { return e.askRefund(s) },
			} {
				if code, out := do(); code != http.StatusConflict || prom0113Code(out) != "payment_intent.provider_unreachable" {
					t.Errorf("%s = %d %v; want 409 provider_unreachable", what, code, out)
				}
			}
			if code, out := e.decidePay(s, "failed"); code != http.StatusOK || !strings.HasPrefix(e.payState(t, s), "failed") {
				t.Errorf("failed = %d %v; want 200", code, out)
			}
		})
	}
}

// Nobody is told to return money at the provider next to an open dispute.
func TestTicketPaymentReview_UnknownOrderDisputed(t *testing.T) {
	e := newRBIServer(t).env(t)
	s := e.unknownOrder(t)
	old := e.str(t, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency) VALUES ($1, $2, $3, 'ILS') RETURNING id::text`, s.pay, e.f.orgID, s.paid)
	e.exec(t, `INSERT INTO payment_disputes (org_id, provider, provider_dispute_id, channel, payment_intent_id, config_id,
			amount_minor, currency, reason, provider_status, state)
		SELECT org_id, 'allpay', 'dp_' || id::text, 'api', id, $2, amount, currency, 'fraudulent', 'needs_response', 'needs_response'
		  FROM payment_intents WHERE id = $1`, s.pay, e.f.configID)
	t.Cleanup(func() { cleanupDisputes(e.pool, e.f.orgID) })
	refund := map[string]func() (int, map[string]any){
		"a refund": func() (int, map[string]any) { return e.askRefund(s) },
		"its approval": func() (int, map[string]any) {
			return e.call(http.MethodPost, "/v1/refunds/"+old+"/approve", map[string]any{})
		},
	}
	disputed := func(when, what string, do func() (int, map[string]any)) {
		t.Helper()
		if code, out := do(); code != http.StatusConflict || prom0113Code(out) != "refund.payment_disputed" {
			t.Errorf("%s, %s = %d %v; want 409 refund.payment_disputed", when, what, code, out)
		}
	}
	for what, do := range refund {
		disputed("still unknown", what, do)
	}
	e.stub.paidOrder(e.f.login, s.cs.String(), s.paid-100, "ILS")
	for what, do := range refund {
		disputed("another amount", what, do)
	}
	disputed("another amount", "succeeded", func() (int, map[string]any) { return e.decidePay(s, "succeeded") })
	if got := e.payState(t, s); got != "manual_review allpay_order_not_found" {
		t.Fatalf("refusals changed the payment to %s", got)
	}
	// The bank took the money: AllPay's status does not keep the payment open.
	e.exec(t, `UPDATE payment_disputes SET state = 'closed', outcome = 'lost', provider_status = 'lost', closed_at = now() WHERE payment_intent_id = $1`, s.pay)
	if code, out := e.decidePay(s, "failed"); code != http.StatusOK {
		t.Errorf("failed after the lost dispute = %d %v; want 200", code, out)
	}
}

// "failed" is refused only when AllPay has the order as paid.
func TestTicketPaymentReview_UnknownOrderClosed(t *testing.T) {
	rs := newRBIServer(t)
	for _, tc := range []struct {
		name string
		set  func(e *rbiEnv, s rbiSale)
		want int
	}{
		{"paid", func(e *rbiEnv, s rbiSale) { e.stub.paidOrder(e.f.login, s.cs.String(), s.paid, "ILS") }, http.StatusConflict},
		{"no answer", func(e *rbiEnv, _ rbiSale) { e.stub.set(func(st *stubAllPayServer) { st.down = true }) }, http.StatusOK},
		{"dead keys", func(e *rbiEnv, _ rbiSale) { e.stub.account(e.f.login, "exc-changed") }, http.StatusOK},
		{"not found", func(*rbiEnv, rbiSale) {}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := rs.env(t)
			s := e.unknownOrder(t)
			tc.set(e, s)
			defer e.stub.set(func(st *stubAllPayServer) { st.down = false })
			code, out := e.decidePay(s, "failed")
			if code != tc.want {
				t.Fatalf("failed = %d %v; want %d", code, out, tc.want)
			}
			state := e.str(t, `SELECT p.state || ' ' || o.status FROM payment_intents p JOIN orders o ON o.checkout_session_id = p.checkout_session_id WHERE p.id = $1`, s.pay)
			if tc.want == http.StatusOK {
				if state != "failed cancelled" {
					t.Errorf("after failed: %s", state)
				}
				return
			}
			if prom0113Code(out) != "payment_intent.provider_reports_paid" || !strings.HasPrefix(state, "manual_review ") {
				t.Errorf("refused with %v, now %s", out, state)
			}
		})
	}
}
