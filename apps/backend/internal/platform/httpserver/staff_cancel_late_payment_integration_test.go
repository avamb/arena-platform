//go:build integration

// staff_cancel_late_payment_integration_test.go — an employee ends an unpaid
// order (cancels the order, or closes its checkout) without asking the payment
// provider, and the buyer's money arrives after that: before the hold is swept
// and after it, for tickets alone and for a cart with goods. The whole payment
// goes back, no ticket is issued and the goods stay on the shelf.
//
// Run with:
//
//	go test -tags integration ./apps/backend/internal/platform/httpserver/ \
//	    -run TestStaffCancel_LatePayment
package httpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
)

// staffPost calls a staff handler as a platform superadmin.
func staffPost(t *testing.T, handler http.HandlerFunc, params map[string]string) {
	t.Helper()
	route := chi.NewRouteContext()
	for k, v := range params {
		route.URLParams.Add(k, v)
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Header.Set("X-Admin-Reason", "the buyer asked by phone")
	ctx := auth.WithActor(context.WithValue(req.Context(), chi.RouteCtxKey, route),
		auth.Actor{ID: uuid.NewString(), Type: auth.ActorTypeUser})
	rec := httptest.NewRecorder()
	handler(rec, req.WithContext(auth.WithSuperadminOrgAccess(ctx)))
	if rec.Code != http.StatusOK {
		t.Fatalf("staff call = %d %s", rec.Code, rec.Body)
	}
}

func TestStaffCancel_LatePaymentIsRefunded(t *testing.T) {
	for _, goods := range []bool{false, true} {
		for _, how := range []string{"order_cancelled", "checkout_closed"} {
			for _, swept := range []bool{false, true} {
				name := map[bool]string{false: "tickets", true: "tickets_and_goods"}[goods] + "/" + how +
					map[bool]string{false: "/before_the_sweep", true: "/after_the_sweep"}[swept]
				t.Run(name, func(t *testing.T) { runStaffCancelLatePayment(t, goods, how == "order_cancelled", swept) })
			}
		}
	}
}

func runStaffCancelLatePayment(t *testing.T, goods, cancelOrder, swept bool) {
	ctx := t.Context()
	var f *allpayFixture
	var stub *stubAllPayServer
	var srv *Server
	var cs uuid.UUID
	var cart *lcCart
	if goods {
		cart = newLiveCart(t)
		f, stub, srv, cs = cart.allpayFixture, cart.stub, cart.srv, cart.cs
	} else {
		base, done := lateFixture(t, ctx, integrationPool(t), "scl")
		t.Cleanup(done)
		f, stub = base, newStubAllPayServer(t, base)
		srv = allpayServer(t, f.pool, stub)
		cs = uuid.MustParse(lateStartCheckout(t, srv, f, nil).CheckoutSession.ID)
	}
	var order uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT id FROM orders WHERE checkout_session_id = $1`, cs).Scan(&order); err != nil {
		t.Fatal(err)
	}
	if cancelOrder {
		staffPost(t, srv.handleCancelOrder, map[string]string{"org_id": f.orgID.String(), "id": order.String()})
	} else {
		staffPost(t, srv.handleAbandonCheckout, map[string]string{"id": cs.String()})
	}
	if swept {
		endHold(t, ctx, f.pool, cs)
	}

	hook := lsNotice(t, f, stub, cs.String())
	notice := func() lsState {
		t.Helper()
		if code, body := postAllPayWebhook(t, srv, f.configWebhookPath(), hook); code != http.StatusOK {
			t.Fatalf("paid notice = %d %s", code, body)
		}
		runIssueJobs(t, ctx, srv, cs)
		return lsRead(t, f, cs)
	}
	s := notice()
	if s.Order == "paid" || s.Checkout == "completed" || s.Tickets != 0 || s.PlacesSold != 0 {
		t.Errorf("%+v; want an ended order without tickets", s)
	}
	if s.Late != 1 || s.Outcome != latepayment.OutcomeRefundRequested || s.Letters != 1 {
		t.Errorf("%+v; want one refund_requested late payment and one letter", s)
	}
	if s.Paid == 0 || s.Refunded != s.Paid {
		t.Errorf("refunded %d of %d; want all of it", s.Refunded, s.Paid)
	}
	var lateCase string
	if err := f.pool.QueryRow(ctx, `SELECT late_case FROM late_payments WHERE checkout_session_id = $1`, cs).Scan(&lateCase); err != nil || lateCase != latepayment.CaseBuyerCancelled {
		t.Errorf("late case = %q, %v; want %s", lateCase, err, latepayment.CaseBuyerCancelled)
	}
	if goods {
		if g := cart.goods(t); g.Order != "cancelled" || g.Stock != 4 || g.Held != 0 {
			t.Errorf("goods = %+v; want a cancelled order and all 4 on the shelf", g)
		}
	}
	if again := notice(); !reflect.DeepEqual(again, s) {
		t.Errorf("a repeated notice changed %+v to %+v", s, again)
	}
	// Closing the checkout leaves the hold to the sweep.
	endHold(t, ctx, f.pool, cs)
	if s = lsRead(t, f, cs); s.PlacesHeld != 0 || s.LiveHolds != 0 {
		t.Errorf("%+v; want no place held once the hold ended", s)
	}
}
