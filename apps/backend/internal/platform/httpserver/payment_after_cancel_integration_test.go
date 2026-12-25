//go:build integration

// payment_after_cancel_integration_test.go — a payment that arrives after its
// date was cancelled or its event was deleted (package dategone), against a
// live database and the real router, only the provider stubbed: the order is
// paid, no ticket exists, nothing is returned by itself, the buyer and the
// organizer are told once, and the usual refund returns all the ticket money.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ -run 'TestPaymentAfterCancel'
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
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/adminnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

// pacStart starts an unpaid checkout of two tickets.
func (e *rbiEnv) pacStart(t *testing.T, goods bool) (rbiSale, string) {
	t.Helper()
	extra := map[string]any{}
	if goods {
		extra["shop_items"], extra["age_confirmed"] = []any{checkoutShopItem(e.f.sessionID, e.variant, 1)}, true
	}
	start := lateStartCheckout(t, e.srv, e.f, extra)
	s := rbiSale{cs: uuid.MustParse(start.CheckoutSession.ID)}
	if err := e.pool.QueryRow(context.Background(), `SELECT o.id, p.id, o.reservation_id, p.amount, p.amount - p.shop_amount
		FROM orders o JOIN payment_intents p ON p.checkout_session_id = o.checkout_session_id
		WHERE o.checkout_session_id = $1`, s.cs).Scan(&s.order, &s.pay, &s.reservation, &s.paid, &s.tickets); err != nil {
		t.Fatal(err)
	}
	return s, start.CheckoutToken
}

func (e *rbiEnv) pacPay(t *testing.T, s rbiSale) (int, string) {
	req := e.f.webhook(t, s.cs.String(), 1, s.paid, e.f.apiKey)
	code, body := postAllPayWebhook(t, e.srv, e.f.configWebhookPath(), req)
	return code, string(body)
}

func (e *rbiEnv) mustPacPay(t *testing.T, s rbiSale) {
	t.Helper()
	e.stub.markPaid(t, s.cs.String())
	if code, body := e.pacPay(t, s); code != http.StatusOK {
		t.Fatalf("payment webhook = %d %s", code, body)
	}
}

func (e *rbiEnv) pacCancel() (int, map[string]any) {
	return e.call(http.MethodPatch, "/v1/organizations/"+e.f.orgID.String()+"/events/"+e.f.eventID.String()+"/sessions/"+e.f.sessionID.String(),
		map[string]any{"status": "cancelled"})
}

func (e *rbiEnv) mustPacCancel(t *testing.T) {
	t.Helper()
	if code, out := e.pacCancel(); code != http.StatusOK {
		t.Fatalf("cancel the date = %d %v", code, out)
	}
}

func pacEnv(t *testing.T, s rbiServer) *rbiEnv {
	t.Helper()
	e := s.env(t)
	e.exec(t, `UPDATE organizations SET contact_email = 'office@example.test' WHERE id = $1`, e.f.orgID)
	t.Cleanup(func() {
		c := context.Background()
		_, _ = e.pool.Exec(c, `UPDATE tickets SET refund_id = NULL WHERE session_id = $1`, e.f.sessionID)
		_, _ = e.pool.Exec(c, `DELETE FROM refund_events WHERE refund_id IN (SELECT id FROM refunds WHERE org_id = $1)`, e.f.orgID)
		_, _ = e.pool.Exec(c, `DELETE FROM refunds WHERE org_id = $1`, e.f.orgID)
		_, _ = e.pool.Exec(c, `DELETE FROM refund_batches WHERE org_id = $1`, e.f.orgID)
		_, _ = e.pool.Exec(c, `DELETE FROM session_change_notices WHERE change_id IN (SELECT id FROM session_changes WHERE session_id = $1)`, e.f.sessionID)
		_, _ = e.pool.Exec(c, `DELETE FROM session_changes WHERE session_id = $1`, e.f.sessionID)
	})
	return e
}

func pacJobs(t *testing.T, pool *pgxpool.Pool, job, pay string) (n int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'payment_intent_id' = $2`, job, pay).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// pacRecorded: the whole outcome of the rule, whatever ran before.
func (e *rbiEnv) pacRecorded(t *testing.T, s rbiSale) {
	t.Helper()
	e.mustIssue(t, s) // a stray issue job changes nothing
	e.ledgerAgrees(t)
	got := e.str(t, `SELECT o.status || ' ' || cs.state || ' ' || COALESCE(cs.payment_intent_id, '-') || ' ' || lp.late_case || ' ' || lp.outcome
		FROM orders o JOIN checkout_sessions cs ON cs.id = o.checkout_session_id JOIN late_payments lp ON lp.order_id = o.id WHERE o.id = $1`, s.order)
	if want := "paid completed " + s.pay.String() + " date_cancelled organizer_decides"; got != want {
		t.Errorf("state = %q, want %q", got, want)
	}
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1`, s.cs); n != 0 {
		t.Errorf("%d tickets for a cancelled date", n)
	}
	if n := e.n(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1`, s.pay); n != 0 {
		t.Errorf("%d refunds nobody asked for", n)
	}
	if n := e.n(t, `SELECT count(*) FROM session_seats WHERE session_id = $1 AND status <> 'available'`, e.f.sessionID); n != 0 {
		t.Errorf("%d places are still taken", n)
	}
	if n := e.n(t, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action = 'v1.ticket.issuance_voided'`, s.cs.String()); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
	if a, b := pacJobs(t, e.pool, latepayment.JobTypeEmail, s.pay.String()), pacJobs(t, e.pool, latepayment.JobTypeOrganizerNotice, s.pay.String()); a != 1 || b != 1 {
		t.Errorf("letters %d, notices %d; want one of each", a, b)
	}
}

func TestPaymentAfterCancel_GA(t *testing.T) {
	srv := newRBIServer(t)
	for _, c := range []struct {
		name   string
		before func(t *testing.T, e *rbiEnv, s rbiSale)
	}{
		{"hold alive", func(t *testing.T, e *rbiEnv, _ rbiSale) { e.mustPacCancel(t) }},
		{"hold expired after the cancellation", func(t *testing.T, e *rbiEnv, s rbiSale) {
			e.mustPacCancel(t)
			expireHold(t, t.Context(), e.pool, s.cs)
		}},
		{"hold expired before the cancellation", func(t *testing.T, e *rbiEnv, s rbiSale) {
			expireHold(t, t.Context(), e.pool, s.cs)
			e.mustPacCancel(t)
		}},
		{"only the order expired", func(t *testing.T, e *rbiEnv, s rbiSale) {
			e.mustPacCancel(t)
			e.exec(t, `UPDATE orders SET status = 'expired' WHERE id = $1`, s.order)
		}},
		{"event deleted", func(t *testing.T, e *rbiEnv, _ rbiSale) {
			// The delete is refused while buyers pay; this is what still slips through.
			e.exec(t, `UPDATE events SET deleted_at = now() WHERE id = $1`, e.f.eventID)
		}},
		{"date deleted", func(t *testing.T, e *rbiEnv, _ rbiSale) {
			e.exec(t, `UPDATE sessions SET deleted_at = now() WHERE id = $1`, e.f.sessionID)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := pacEnv(t, srv)
			s, token := e.pacStart(t, false)
			c.before(t, e, s)
			e.mustPacPay(t, s)
			if code, body := e.pacPay(t, s); code != http.StatusOK {
				t.Fatalf("repeat = %d %s", code, body)
			}
			e.pacRecorded(t, s)
			if st := getLateStatus(t, e.srv, token); st.Status != "needs_help" || st.LatePayment == nil || *st.LatePayment != latepayment.OutcomeOrganizerDecides {
				t.Errorf("public status = %+v", st)
			}
		})
	}
}

// The provider's own answer (the notification was lost) follows the same rule.
func TestPaymentAfterCancel_ReadBack(t *testing.T) {
	e := pacEnv(t, newRBIServer(t))
	s, _ := e.pacStart(t, false)
	e.mustPacCancel(t)
	e.stub.markPaid(t, s.cs.String())
	e.exec(t, `UPDATE payment_intents SET created_at = now() - interval '10 minutes' WHERE id = $1`, s.pay)
	rec := testPaymentRecoverer(e.pool, e.srv, e.stub)
	if rs, err := rec.ReconcileUnsettledPayments(t.Context(), 10); err != nil || rs.Settled != 1 {
		t.Fatalf("reconcile = %+v %v", rs, err)
	}
	e.pacRecorded(t, s)
}

func TestPaymentAfterCancel_NumberedSeats(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			f := newLateSeatsFixture(t, "pacs", 4, false)
			_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			lsExec(t, f.allpayFixture, `UPDATE sessions SET status = 'cancelled' WHERE id = $1`, f.sessionID)
			if expired {
				expireHold(t, t.Context(), f.pool, cs)
			}
			lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
			runIssueJobs(t, t.Context(), f.srv, cs)
			s := lsRead(t, f.allpayFixture, cs)
			if s.Order != "paid" || s.Outcome != latepayment.OutcomeOrganizerDecides || s.Tickets != 0 || s.Refunds != 0 ||
				s.PlacesHeld != 0 || s.PlacesSold != 0 || s.LiveHolds != 0 || s.Letters != 1 {
				t.Errorf("state = %+v", s)
			}
		})
	}
}

// The buyer who cancelled the order himself keeps the automatic refund.
func TestPaymentAfterCancel_BuyerCancelledFirst(t *testing.T) {
	e := pacEnv(t, newRBIServer(t))
	s, token := e.pacStart(t, false)
	if code, _ := postCancel(t, e.srv, token); code != http.StatusOK {
		t.Fatalf("buyer cancel = %d", code)
	}
	e.mustPacCancel(t)
	e.mustPacPay(t, s)
	if got := e.str(t, `SELECT late_case || ' ' || outcome FROM late_payments WHERE payment_intent_id = $1`, s.pay); got != "buyer_cancelled refund_requested" {
		t.Fatalf("late payment = %s", got)
	}
}

// Goods of the cart are paid for and handled as usual; nothing of them is
// returned or cancelled, and the ticket refund leaves their money alone.
func TestPaymentAfterCancel_CartWithGoods(t *testing.T) {
	srv := newRBIServer(t)
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%v", expired), func(t *testing.T) {
			e := pacEnv(t, srv)
			s, _ := e.pacStart(t, true)
			e.mustPacCancel(t)
			if expired {
				// The sweep keeps a cart with goods while its AllPay page may be
				// paid; the page counts as ended for it here.
				e.exec(t, `UPDATE payment_intents SET state = 'failed' WHERE id = $1`, s.pay)
				expireHold(t, t.Context(), e.pool, s.cs)
				e.exec(t, `UPDATE payment_intents SET state = 'created' WHERE id = $1`, s.pay)
				if st := e.str(t, `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, s.cs); st != "expired" {
					t.Fatalf("goods order after the sweeps = %s", st)
				}
			}
			e.mustPacPay(t, s)
			e.pacRecorded(t, s)
			if st := e.str(t, `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, s.cs); st != "paid" {
				t.Errorf("goods order = %s, want paid", st)
			}
			e.pacRefund(t, s)
			if st := e.str(t, `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, s.cs); st != "paid" {
				t.Errorf("goods order after the ticket refund = %s, want paid", st)
			}
		})
	}
}

// pacRefund refunds the order with the organizer's routes, as the screens do.
func (e *rbiEnv) pacRefund(t *testing.T, s rbiSale) {
	t.Helper()
	base := "/v1/organizations/" + e.f.orgID.String() + "/orders/" + s.order.String()
	code, card := e.call(http.MethodGet, base, nil)
	if code != http.StatusOK || card["tickets_not_issued_reason"] != "date_cancelled" || card["status"] != "paid" {
		t.Fatalf("card = %d reason %v status %v", code, card["tickets_not_issued_reason"], card["status"])
	}
	code, list := e.call(http.MethodGet, "/v1/organizations/"+e.f.orgID.String()+"/orders", nil)
	rows, _ := list["orders"].([]any)
	if code != http.StatusOK || len(rows) != 1 || rows[0].(map[string]any)["tickets_not_issued_reason"] != "date_cancelled" {
		t.Fatalf("list = %d %v", code, list)
	}
	code, opts := e.call(http.MethodGet, base+"/refund-options", nil)
	units, _ := opts["tickets"].([]any)
	if code != http.StatusOK || len(units) != 1 {
		t.Fatalf("refund options = %d %v", code, opts)
	}
	unit := units[0].(map[string]any)
	if unit["status"] != "not_issued" || unit["refundable"] != float64(s.tickets) || unit["ticket_id"] != s.order.String() {
		t.Fatalf("unit = %v, want the whole %d", unit, s.tickets)
	}
	items := []map[string]any{{"ticket_id": unit["ticket_id"], "amount": unit["refundable"]}}
	if code, out := e.call(http.MethodPost, base+"/refunds", map[string]any{"items": []map[string]any{{"ticket_id": s.order, "amount": s.tickets + 1}}, "reason": "too much"}); code != http.StatusConflict {
		t.Fatalf("more than was paid = %d %v", code, out)
	}
	code, out := e.call(http.MethodPost, base+"/refunds", map[string]any{"items": items, "reason": "the date was cancelled"})
	if code != http.StatusAccepted {
		t.Fatalf("refund = %d %v", code, out)
	}
	e.refundSweep(t)
	if got := e.stub.refundsOf(s.cs.String()); len(got) != 1 || got[0] != s.tickets {
		t.Errorf("the provider returned %v, want one refund of %d", got, s.tickets)
	}
	if st := e.str(t, `SELECT status FROM orders WHERE id = $1`, s.order); st != "refunded" {
		t.Errorf("order = %s, want refunded", st)
	}
	if code, out := e.call(http.MethodPost, base+"/refunds", map[string]any{"items": items, "reason": "again"}); code != http.StatusConflict {
		t.Errorf("a second refund = %d %v", code, out)
	}
	if n := e.n(t, `SELECT count(*) FROM worker_jobs WHERE job_type = 'refund.buyer_email' AND payload->>'batch_id' = $1`, fmt.Sprint(out["batch_id"])); n < 1 {
		t.Error("no refund letter was queued")
	}
}

func TestPaymentAfterCancel_OrganizerRefundAndRetry(t *testing.T) {
	srv := newRBIServer(t)
	t.Run("full", func(t *testing.T) {
		e := pacEnv(t, srv)
		s, _ := e.pacStart(t, false)
		e.mustPacCancel(t)
		e.mustPacPay(t, s)
		e.pacRefund(t, s)
	})
	t.Run("retry of a refused refund", func(t *testing.T) {
		e := pacEnv(t, srv)
		s, _ := e.pacStart(t, false)
		e.mustPacCancel(t)
		e.mustPacPay(t, s)
		org := "/v1/organizations/" + e.f.orgID.String()
		code, out := e.call(http.MethodPost, org+"/orders/"+s.order.String()+"/refunds", map[string]any{"items": []map[string]any{{"ticket_id": s.order}}, "reason": "r"})
		if code != http.StatusAccepted {
			t.Fatalf("refund = %d %v", code, out)
		}
		id := out["refunds"].([]any)[0].(map[string]any)["id"].(string)
		// The provider refused it: nothing moved.
		e.exec(t, `UPDATE refunds SET state = 'failed', failed_at = now(), provider_refund_id = NULL, succeeded_at = NULL, settled_at = NULL WHERE id = $1`, id)
		e.exec(t, `UPDATE orders SET status = 'paid' WHERE id = $1`, s.order)
		code, q := e.call(http.MethodGet, org+"/refunds/queue", nil)
		if code != http.StatusOK || !strings.Contains(fmt.Sprint(q), id) || !strings.Contains(fmt.Sprint(q), "retryable:true") {
			t.Fatalf("queue = %d %v", code, q)
		}
		if code, out := e.call(http.MethodPost, org+"/refunds/"+id+"/retry", map[string]any{}); code >= 300 {
			t.Fatalf("retry = %d %v", code, out)
		}
		e.refundSweep(t)
		if n := e.n(t, `SELECT count(*) FROM refunds WHERE order_id = $1 AND amount = $2`, s.order, s.tickets); n != 2 {
			t.Errorf("%d refund rows, want the refused one and its replacement", n)
		}
	})
}

// An order paid before the cancellation, tickets not issued yet: the
// cancellation sees it, its tickets are issued so it is refunded like the
// others, and the buyer gets the cancellation letter instead of the tickets.
func TestPaymentAfterCancel_PaidBeforeIsNotLost(t *testing.T) {
	e := pacEnv(t, newRBIServer(t))
	s, _ := e.pacStart(t, false)
	e.mustPacPay(t, s)
	code, out := e.pacCancel()
	if code != http.StatusOK {
		t.Fatalf("cancel = %d %v", code, out)
	}
	if ch, _ := out["change"].(map[string]any); ch == nil || ch["orders"] != float64(1) || ch["tickets"] != float64(2) {
		t.Fatalf("change = %v, want one order of two tickets", out["change"])
	}
	change := e.str(t, `SELECT id::text FROM session_changes WHERE session_id = $1`, e.f.sessionID)
	mail := &recordingSender{}
	letter := delivery.NewChangeEmailHandler(delivery.ChangeEmailOptions{HandlerOptions: delivery.HandlerOptions{Sender: mail, TicketQueries: gen.New(e.pool), CredentialQueries: gen.New(e.pool)}, DB: e.pool})
	payload := []byte(fmt.Sprintf(`{"change_id":%q,"order_id":%q}`, change, s.order))
	if err := letter(t.Context(), payload); err == nil {
		t.Error("the letter must wait for the tickets")
	}
	e.mustIssue(t, s)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != 2 {
		t.Errorf("%d tickets, want 2", n)
	}
	if n := e.n(t, `SELECT count(*) FROM delivery_jobs d JOIN tickets t ON t.id = d.ticket_id WHERE t.checkout_session_id = $1`, s.cs); n != 0 {
		t.Errorf("%d ticket letters for a cancelled date", n)
	}
	if err := letter(t.Context(), payload); err != nil || len(mail.sent()) != 1 {
		t.Errorf("cancellation letter: %v, sent %d", err, len(mail.sent()))
	}
	if n := e.n(t, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'order_id' = $2`, sessionchange.JobTypeChangeEmail, s.order.String()); n != 1 {
		t.Errorf("%d cancellation letters queued, want 1", n)
	}
	if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n != 0 {
		t.Error("an order paid before the cancellation is not a late payment")
	}
}

// Issuance is the last line of defence: an order paid after the cancellation
// by a way around the webhook gets no tickets either.
func TestPaymentAfterCancel_IssuanceRefuses(t *testing.T) {
	e := pacEnv(t, newRBIServer(t))
	s, _ := e.pacStart(t, false)
	e.mustPacPay(t, s)
	e.exec(t, `UPDATE sessions SET status = 'cancelled' WHERE id = $1`, e.f.sessionID)
	e.exec(t, `INSERT INTO session_changes (session_id, event_id, org_id, kinds, old_state, new_state, created_at)
		VALUES ($1, $2, $3, '{cancelled}', '{}', '{}', now() - interval '1 minute')`, e.f.sessionID, e.f.eventID, e.f.orgID)
	e.exec(t, `UPDATE orders SET paid_at = now() WHERE id = $1`, s.order)
	e.pacRecorded(t, s)
}

// Three equal deliveries at once, and a cancellation racing a payment.
func TestPaymentAfterCancel_Races(t *testing.T) {
	srv := newRBIServer(t)
	t.Run("parallel deliveries", func(t *testing.T) {
		e := pacEnv(t, srv)
		s, _ := e.pacStart(t, false)
		e.mustPacCancel(t)
		e.stub.markPaid(t, s.cs.String())
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() { e.pacPay(t, s) })
		}
		wg.Wait()
		e.mustPacPay(t, s)
		e.pacRecorded(t, s)
	})
	before, after := 0, 0
	for round := range 24 {
		e := pacEnv(t, srv)
		s, _ := e.pacStart(t, false)
		e.stub.markPaid(t, s.cs.String())
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(time.Duration(round%6) * 3 * time.Millisecond)
			e.pacPay(t, s)
		})
		wg.Go(func() {
			time.Sleep(time.Duration(round/4) * 3 * time.Millisecond)
			e.pacCancel()
		})
		wg.Wait()
		e.mustPacPay(t, s) // the provider repeats
		if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n == 1 {
			after++
			e.pacRecorded(t, s)
			if n := e.n(t, `SELECT count(*) FROM session_change_notices WHERE order_id = $1`, s.order); n != 0 {
				t.Errorf("round %d: two letters for one order", round)
			}
			continue
		}
		before++
		e.convert(t, s)
		e.mustIssue(t, s)
		e.ledgerAgrees(t)
		if n := e.n(t, `SELECT count(*) FROM session_change_notices WHERE order_id = $1`, s.order); n != 1 {
			t.Errorf("round %d: paid before the cancellation, %d cancellation letters, want 1", round, n)
		}
		if n := e.n(t, `SELECT count(*) FROM delivery_jobs d JOIN tickets t ON t.id = d.ticket_id WHERE t.checkout_session_id = $1`, s.cs); n != 0 {
			t.Errorf("round %d: %d ticket letters", round, n)
		}
	}
	t.Logf("paid before the cancellation %d, after %d", before, after)
	if before == 0 || after == 0 {
		t.Logf("the rounds met only one of the two orders of events")
	}
}

func TestPaymentAfterCancel_LettersAndNotice(t *testing.T) {
	e := pacEnv(t, newRBIServer(t))
	e.exec(t, `UPDATE organizations SET contact_phone = '+420777123456' WHERE id = $1`, e.f.orgID)
	s, _ := e.pacStart(t, false)
	e.mustPacCancel(t)
	e.mustPacPay(t, s)
	payload := []byte(fmt.Sprintf(`{"payment_intent_id":%q}`, s.pay))
	number := fmt.Sprint(e.n(t, `SELECT system_id FROM orders WHERE id = $1`, s.order))

	mail := &recordingSender{}
	buyer := delivery.NewLatePaymentEmailHandler(delivery.GrowthLetterOptions{Sender: mail, DB: e.pool})
	subjects := map[string]string{}
	for _, hidden := range []bool{false, true} {
		e.exec(t, `UPDATE organizations SET contact_phone_hidden = $2 WHERE id = $1`, e.f.orgID, hidden)
		for _, loc := range []string{"cs", "de", "en", "es", "et", "fi", "fr", "he", "hu", "lt", "lv", "pl", "ru", "uk"} {
			e.exec(t, `UPDATE checkout_sessions SET buyer_locale = $2 WHERE id = $1`, s.cs, loc)
			e.exec(t, `UPDATE late_payments SET buyer_notified_at = NULL WHERE payment_intent_id = $1`, s.pay)
			n := len(mail.sent())
			for range 2 { // a redelivered job mails nothing more
				if err := buyer(t.Context(), payload); err != nil {
					t.Fatalf("%s: %v", loc, err)
				}
			}
			got := mail.sent()
			if len(got) != n+1 {
				t.Fatalf("%s: %d letters, want one", loc, len(got)-n)
			}
			m := got[n]
			subjects[m.Subject] = loc
			for _, body := range []string{m.HTMLBody, m.TextBody} {
				if !strings.Contains(body, number) || !strings.Contains(body, "office@example.test") {
					t.Errorf("%s: the letter misses the order number or the contact", loc)
				}
				if strings.Contains(body, "777123456") == hidden {
					t.Errorf("%s: phone hidden %v, but the letter disagrees", loc, hidden)
				}
			}
			if m.ReplyTo != "office@example.test" {
				t.Errorf("%s: Reply-To %q", loc, m.ReplyTo)
			}
		}
	}
	if len(subjects) != 14 {
		t.Errorf("%d different subjects, want 14: %v", len(subjects), subjects)
	}

	notice := adminnotify.NewPaymentAfterCancelHandler(e.pool, adminnotify.PaymentAfterCancelOptions{
		Options: adminnotify.Options{Telegram: true}, EventCenterURL: "https://center.example.test"})
	for range 2 {
		if err := notice(t.Context(), payload); err != nil {
			t.Fatal(err)
		}
	}
	like := "%/orders/" + s.order.String() + "%"
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type LIKE 'admin_notify.%' AND payload::text LIKE $1`, like)
	})
	if n := e.n(t, `SELECT count(*) FROM worker_jobs WHERE job_type = 'admin_notify.email' AND payload::text LIKE $1`, like); n != 1 {
		t.Errorf("%d owner letters, want 1", n)
	}
	if st := e.str(t, `SELECT organizer_notice FROM late_payments WHERE payment_intent_id = $1`, s.pay); st != "sent" {
		t.Errorf("organizer_notice = %q", st)
	}

	// Nobody can be reached: the operator is alerted until a refund is made.
	e.exec(t, `UPDATE late_payments SET organizer_notice = '' WHERE payment_intent_id = $1`, s.pay)
	e.exec(t, `UPDATE memberships SET status = 'suspended' WHERE org_id = $1`, e.f.orgID)
	if err := notice(t.Context(), payload); err != nil {
		t.Fatal(err)
	}
	fp := "organizer_unreachable:" + s.pay.String()
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM ops_alerts WHERE fingerprint LIKE '%' || $1`, s.pay.String())
	})
	watch := opswatchdog.NewHandler(opswatchdog.Options{Pool: e.pool, Notifier: &embeddedRecordingNotifier{}})
	open := func() int64 {
		if err := watch(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		return e.n(t, `SELECT count(*) FROM ops_alerts WHERE fingerprint = $1 AND resolved_at IS NULL`, fp)
	}
	e.exec(t, `UPDATE orders SET paid_at = now() - interval '1 hour' WHERE id = $1`, s.order)
	e.exec(t, `UPDATE payment_intents SET succeeded_at = now() - interval '1 hour' WHERE id = $1`, s.pay)
	if n := open(); n != 1 {
		t.Errorf("%d alerts about an unreachable organizer, want 1", n)
	}
	if n := e.n(t, `SELECT count(*) FROM ops_alerts WHERE resolved_at IS NULL AND (fingerprint = 'paid_no_tickets:' || $1 OR fingerprint LIKE '%' || $2)`,
		s.order.String(), s.pay.String()); n != 1 {
		t.Errorf("%d alerts in all, want only that one", n)
	}
	e.exec(t, `UPDATE orders SET status = 'refunded' WHERE id = $1`, s.order)
	if n := open(); n != 0 {
		t.Error("the alert outlived the refund")
	}
}
