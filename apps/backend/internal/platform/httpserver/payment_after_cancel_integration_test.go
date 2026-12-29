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
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/adminnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport/xlsxtest"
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
	if a, b := pacJobs(t, e.pool, latepayment.JobTypeDateCancelledEmail, s.pay.String()), pacJobs(t, e.pool, latepayment.JobTypeOrganizerNotice, s.pay.String()); a != 1 || b != 1 {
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
		// The buyer's letter names the order: there was never a ticket.
		batch := e.str(t, `SELECT id::text FROM refund_batches WHERE order_id = $1 ORDER BY created_at LIMIT 1`, s.order)
		number := fmt.Sprint(e.n(t, `SELECT system_id FROM orders WHERE id = $1`, s.order))
		mail := &recordingSender{}
		letter := delivery.NewRefundEmailHandler(delivery.RefundEmailOptions{HandlerOptions: delivery.HandlerOptions{Sender: mail, TicketQueries: gen.New(e.pool), CredentialQueries: gen.New(e.pool)}, DB: e.pool})
		e.exec(t, `UPDATE checkout_sessions SET buyer_locale = 'en' WHERE id = $1`, s.cs)
		if err := letter(t.Context(), []byte(fmt.Sprintf(`{"batch_id":%q}`, batch))); err != nil || len(mail.sent()) != 1 {
			t.Fatalf("refund letter: %v, sent %d", err, len(mail.sent()))
		}
		for _, body := range []string{mail.sent()[0].HTMLBody, mail.sent()[0].TextBody} {
			if !strings.Contains(body, "Order "+number) || strings.Contains(body, "Refunded tickets") || strings.Contains(body, "Ticket :") || strings.Contains(body, "Ticket <") {
				t.Errorf("the refund letter speaks of tickets: %s", body)
			}
		}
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

// eventStatus moves the whole event with the organizer's route.
func (e *rbiEnv) eventStatus(to string) (int, map[string]any) {
	return e.call(http.MethodPost, "/v1/organizations/"+e.f.orgID.String()+"/events/"+e.f.eventID.String()+"/status", map[string]any{"status": to})
}

func (e *rbiEnv) mustEventStatus(t *testing.T, to string) {
	t.Helper()
	if code, out := e.eventStatus(to); code != http.StatusOK {
		t.Fatalf("event %s = %d %v", to, code, out)
	}
}

// pacIssued: the order was paid before the cancellation, both tickets exist
// and nobody has to decide anything.
func (e *rbiEnv) pacIssued(t *testing.T, s rbiSale, ticketLetters int64) {
	t.Helper()
	e.convert(t, s)
	e.mustIssue(t, s)
	e.ledgerAgrees(t)
	if n := e.n(t, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND status = 'active'`, s.cs); n != 2 {
		t.Errorf("%d tickets, want 2", n)
	}
	if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n != 0 {
		t.Error("an order paid before the cancellation is not a late payment")
	}
	if n := e.n(t, `SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action = 'v1.ticket.issuance_voided'`, s.cs.String()); n != 0 {
		t.Error("the issuance was given up")
	}
	if n := e.n(t, `SELECT count(*) FROM delivery_jobs d JOIN tickets t ON t.id = d.ticket_id WHERE t.checkout_session_id = $1`, s.cs); (n > 0) != (ticketLetters > 0) {
		t.Errorf("%d ticket letters, want some: %v", n, ticketLetters > 0)
	}
}

// The whole event is cancelled and its dates stay as they are: a payment after
// it follows the same rule, an order paid before it keeps its tickets.
func TestPaymentAfterCancel_WholeEvent(t *testing.T) {
	srv := newRBIServer(t)
	run := func(name string, f func(t *testing.T, e *rbiEnv, s rbiSale)) {
		t.Run(name, func(t *testing.T) {
			e := pacEnv(t, srv)
			s, _ := e.pacStart(t, false)
			f(t, e, s)
			if n := e.n(t, `SELECT count(*) FROM session_change_notices n JOIN session_changes c ON c.id = n.change_id
				WHERE c.session_id = $1 AND NOT ('cancelled' = ANY (c.kinds))`, e.f.sessionID); n != 0 {
				t.Error("the event cancellation wrote to the buyers")
			}
		})
	}
	noTime := func(t *testing.T, e *rbiEnv) { // what an older image writes
		e.exec(t, `UPDATE events SET status = 'cancelled', cancelled_at = NULL WHERE id = $1`, e.f.eventID)
	}
	run("webhook after it", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustEventStatus(t, "cancelled")
		if n := e.n(t, `SELECT count(*) FROM sessions WHERE id = $1 AND status = 'cancelled'`, e.f.sessionID); n != 0 {
			t.Error("the event cancellation cancelled the date")
		}
		e.mustPacPay(t, s)
		e.pacRecorded(t, s)
	})
	run("read back after it", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustEventStatus(t, "cancelled")
		e.stub.markPaid(t, s.cs.String())
		e.exec(t, `UPDATE payment_intents SET created_at = now() - interval '10 minutes' WHERE id = $1`, s.pay)
		if rs, err := testPaymentRecoverer(e.pool, e.srv, e.stub).ReconcileUnsettledPayments(t.Context(), 10); err != nil || rs.Settled != 1 {
			t.Fatalf("reconcile = %+v %v", rs, err)
		}
		e.pacRecorded(t, s)
	})
	run("webhook after it, unknown time", func(t *testing.T, e *rbiEnv, s rbiSale) {
		noTime(t, e)
		e.mustPacPay(t, s)
		e.pacRecorded(t, s)
	})
	run("cancelled then archived", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustEventStatus(t, "cancelled")
		e.mustEventStatus(t, "archived")
		e.mustPacPay(t, s)
		e.pacRecorded(t, s)
	})
	run("cancelled at an unknown time, then archived", func(t *testing.T, e *rbiEnv, s rbiSale) {
		noTime(t, e)
		e.mustEventStatus(t, "archived")
		e.mustPacPay(t, s)
		e.pacRecorded(t, s)
	})
	run("paid, cancelled at an unknown time, then archived", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustPacPay(t, s)
		noTime(t, e)
		e.mustEventStatus(t, "archived")
		e.pacIssued(t, s, 1)
	})
	for _, st := range []string{"archived", "draft"} {
		run("only "+st, func(t *testing.T, e *rbiEnv, s rbiSale) {
			e.mustEventStatus(t, st)
			e.mustPacPay(t, s)
			e.pacIssued(t, s, 1)
		})
	}
	run("taken off sale then archived during payment", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustEventStatus(t, "draft")
		e.mustEventStatus(t, "archived")
		e.mustPacPay(t, s)
		e.pacIssued(t, s, 1)
	})
	run("paid before it, issued after", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustPacPay(t, s)
		e.mustEventStatus(t, "cancelled")
		// The clock of the application runs ahead of the database.
		e.exec(t, `UPDATE orders SET paid_at = now() + interval '5 seconds' WHERE id = $1`, s.order)
		e.pacIssued(t, s, 1)
	})
	run("paid before it, issued after, unknown time", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustPacPay(t, s)
		noTime(t, e)
		e.pacIssued(t, s, 1)
	})
	for _, how := range []string{"cancelled", "deleted"} {
		run("paid, then the date is cancelled, then the event is "+how, func(t *testing.T, e *rbiEnv, s rbiSale) {
			e.mustPacPay(t, s)
			e.mustPacCancel(t)
			if how == "cancelled" {
				e.mustEventStatus(t, "cancelled")
			} else {
				e.exec(t, `UPDATE events SET deleted_at = now() WHERE id = $1`, e.f.eventID)
			}
			e.pacIssued(t, s, 0)
			if n := e.n(t, `SELECT count(*) FROM session_change_notices WHERE order_id = $1`, s.order); n != 1 {
				t.Errorf("%d letters about the cancelled date, want 1", n)
			}
		})
	}
	run("paid, then the event is cancelled, then the date", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustPacPay(t, s)
		e.mustEventStatus(t, "cancelled")
		e.mustPacCancel(t)
		e.pacIssued(t, s, 0)
	})
	run("the event is cancelled, paid, then the date is cancelled", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustEventStatus(t, "cancelled")
		e.mustPacPay(t, s)
		e.mustPacCancel(t)
		e.pacRecorded(t, s)
		if n := e.n(t, `SELECT count(*) FROM session_change_notices WHERE order_id = $1`, s.order); n != 0 {
			t.Error("two letters for one order")
		}
	})
	for _, paymentFirst := range []bool{true, false} {
		run(fmt.Sprintf("both at once, payment first %v", paymentFirst), func(t *testing.T, e *rbiEnv, s rbiSale) {
			e.stub.markPaid(t, s.cs.String())
			e.inOrder(t, paymentFirst, func() { e.pacPay(t, s) }, func() { e.eventStatus("cancelled") })
			e.mustPacPay(t, s)
			if paymentFirst {
				e.pacIssued(t, s, 1)
			} else {
				e.pacRecorded(t, s)
			}
		})
	}
}

// The hold ended, the buyer took the places again with /recover, and then the
// date or the event went: the payment of the first page finds a live hold. A
// date that is over sends the money back.
func TestPaymentAfterCancel_RecoveredHold(t *testing.T) {
	for name, sql := range map[string]string{
		"date cancelled":  `UPDATE sessions SET status = 'cancelled' WHERE id = $1`,
		"event cancelled": `UPDATE events SET status = 'cancelled' WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"event deleted":   `UPDATE events SET deleted_at = now() WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"date over":       `UPDATE sessions SET start_at = now() - interval '3 hours', end_at = now() - interval '1 minute' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCart(t)
			c.recovered(t)
			lsExec(t, c.allpayFixture, sql, c.sessionID)
			c.paid(t)
			s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t)
			if s.Late != 1 || s.Letters != 1 || s.Tickets != 0 || s.LiveHolds != 0 || s.PlacesHeld != 0 || s.PlacesSold != 0 {
				t.Errorf("%+v; want no tickets, the hold closed and one letter", s)
			}
			if name == "date over" {
				if s.Outcome != "refund_requested" || s.Reason != "date_over" || s.Refunded != s.Paid || g.Sold != 0 || g.Stock != 4 {
					t.Errorf("%+v, goods %+v; want the whole payment on its way back", s, g)
				}
				return
			}
			if s.Order != "paid" || s.Outcome != latepayment.OutcomeOrganizerDecides || s.Refunds != 0 || g.shelf() != (lcGoods{Order: "paid", Stock: 3, Sold: 1}) {
				t.Errorf("%+v, goods %+v; want the organizer to decide about the tickets and the goods sold", s, g)
			}
		})
	}
}

// An operator decides about a cart of tickets and goods that waits for review
// with a live hold, and nobody can go to its date: 409, neither the tickets nor
// the goods are sold. After the money went back at the provider "failed" closes
// the whole cart.
func TestPaymentAfterCancel_OperatorCart(t *testing.T) {
	for name, sql := range map[string]string{
		"date cancelled":  `UPDATE sessions SET status = 'cancelled' WHERE id = $1`,
		"event cancelled": `UPDATE events SET status = 'cancelled' WHERE id = (SELECT event_id FROM sessions WHERE id = $1)`,
		"date over":       `UPDATE sessions SET start_at = now() - interval '3 hours', end_at = now() - interval '1 minute' WHERE id = $1`,
		"still on":        `SELECT $1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newLiveCart(t)
			lsExec(t, c.allpayFixture, `UPDATE payment_intents SET state = 'failed' WHERE checkout_session_id = $1`, c.cs)
			// Only an active hold lets an operator sell the cart.
			lsExec(t, c.allpayFixture, `UPDATE reservations SET state = 'active' WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, c.cs)
			if code, body := postAllPayWebhook(t, c.srv, c.configWebhookPath(), lsNotice(t, c.allpayFixture, c.stub, c.cs.String())); code != http.StatusOK {
				t.Fatalf("notice = %d %s", code, body)
			}
			before, goods := lsRead(t, c.allpayFixture, c.cs), c.goods(t)
			if before.Checkout != "manual_review" || before.Order != "manual_review" || goods.Order != "manual_review" || before.LiveHolds != 1 {
				t.Fatalf("parked: %+v, goods %+v", before, goods)
			}
			lsExec(t, c.allpayFixture, sql, c.sessionID)

			q := gen.New(c.pool)
			h := hcheckout.New(q, q, q, q, q, q, q, q, q, q, c.pool, slog.New(slog.NewTextHandler(io.Discard, nil)),
				hcheckout.PricingRules{}, "", "", nil, nil, nil).WithShopPayments(shop.New(c.pool, nil)).
				WithRowOrgAccess(func(_ http.ResponseWriter, _ *http.Request, id uuid.UUID, _ bool, _, _ string) bool {
					return id == c.orgID
				})
			r := chi.NewRouter()
			r.Post("/{id}", h.HandleTransitionPaymentIntent)
			var pay string
			if err := c.pool.QueryRow(t.Context(), `SELECT id::text FROM payment_intents WHERE checkout_session_id = $1`, c.cs).Scan(&pay); err != nil {
				t.Fatal(err)
			}
			decide := func(state string) (int, string) {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequestWithContext(auth.WithActor(t.Context(), auth.Actor{ID: uuid.NewString()}),
					http.MethodPost, "/"+pay, strings.NewReader(`{"state":"`+state+`"}`)))
				return w.Code, w.Body.String()
			}
			if name == "still on" {
				// A cart nobody charged for is not sold.
				lsExec(t, c.allpayFixture, `UPDATE payment_intents SET failure_code = 'allpay_test_payment_on_live_config' WHERE checkout_session_id = $1`, c.cs)
				if code, body := decide("succeeded"); code != http.StatusConflict || !strings.Contains(body, "payment_intent.no_money") {
					t.Fatalf("succeeded without money = %d %s; want 409 no_money", code, body)
				}
				lsExec(t, c.allpayFixture, `UPDATE payment_intents SET failure_code = 'paid_after_failure' WHERE checkout_session_id = $1`, c.cs)
			}
			code, body := decide("succeeded")
			if name == "still on" {
				if g := c.goods(t); code != http.StatusOK || g.shelf() != (lcGoods{Order: "paid", Stock: 3, Sold: 1}) {
					t.Fatalf("succeeded = %d %s, goods %+v; want a sale", code, body, g)
				}
				return
			}
			if code != http.StatusConflict || !strings.Contains(body, "payment_intent.session_closed") {
				t.Fatalf("succeeded = %d %s; want 409 session_closed", code, body)
			}
			if s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t); !reflect.DeepEqual(s, before) || g != goods {
				t.Fatalf("a refused decision changed\n%+v %+v to\n%+v %+v", before, goods, s, g)
			}
			if code, body := decide("failed"); code != http.StatusOK {
				t.Fatalf("failed after the refusal = %d %s", code, body)
			}
			if s, g := lsRead(t, c.allpayFixture, c.cs), c.goods(t); s.Checkout != "abandoned" || s.Order != "cancelled" || s.LiveHolds != 0 ||
				s.PlacesHeld != 0 || g.Order != "cancelled" || g.Stock != 4 || g.Held != 0 || g.Sold != 0 {
				t.Errorf("closed: %+v, goods %+v", s, g)
			}
		})
	}
}

// inOrder runs a payment and a cancellation that both wait for the row of the
// date, in a known order: the first to queue gets it first.
func (e *rbiEnv) inOrder(t *testing.T, paymentFirst bool, pay, cancel func()) {
	t.Helper()
	tx, err := e.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`, e.f.sessionID); err != nil {
		t.Fatal(err)
	}
	steps := []func(){pay, cancel}
	if !paymentFirst {
		steps[0], steps[1] = cancel, pay
	}
	var wg sync.WaitGroup
	for i, step := range steps {
		wg.Go(step)
		deadline := time.Now().Add(15 * time.Second)
		for e.n(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) <= int64(i) {
			if time.Now().After(deadline) {
				t.Fatalf("step %d does not wait for the date", i)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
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
	// check says which of the two orders of events happened and that it is
	// complete either way.
	check := func(t *testing.T, e *rbiEnv, s rbiSale) (paidBefore bool) {
		t.Helper()
		e.mustPacPay(t, s) // the provider repeats
		if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n == 1 {
			e.pacRecorded(t, s)
			if n := e.n(t, `SELECT count(*) FROM session_change_notices WHERE order_id = $1`, s.order); n != 0 {
				t.Error("two letters for one order")
			}
			return false
		}
		e.convert(t, s)
		e.mustIssue(t, s)
		e.ledgerAgrees(t)
		if n := e.n(t, `SELECT count(*) FROM session_change_notices WHERE order_id = $1`, s.order); n != 1 {
			t.Errorf("paid before the cancellation, %d cancellation letters, want 1", n)
		}
		if n := e.n(t, `SELECT count(*) FROM delivery_jobs d JOIN tickets t ON t.id = d.ticket_id WHERE t.checkout_session_id = $1`, s.cs); n != 0 {
			t.Errorf("%d ticket letters", n)
		}
		return true
	}
	// Both wait for the row of the date, in a known order: the first to queue
	// gets it first.
	for _, paymentFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("payment first %v", paymentFirst), func(t *testing.T) {
			e := pacEnv(t, srv)
			s, _ := e.pacStart(t, false)
			e.stub.markPaid(t, s.cs.String())
			e.inOrder(t, paymentFirst, func() { e.pacPay(t, s) }, func() { e.pacCancel() })
			if got := check(t, e, s); got != paymentFirst {
				t.Errorf("paid before the cancellation = %v, want %v", got, paymentFirst)
			}
		})
	}
	before, after := 0, 0
	for round := range 36 {
		e := pacEnv(t, srv)
		s, _ := e.pacStart(t, false)
		e.stub.markPaid(t, s.cs.String())
		var wg sync.WaitGroup
		wg.Go(func() { e.pacPay(t, s) })
		wg.Go(func() {
			time.Sleep(time.Duration(round%12) * 12 * time.Millisecond)
			e.pacCancel()
		})
		wg.Wait()
		if check(t, e, s) {
			before++
		} else {
			after++
		}
	}
	t.Logf("paid before the cancellation %d, after %d", before, after)
}

// A cancellation of the event, edits of the event that also write its dates, a
// payment and a write of the date, all at once: none of them is refused by a
// deadlock.
func TestPaymentAfterCancel_EventEditAtOnce(t *testing.T) {
	srv := newRBIServer(t)
	for range 20 {
		e := pacEnv(t, srv)
		s, _ := e.pacStart(t, false)
		e.stub.markPaid(t, s.cs.String())
		url := "/v1/organizations/" + e.f.orgID.String() + "/events/" + e.f.eventID.String()
		var wg sync.WaitGroup
		start := make(chan struct{})
		at := func(what string, f func() (int, any)) {
			wg.Go(func() {
				<-start
				if code, out := f(); code != http.StatusOK {
					t.Errorf("%s = %d %v", what, code, out)
				}
			})
		}
		at("cancel the event", func() (int, any) { code, out := e.eventStatus("cancelled"); return code, out })
		at("pay", func() (int, any) { code, out := e.pacPay(t, s); return code, out })
		at("write the date", func() (int, any) {
			if _, err := e.pool.Exec(t.Context(), `UPDATE sessions SET updated_at = now() WHERE id = $1`, e.f.sessionID); err != nil {
				return 0, err
			}
			return http.StatusOK, nil
		})
		for _, body := range []map[string]any{
			{"description": "New text"}, {"email_note": "Come early"}, {"series_id": nil}, {"name": "New name"},
		} {
			body["clear_session_overrides"] = true
			at(fmt.Sprintf("edit %v", body), func() (int, any) { code, out := e.call(http.MethodPatch, url, body); return code, out })
		}
		close(start)
		wg.Wait()
		if t.Failed() {
			return
		}
		if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n == 1 {
			e.pacRecorded(t, s)
		} else {
			e.pacIssued(t, s, 1)
		}
	}
}

// The provider first says that the payment failed and then that it is paid. For
// a date that is gone the organizer decides, as on every such payment; for a
// date that takes place, and for another amount, an operator does.
func TestPaymentAfterCancel_FailedFirst(t *testing.T) {
	srv := newRBIServer(t)
	failed := func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.exec(t, `UPDATE payment_intents SET state = 'failed', failed_at = now(), failure_code = 'session_expired' WHERE id = $1`, s.pay)
	}
	states := func(t *testing.T, e *rbiEnv, s rbiSale) string {
		return e.str(t, `SELECT p.state || ' ' || COALESCE(p.failure_code, '-') || ' ' || cs.state || ' ' || o.status FROM payment_intents p
			JOIN checkout_sessions cs ON cs.id = p.checkout_session_id JOIN orders o ON o.checkout_session_id = cs.id WHERE p.id = $1`, s.pay)
	}
	for name, gone := range map[string]func(t *testing.T, e *rbiEnv, s rbiSale){
		"date cancelled":  func(t *testing.T, e *rbiEnv, _ rbiSale) { e.mustPacCancel(t) },
		"event cancelled": func(t *testing.T, e *rbiEnv, _ rbiSale) { e.mustEventStatus(t, "cancelled") },
		"hold expired": func(t *testing.T, e *rbiEnv, s rbiSale) {
			e.mustPacCancel(t)
			expireHold(t, t.Context(), e.pool, s.cs)
		},
	} {
		for _, goods := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, goods %v", name, goods), func(t *testing.T) {
				e := pacEnv(t, srv)
				s, _ := e.pacStart(t, goods)
				failed(t, e, s)
				gone(t, e, s)
				e.mustPacPay(t, s)
				e.pacRecorded(t, s)
				before := states(t, e, s)
				if !strings.HasPrefix(before, "succeeded ") {
					t.Errorf("state = %s, want a succeeded payment", before)
				}
				e.mustPacPay(t, s)
				e.pacRecorded(t, s)
				if after := states(t, e, s); after != before {
					t.Errorf("a repeated notice moved %q to %q", before, after)
				}
				if goods {
					if st := e.str(t, `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, s.cs); st != "paid" {
						t.Errorf("goods order = %s, want paid", st)
					}
				}
				e.pacRefund(t, s)
			})
		}
	}
	parked := func(name, code string, prepare func(t *testing.T, e *rbiEnv, s rbiSale)) {
		t.Run(name, func(t *testing.T) {
			e := pacEnv(t, srv)
			s, _ := e.pacStart(t, false)
			failed(t, e, s)
			prepare(t, e, s)
			e.mustPacPay(t, s)
			if got := states(t, e, s); !strings.HasPrefix(got, "manual_review "+code+" ") {
				t.Errorf("state = %s, want it parked as %s", got, code)
			}
			if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n != 0 {
				t.Error("a parked payment was given to the organizer")
			}
		})
	}
	parked("the date takes place", "paid_after_failure", func(*testing.T, *rbiEnv, rbiSale) {})
	parked("another amount", "paid_amount_mismatch", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.mustPacCancel(t)
		// The provider's own answer still names what the buyer was charged.
		e.exec(t, `UPDATE payment_intents SET amount = amount + 1 WHERE id = $1`, s.pay)
	})
	parked("the buyer cancelled the order", "paid_after_failure", func(t *testing.T, e *rbiEnv, s rbiSale) {
		e.exec(t, `UPDATE orders SET status = 'cancelled' WHERE id = $1`, s.order)
		e.mustPacCancel(t)
	})
}

// An operator closed the parked payment as failed, because the money went back
// in the provider's dashboard. The date is cancelled later and the provider
// sends one more paid notice, of another type: a person decides again. As a
// succeeded payment it could be returned a second time.
func TestPaymentAfterCancel_OperatorClosedIt(t *testing.T) {
	srv := newRBIServer(t)
	for _, parked := range []bool{true, false} {
		t.Run(fmt.Sprintf("parked before %v", parked), func(t *testing.T) {
			e := pacEnv(t, srv)
			s, _ := e.pacStart(t, false)
			expireHold(t, t.Context(), e.pool, s.cs)
			e.exec(t, `UPDATE payment_intents SET state = 'failed', failed_at = now() WHERE id = $1`, s.pay)
			state := func(want string) {
				t.Helper()
				if got := e.str(t, `SELECT state || ' ' || COALESCE(failure_code, '-') FROM payment_intents WHERE id = $1`, s.pay); got != want {
					t.Fatalf("payment = %s, want %s", got, want)
				}
			}
			if parked {
				e.mustPacPay(t, s)
				state("manual_review paid_after_failure")
			} else { // the ordinary transition of a payment nobody parked
				e.exec(t, `UPDATE payment_intents SET state = 'processing', failed_at = NULL WHERE id = $1`, s.pay)
			}
			if code, out := e.call(http.MethodPost, "/v1/payment-intents/"+s.pay.String()+"/transition", map[string]any{"state": "failed"}); code != http.StatusOK {
				t.Fatalf("operator's decision = %d %v", code, out)
			}
			e.mustPacCancel(t)
			// The first notice was of another type, so the next one is no repeat.
			e.exec(t, `UPDATE payment_intent_events SET event_type = 'exc.first_paid' WHERE payment_intent_id = $1 AND event_type NOT LIKE 'operator.%'`, s.pay)
			e.mustPacPay(t, s)
			state("manual_review paid_after_failure")
			if n := e.n(t, `SELECT count(*) FROM late_payments WHERE order_id = $1`, s.order); n != 0 {
				t.Error("the payment was given to the organizer")
			}
		})
	}
}

// A dispute at the buyer's bank holds the refund of such an order like any
// other, in the options, in the refund itself and in the queue; a loss looks
// for no tickets.
func TestPaymentAfterCancel_Dispute(t *testing.T) {
	srv := newRBIServer(t)
	newOrder := func(t *testing.T) (*ltEnv, rbiSale, string) {
		lt := srv.lost(t)
		e := lt.rbiEnv
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM session_change_notices WHERE change_id IN (SELECT id FROM session_changes WHERE session_id = $1)`, e.f.sessionID)
			_, _ = e.pool.Exec(context.Background(), `DELETE FROM session_changes WHERE session_id = $1`, e.f.sessionID)
		})
		s, _ := e.pacStart(t, false)
		e.mustPacCancel(t)
		e.mustPacPay(t, s)
		return lt, s, "/v1/organizations/" + e.f.orgID.String()
	}
	unit := func(t *testing.T, e *ltEnv, s rbiSale, org string) map[string]any {
		t.Helper()
		_, opts := e.call(http.MethodGet, org+"/orders/"+s.order.String()+"/refund-options", nil)
		units, _ := opts["tickets"].([]any)
		if len(units) != 1 {
			t.Fatalf("options = %v", opts)
		}
		return units[0].(map[string]any)
	}
	refund := func(e *ltEnv, s rbiSale, org string, amount int64) (int, map[string]any) {
		item := map[string]any{"ticket_id": s.order}
		if amount > 0 {
			item["amount"] = amount
		}
		return e.call(http.MethodPost, org+"/orders/"+s.order.String()+"/refunds", map[string]any{"items": []map[string]any{item}, "reason": "r"})
	}
	refused := func(t *testing.T, code int, out map[string]any, reason string) {
		t.Helper()
		if code != http.StatusConflict || !strings.Contains(fmt.Sprint(out), "refund.payment_disputed") || drDetail(out, "reason") != reason {
			t.Errorf("refund = %d %v, want 409 refund.payment_disputed %s", code, out, reason)
		}
	}
	// failedRefund is a refund the provider refused before the dispute.
	failedRefund := func(t *testing.T, e *ltEnv, s rbiSale, org string) string {
		t.Helper()
		code, out := refund(e, s, org, 0)
		if code != http.StatusAccepted {
			t.Fatalf("refund = %d %v", code, out)
		}
		id := out["refunds"].([]any)[0].(map[string]any)["id"].(string)
		e.exec(t, `UPDATE refunds SET state = 'failed', failed_at = now(), provider_refund_id = NULL, succeeded_at = NULL, settled_at = NULL WHERE id = $1`, id)
		e.exec(t, `UPDATE orders SET status = 'paid' WHERE id = $1`, s.order)
		return id
	}
	retryable := func(t *testing.T, e *ltEnv, org string) string {
		t.Helper()
		_, q := e.call(http.MethodGet, org+"/refunds/queue", nil)
		text := fmt.Sprint(q)
		if i := strings.Index(text, "retryable:"); i >= 0 {
			return strings.Fields(text[i+len("retryable:"):])[0]
		}
		return text
	}

	t.Run("open", func(t *testing.T) {
		e, s, org := newOrder(t)
		id := failedRefund(t, e, s, org)
		if got := retryable(t, e, org); got != "true" {
			t.Fatalf("retryable before the dispute = %s", got)
		}
		e.mustEvent(t, s, dpID(), "needs_response", s.paid)
		if u := unit(t, e, s, org); u["refundable"] != float64(0) || u["not_refundable_reason"] != "payment_disputed" {
			t.Errorf("unit = %v", u)
		}
		code, out := refund(e, s, org, 0)
		refused(t, code, out, "open")
		if got := retryable(t, e, org); got != "false" {
			t.Errorf("retryable under an open dispute = %s", got)
		}
		code, out = e.call(http.MethodPost, org+"/refunds/"+id+"/retry", map[string]any{})
		refused(t, code, out, "open")
	})
	t.Run("lost in full", func(t *testing.T) {
		e, s, org := newOrder(t)
		failedRefund(t, e, s, org)
		d := e.mustEvent(t, s, dpID(), "lost", s.paid)
		if u := unit(t, e, s, org); u["refundable"] != float64(0) || u["refunded"] != float64(0) || u["not_refundable_reason"] != "payment_disputed" {
			t.Errorf("unit = %v", u)
		}
		code, out := refund(e, s, org, 0)
		refused(t, code, out, "lost")
		if got := retryable(t, e, org); got != "false" {
			t.Errorf("retryable after the loss = %s", got)
		}
		e.mustWork(t)
		if n := e.notes(t, d, disputes.LossNoOrder); n != 1 {
			t.Errorf("%d notes that the order has no tickets, want 1", n)
		}
	})
	t.Run("lost in part", func(t *testing.T) {
		e, s, org := newOrder(t)
		failedRefund(t, e, s, org)
		part := s.paid / 4
		e.mustEvent(t, s, dpID(), "lost", part)
		if u := unit(t, e, s, org); u["refundable"] != float64(s.tickets-part) || u["not_refundable_reason"] != nil {
			t.Errorf("unit = %v, want %d", u, s.tickets-part)
		}
		code, out := refund(e, s, org, s.tickets-part+1)
		refused(t, code, out, "lost")
		if got := retryable(t, e, org); got != "false" {
			t.Errorf("a retry of the whole amount after a part was lost = %s", got)
		}
		// The rest goes back; on an order whose provider refunded nothing yet.
		e, s, org = newOrder(t)
		e.mustEvent(t, s, dpID(), "lost", part)
		if code, out := refund(e, s, org, s.tickets-part); code != http.StatusAccepted {
			t.Fatalf("the rest = %d %v", code, out)
		}
		e.refundSweep(t)
		if got := e.stub.refundsOf(s.cs.String()); len(got) != 1 || got[0] != s.tickets-part {
			t.Errorf("the provider returned %v, want one refund of %d", got, s.tickets-part)
		}
	})
}

// The accounting workbook names the order without tickets, its money and its
// refund, and the sheet adds up to the session summary.
func TestPaymentAfterCancel_AccountingExport(t *testing.T) {
	e := pacEnv(t, newRBIServer(t))
	s, _ := e.pacStart(t, true)
	e.mustPacCancel(t)
	e.mustPacPay(t, s)
	org := "/v1/organizations/" + e.f.orgID.String()
	sheet := func() (row []string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, org+"/exports/accounting.xlsx?locale=en", nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		rec := httptest.NewRecorder()
		e.srv.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("workbook = %d %s", rec.Code, rec.Body)
		}
		sheets := xlsxtest.OpenBook(t, rec.Body.Bytes())
		cards, tickets := sheets[0].Values(), sheets[2].Values()
		if len(cards) != 2 || len(tickets) != 2 {
			t.Fatalf("session rows %v, ticket rows %v; want one of each", cards, tickets)
		}
		row = tickets[1]
		refunded := row[13]
		if refunded == "" {
			refunded = "0.00"
		}
		if row[9] != cards[1][8] || refunded != cards[1][9] {
			t.Errorf("the ticket sheet has %s paid and %s refunded, the session %s and %s", row[9], refunded, cards[1][8], cards[1][9])
		}
		if rec.Header().Get("X-Row-Count") != "1" {
			t.Errorf("X-Row-Count = %s", rec.Header().Get("X-Row-Count"))
		}
		if n := e.n(t, `SELECT (metadata->>'tickets')::int + (metadata->>'orders_without_tickets')::int FROM audit_events
			WHERE action = 'v1.org.accounting_export.download' AND resource_id = $1 ORDER BY occurred_at DESC LIMIT 1`, e.f.orgID.String()); n != 1 {
			t.Errorf("the audit counts %d rows, the workbook has 1", n)
		}
		return row
	}
	money := func(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }
	number := fmt.Sprint(e.n(t, `SELECT system_id FROM orders WHERE id = $1`, s.order))
	row := sheet()
	if row[0] != "" || row[1] != number || row[9] != money(s.tickets) || row[11] != "not_issued" || row[13] != "" || row[17] != "date_cancelled" {
		t.Errorf("row before the refund = %v", row)
	}
	e.pacRefund(t, s)
	if row = sheet(); row[13] != money(s.tickets) || row[14] != "provider" || row[15] == "" {
		t.Errorf("row after the refund = %v", row)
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

	// Owners with a linked chat and no address are reached only by a process
	// that can write to Telegram.
	e.exec(t, `WITH owners AS (SELECT DISTINCT user_id FROM memberships WHERE org_id = $1)
		INSERT INTO bot_telegram_links (telegram_user_id, user_id) SELECT 7000000000 + floor(random() * 1000000000)::bigint, user_id FROM owners`, e.f.orgID)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM bot_telegram_links WHERE user_id IN (SELECT user_id FROM memberships WHERE org_id = $1)`, e.f.orgID)
	})
	e.exec(t, `UPDATE users SET email = ' ' WHERE id IN (SELECT user_id FROM memberships WHERE org_id = $1)`, e.f.orgID)
	for telegram, want := range map[bool]string{true: "sent", false: "unreachable"} {
		e.exec(t, `UPDATE late_payments SET organizer_notice = '' WHERE payment_intent_id = $1`, s.pay)
		h := adminnotify.NewPaymentAfterCancelHandler(e.pool, adminnotify.PaymentAfterCancelOptions{Options: adminnotify.Options{Telegram: telegram}})
		if err := h(t.Context(), payload); err != nil {
			t.Fatal(err)
		}
		if st := e.str(t, `SELECT organizer_notice FROM late_payments WHERE payment_intent_id = $1`, s.pay); st != want {
			t.Errorf("only a chat, Telegram %v: organizer_notice = %q, want %s", telegram, st, want)
		}
	}

	// Nobody can be reached: the operator is alerted until a refund is made.
	e.exec(t, `UPDATE late_payments SET organizer_notice = '' WHERE payment_intent_id = $1`, s.pay)
	e.exec(t, `UPDATE memberships SET status = 'suspended' WHERE org_id = $1`, e.f.orgID)
	if err := notice(t.Context(), payload); err != nil {
		t.Fatal(err)
	}
	if st := e.str(t, `SELECT organizer_notice FROM late_payments WHERE payment_intent_id = $1`, s.pay); st != "unreachable" {
		t.Errorf("organizer_notice = %q, want unreachable", st)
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
