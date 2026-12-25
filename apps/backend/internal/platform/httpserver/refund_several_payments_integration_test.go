//go:build integration

// refund_several_payments_integration_test.go: refunds made in the provider's
// dashboard, or told through the old refund webhook, of a cart with goods and
// of an old checkout that has two succeeded payments and names neither.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// secondPayment adds a second succeeded payment of the same 5000.
func (e *dashEnv) secondPayment(t *testing.T) (id uuid.UUID, ref string) {
	t.Helper()
	ref = "pi_d3_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	session := "cs_test_" + uuid.NewString()
	pi, err := gen.New(e.srv.pgxPool).InsertPaymentIntent(context.Background(), &e.f.cs, e.org, "stripe", &session, 5000, "EUR", "succeeded", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, pi.ID, ref)
	t.Cleanup(func() {
		e.exec(t, `UPDATE tickets SET refund_id = NULL WHERE order_id = $1`, e.f.order)
		e.exec(t, `DELETE FROM refund_events WHERE refund_id IN (SELECT id FROM refunds WHERE org_id = $1)`, e.org)
		e.exec(t, `DELETE FROM outbox_events WHERE aggregate_id IN (SELECT id::text FROM refunds WHERE org_id = $1)`, e.org)
		e.exec(t, `DELETE FROM refunds WHERE org_id = $1`, e.org)
	})
	return pi.ID, ref
}

// book writes a finished refund of the payment; ticket nil names none.
func (e *dashEnv) book(t *testing.T, payment uuid.UUID, amount int, ticket *uuid.UUID, cancel bool) {
	t.Helper()
	id := uuid.New()
	e.exec(t, `INSERT INTO refunds (id, payment_intent_id, org_id, order_id, ticket_id, cancel_ticket, amount, currency, state, provider, provider_refund_id, succeeded_at, settled_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'EUR', 'succeeded', 'stripe', $8, now(), now())`,
		id, payment, e.org, e.f.order, ticket, cancel, amount, "re_"+id.String())
	if ticket != nil && cancel {
		e.exec(t, `UPDATE tickets SET status = 'cancelled', cancelled_at = now(), refund_id = $2 WHERE id = $1`, *ticket, id)
	}
}

func (e *dashEnv) state(t *testing.T, want string) {
	t.Helper()
	var got string
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT o.status || ' active ' || count(*) FILTER (WHERE t.status = 'active') || ' held ' ||
		count(*) FILTER (WHERE t.status = 'active' AND t.review_hold) FROM orders o JOIN tickets t ON t.order_id = o.id WHERE o.id = $1 GROUP BY o.status`,
		e.f.order).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("order and tickets: %s, want %s", got, want)
	}
}

func (e *dashEnv) dashboard(t *testing.T, payment string, amount int) string {
	t.Helper()
	ref := "re_several_" + uuid.NewString()
	e.stub.setRefund(ref, "succeeded", amount, "eur", payment)
	if code, body := e.post(t, "refund.updated", ref, payment, amount); code != http.StatusOK || body["processed"] != true {
		t.Errorf("delivery = %d %v, want processed", code, body)
	}
	return ref
}

// legacyWebhook moves a refund without a provider through POST /v1/refunds/webhook.
func (e *dashEnv) legacyWebhook(t *testing.T, payment uuid.UUID, amount int) {
	t.Helper()
	id := uuid.New()
	e.exec(t, `INSERT INTO refunds (id, payment_intent_id, org_id, amount, currency, reason, state, approved_at)
		VALUES ($1, $2, $3, $4, 'EUR', 'old', 'provider_pending', now())`, id, payment, e.org, amount)
	body := fmt.Sprintf(`{"refund_id":%q,"provider_refund_id":"re_old_%s","event_type":"refund.succeeded"}`, id, id)
	req := httptest.NewRequest(http.MethodPost, "/v1/refunds/webhook", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", signStripe("whsec_pay03", []byte(body)))
	rec := httptest.NewRecorder()
	e.srv.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"processed":true`) {
		t.Fatalf("webhook = %d %s", rec.Code, rec.Body.String())
	}
}

// A cart of two tickets and goods: ticket A was refunded through arena, the
// rest of the payment in the dashboard. Nothing is left, so ticket B goes too;
// the goods' order did not follow and an operator hears about it.
func TestRefundDashboard_RestOfAMixedCartCancelsTheTicketsLeft(t *testing.T) {
	e := newDashEnv(t, "DASHREST")
	shopID := e.goods(t)
	goods := shop.New(e.srv.pgxPool, e.srv.logger)
	handOver := func() string {
		tx, err := e.srv.pgxPool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		var refused *shop.Error
		_, err = goods.SetFulfillmentStep(t.Context(), tx, e.org, shopID, shop.StepHandedOver, shop.StepInput{Via: shop.ViaEventCenterWeb, ActorName: "door"})
		if errors.As(err, &refused) {
			return refused.Code
		}
		if err != nil {
			t.Fatal(err)
		}
		return ""
	}
	e.book(t, e.f.pay, 2500, &e.f.tickets[0], true)
	if code := handOver(); code != "" {
		t.Fatalf("goods whose money is here are held: %s", code)
	}
	ref := e.dashboard(t, e.piRef, 3500)
	e.state(t, "refunded active 0 held 0")
	if _, code, amount, alert := e.row(t, ref); code != "dashboard_goods_returned" || amount != 3500 || !alert {
		t.Errorf("refund row = %q %d alert %v; want an alert about the goods", code, amount, alert)
	}
	view, err := goods.GetOrder(t.Context(), e.org, shopID)
	if err != nil {
		t.Fatal(err)
	}
	if code := handOver(); code != "shop.partial_refund_review" || view.RefundHold != "partial_refund" {
		t.Errorf("goods whose money went back: hand-over %q, hold %q; want them kept", code, view.RefundHold)
	}
}

// goods adds a paid order of 1000 for goods to the cart of the tickets.
func (e *dashEnv) goods(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	e.exec(t, `UPDATE payment_intents SET shop_amount = 1000, amount = 6000 WHERE id = $1`, e.f.pay)
	e.exec(t, `INSERT INTO shop_orders (id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, paid_at,
			origin, checkout_session_id, pickup_session_id, delivery_kind)
		VALUES ($1, $2, $3, 'paid', 'EUR', 1000, 1000, $4, now(), 'ticket_cart', $5, $6, 'pickup')`,
		id, e.org, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), e.f.pay, e.f.cs, e.f.session)
	e.exec(t, `INSERT INTO shop_order_items (order_id, product_title, variant_title, qty, unit_price_minor, total_minor, ordinal)
		VALUES ($1, 'Poster', 'Large', 1, 1000, 1000, 1)`, id)
	t.Cleanup(func() {
		e.exec(t, `UPDATE tickets SET refund_id = NULL WHERE order_id = $1`, e.f.order)
		e.exec(t, `DELETE FROM outbox_events WHERE aggregate_id = $1`, id.String())
		e.exec(t, `DELETE FROM refunds WHERE shop_order_id = $1`, id)
		e.exec(t, `DELETE FROM shop_order_items WHERE order_id = $1`, id)
		e.exec(t, `DELETE FROM shop_orders WHERE id = $1`, id)
	})
	return id
}

// Money-only refunds returned the ticket money and the organizer kept the
// tickets; goods money that follows does not cancel them.
func TestRefundDashboard_GoodsMoneyAfterMoneyOnlyRefunds(t *testing.T) {
	e := newDashEnv(t, "DASHKEEP")
	e.exec(t, `UPDATE payment_intents SET shop_amount = 1000, amount = 6000 WHERE id = $1`, e.f.pay)
	e.book(t, e.f.pay, 2500, &e.f.tickets[0], false)
	e.book(t, e.f.pay, 2500, &e.f.tickets[1], false)
	e.dashboard(t, e.piRef, 500)
	e.state(t, "paid active 2 held 2")
}

func TestRefundDashboard_OneOfSeveralPayments(t *testing.T) {
	e := newDashEnv(t, "DASHSEV")
	second, _ := e.secondPayment(t)
	e.book(t, second, 1000, nil, false)
	e.dashboard(t, e.piRef, 5000)
	e.state(t, "paid active 2 held 2") // the other payment still pays a part
}

func TestLegacyRefund_OneOfSeveralPayments(t *testing.T) {
	t.Run("a_part_of_the_other", func(t *testing.T) {
		e := newDashEnv(t, "OLDSEV")
		second, _ := e.secondPayment(t)
		e.book(t, second, 1000, nil, false)
		e.legacyWebhook(t, e.f.pay, 5000)
		e.state(t, "paid active 2 held 2")
	})
	// What is back of the other payment names its ticket: nothing to attribute.
	t.Run("a_ticket_of_the_other", func(t *testing.T) {
		e := newDashEnv(t, "OLDNAMED")
		second, _ := e.secondPayment(t)
		e.book(t, second, 2500, &e.f.tickets[0], true)
		e.legacyWebhook(t, e.f.pay, 5000)
		e.state(t, "paid active 1 held 0")
	})
}

// Both payments are refunded in the dashboard at the same moment. Neither
// delivery may decide without seeing the other one.
func TestRefundDashboard_BothPaymentsAtOnce(t *testing.T) {
	e := newDashEnv(t, "DASHBOTH")
	_, second := e.secondPayment(t)
	// The audit row is the last write of a delivery before it touches the
	// tickets: both are stopped there, or one there and one on the payments.
	gate, err := e.srv.pgxPool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(context.Background()) }()
	if _, err := gate.Exec(t.Context(), `LOCK TABLE audit_events IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, ref := range []string{e.piRef, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.dashboard(t, ref, 5000)
		}()
	}
	waiting := 0
	for deadline := time.Now().Add(20 * time.Second); waiting < 2 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := gate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if waiting < 2 {
		t.Fatalf("only %d deliveries were waiting", waiting)
	}
	e.state(t, "refunded active 0 held 0")
}
