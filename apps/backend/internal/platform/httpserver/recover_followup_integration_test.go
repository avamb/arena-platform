//go:build integration

// recover_followup_integration_test.go — what a recovered or late-paid order
// may and may not do (fixtures in late_seats_recover_integration_test.go):
//
//   - a payment page is offered only while it can be paid, and leaving a
//     recovered order frees its places at once;
//   - another open order of the buyer never stands in the way of a late
//     payment, and is never changed by it;
//   - the paid order keeps its customer;
//   - an order that is neither waiting nor expired is not recovered.
package httpserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// lsResume follows /resume and returns where it leads.
func lsResume(t *testing.T, srv *Server, token string) string {
	t.Helper()
	rec := growthGet(srv, "/v1/public/checkout/"+token+"/resume")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("resume = %d %s", rec.Code, rec.Body)
	}
	return rec.Header().Get("Location")
}

func TestRecoverGA_NoDeadPaymentPageIsOffered(t *testing.T) {
	const page = `UPDATE payment_intents SET page_expires_at = now() + $2::interval WHERE checkout_session_id = $1`
	f := newExpiredGA(t, "lpg")
	f.recover(t)
	check := func(what string, offered bool) {
		t.Helper()
		s, to := getLateStatus(t, f.srv, f.token), lsResume(t, f.srv, f.token)
		if s.Status != "pending" || (s.PaymentURL != nil) != offered {
			t.Errorf("%s: status = %+v, want a page offered: %v", what, s, offered)
		}
		if back := strings.HasPrefix(to, hostedTicketsBaseURL+"/shows/late"); back == offered {
			t.Errorf("%s: resume leads to %q, want the payment page: %v", what, to, offered)
		}
	}
	check("a page of the ended hold", false)
	lsExec(t, f.allpayFixture, page, f.cs, "10 minutes")
	check("a page that is still open", true)
	lsExec(t, f.allpayFixture, page, f.cs, "-1 second")
	check("a page that has ended", false)
	lsExec(t, f.allpayFixture, page, f.cs, "10 minutes")
	lsExec(t, f.allpayFixture, `UPDATE payment_intents SET currency = 'EUR' WHERE checkout_session_id = $1`, f.cs)
	check("another currency", false)
	lsExec(t, f.allpayFixture, `UPDATE payment_intents SET currency = 'ILS' WHERE checkout_session_id = $1`, f.cs)
	lsExec(t, f.allpayFixture, `INSERT INTO payment_link_cancellations (payment_intent_id, outcome)
		SELECT id, 'cancelled' FROM payment_intents WHERE checkout_session_id = $1`, f.cs)
	check("a page arena closed", false)
}

func TestRecoverGA_EmbeddedFormThatEndedIsNotOffered(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f, _ := embeddedFixture(t, ctx, pool, "lpe")
	defer f.cleanup()
	srv := buildEmbeddedServer(t, pool, newStubStripe(t).baseURL(), true)
	start := startOne(t, srv, f, []string{"stripe_elements"})
	if s := getEmbeddedStatus(t, srv, start.CheckoutToken); s.Payment == nil {
		t.Fatal("an open form must be offered")
	}
	if _, err := pool.Exec(ctx, `UPDATE payment_intents SET page_expires_at = now() - interval '1 second' WHERE checkout_session_id = $1`,
		uuid.MustParse(start.CheckoutSess.ID)); err != nil {
		t.Fatal(err)
	}
	if s := getEmbeddedStatus(t, srv, start.CheckoutToken); s.Payment != nil || s.PaymentURL != nil {
		t.Errorf("status = %+v; an ended form must not be offered", s)
	}
}

// Stripe says that the page of the ended hold closed unpaid: it must not keep
// the recovered hold.
func TestRecoverGA_LeavingFreesThePlacesAtOnce(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "lpl")
	defer f.cleanup()
	defer moneyChecksCleanup(pool, f.orgID)()
	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())
	cs, _, page := startHostedCheckout(t, ctx, srv, f)
	row, err := gen.New(pool).GetCheckoutSessionByID(ctx, cs)
	if err != nil {
		t.Fatal(err)
	}
	var token string
	if err := pool.QueryRow(ctx, `SELECT checkout_token FROM checkout_sessions WHERE id = $1`, row.ID).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if code, body := postCancel(t, srv, token); code != http.StatusConflict {
		t.Fatalf("cancel while the page is open = %d %v; want 409", code, body)
	}
	expireHold(t, ctx, pool, cs)
	if code, body := lsRecover(t, srv, token); code != http.StatusOK {
		t.Fatalf("recover = %d %s", code, body)
	}
	if heldOf(t, ctx, pool, f.sessionID) == 0 {
		t.Fatal("the recovered hold holds nothing")
	}
	stripe.setPage(page, "expired")
	if code, body := postCancel(t, srv, token); code != http.StatusOK || body["cancelled"] != true {
		t.Fatalf("cancel of a recovered order = %d %v; want 200 cancelled", code, body)
	}
	if held := heldOf(t, ctx, pool, f.sessionID); held != 0 {
		t.Errorf("held = %d after the buyer left", held)
	}
}

func lsCustomer(t *testing.T, f *allpayFixture, cs uuid.UUID) string {
	t.Helper()
	var id *uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT customer_id FROM orders WHERE checkout_session_id = $1`, cs).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == nil {
		return ""
	}
	return id.String()
}

// lsOrderRow is the whole order and its items as text.
func lsOrderRow(t *testing.T, f *allpayFixture, cs uuid.UUID) string {
	t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT row_to_json(o)::text || COALESCE((SELECT string_agg(row_to_json(i)::text, ',' ORDER BY i.ordinal)
		FROM order_items i WHERE i.order_id = o.id), '') FROM orders o WHERE o.checkout_session_id = $1`, cs).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLateSeats_AnotherOpenOrderOfTheBuyer(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(map[bool]string{false: "the hold ended", true: "the hold is still there"}[live], func(t *testing.T) {
			f := newLateSeatsFixture(t, "lao", 4, false)
			_, cs := f.start(t, f.cart("", 0, "A|1|1", "A|1|2"))
			customer := lsCustomer(t, f.allpayFixture, cs)
			if live {
				lsExec(t, f.allpayFixture, `UPDATE orders SET status = 'expired' WHERE checkout_session_id = $1`, cs)
			} else {
				expireHold(t, t.Context(), f.pool, cs)
			}
			_, other := f.start(t, f.cart("", 0, "A|1|3"))
			if customer == "" || lsCustomer(t, f.allpayFixture, other) != customer {
				t.Fatal("the second open order must be the same customer's")
			}
			before := lsOrderRow(t, f.allpayFixture, other)
			lsPay(t, f.srv, f.allpayFixture, f.stub, cs.String())
			runIssueJobs(t, t.Context(), f.srv, cs)
			s := lsRead(t, f.allpayFixture, cs)
			if s.Checkout != "completed" || s.Order != "paid" || s.Refunds != 0 || s.Tickets != 2 || strings.Join(s.Seats, " ") != "A|1|1 A|1|2" {
				t.Errorf("%+v; want the two seats paid", s)
			}
			if got := lsCustomer(t, f.allpayFixture, cs); got != customer {
				t.Errorf("customer of the paid order = %q, want %q", got, customer)
			}
			if after := lsOrderRow(t, f.allpayFixture, other); after != before {
				t.Errorf("the other open order changed:\n%s\n%s", before, after)
			}
			if s.PlacesHeld != 1 {
				t.Errorf("held = %d, want the other order's seat", s.PlacesHeld)
			}
		})
	}
}

func TestRecoverGA_TheCustomerSurvivesASecondRecover(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "new payment", true: "late payment"}[late], func(t *testing.T) {
			f := newExpiredGA(t, "lcs")
			customer := lsCustomer(t, f.allpayFixture, f.cs)
			lateStartCheckout(t, f.srv, f.allpayFixture, map[string]any{"qty": 1})
			f.recover(t)
			expireHold(t, t.Context(), f.pool, f.cs)
			if late {
				lsPay(t, f.srv, f.allpayFixture, f.stub, f.cs.String())
			} else {
				f.recover(t)
				lsPay(t, f.srv, f.allpayFixture, f.stub, f.newPage(t))
			}
			if s := lsRead(t, f.allpayFixture, f.cs); s.Order != "paid" || s.Refunds != 0 {
				t.Errorf("%+v; want a paid order", s)
			}
			if got := lsCustomer(t, f.allpayFixture, f.cs); customer == "" || got != customer {
				t.Errorf("customer of the paid order = %q, want %q", got, customer)
			}
		})
	}
}

func TestRecoverGA_AClosedOrderIsRefused(t *testing.T) {
	for _, status := range []string{"cancelled", "manual_review", "refunded"} {
		for _, live := range []bool{false, true} {
			t.Run(status+map[bool]string{false: " hold ended", true: " hold live"}[live], func(t *testing.T) {
				pool := integrationPool(t)
				f, done := lateFixture(t, t.Context(), pool, "lco")
				defer done()
				srv := allpayServer(t, pool, newStubAllPayServer(t, f))
				st := lateStartCheckout(t, srv, f, nil)
				cs := uuid.MustParse(st.CheckoutSession.ID)
				if !live {
					lsEndHold(t, f, cs)
				}
				lsExec(t, f, `UPDATE orders SET status = $2 WHERE checkout_session_id = $1`, cs, status)
				before := lsRows(t, f, cs)
				if code, body := lsRecover(t, srv, st.CheckoutToken); code != http.StatusBadRequest || !strings.Contains(body, `"checkout.abandoned"`) {
					t.Errorf("recover = %d %s; want 400 checkout.abandoned", code, body)
				}
				if after := lsRows(t, f, cs); after != before {
					t.Error("a refused recover wrote something")
				}
			})
		}
	}
}

// A page without a recorded end was opened to end the payment grace before its
// hold: in the grace it is not offered, and a payment may still be arriving.
func TestRecoverGA_PageWithoutAnEndStopsBeforeItsHold(t *testing.T) {
	pool, ctx := integrationPool(t), t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "lpn")
	defer f.cleanup()
	srv := buildHostedCheckoutServer(t, pool, newStubStripe(t).baseURL())
	cs, _, _ := startHostedCheckout(t, ctx, srv, f)
	base := &allpayFixture{hostedOrgFixture: f}
	var token string
	if err := pool.QueryRow(ctx, `SELECT checkout_token FROM checkout_sessions WHERE id = $1`, cs).Scan(&token); err != nil {
		t.Fatal(err)
	}
	lsExec(t, base, `UPDATE payment_intents SET page_expires_at = NULL WHERE checkout_session_id = $1`, cs)
	for _, c := range []struct {
		left    string
		offered bool
	}{{"10 minutes", true}, {"30 seconds", false}, {"-1 second", false}} {
		lsExec(t, base, `UPDATE reservations SET expires_at = now() + $2::interval WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, cs, c.left)
		s, to := getLateStatus(t, srv, token), lsResume(t, srv, token)
		if (s.PaymentURL != nil) != c.offered {
			t.Errorf("%s of the hold left: status = %+v, want a page offered: %v", c.left, s, c.offered)
		}
		if atProvider := !strings.HasPrefix(to, hostedTicketsBaseURL); atProvider != c.offered {
			t.Errorf("%s of the hold left: resume leads to %q, want the payment page: %v", c.left, to, c.offered)
		}
		if code, body := postCancel(t, srv, token); code != http.StatusConflict {
			t.Errorf("%s of the hold left: cancel = %d %v; want 409, the page has not ended", c.left, code, body)
		}
	}
}
