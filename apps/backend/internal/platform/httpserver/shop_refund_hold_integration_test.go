//go:build integration

package httpserver

// shop_refund_hold_integration_test.go — while a refund of a shop order is not
// settled, the goods neither leave the shelf nor leave the shop: resolve
// fulfil, the handed_over step and ship answer 409 shop.refund_in_progress and
// the stock stays as it was. Once the provider refused the refund they work
// again. A settled refund up to the goods value does not stop shipment of a
// paid order (SA-10), but it does stop a parked one (409
// shop.partial_refund_review). Run against a FRESH migrated and seeded database:
//
//	go test -tags integration -run TestShopRefundHold ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// pendingRefunds makes the stub provider accept every refund as pending.
func (f *shopFixture) pendingRefunds() {
	f.stripe.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"re_pending_%s","status":"pending"}`, uuid.NewString()[:8])
	}
}

// settleRefund settles a pending refund the way the operator does after
// looking at the provider's dashboard.
func (f *shopFixture) settleRefund(refundID uuid.UUID, outcome string) {
	f.t.Helper()
	f.exec(`UPDATE refunds SET state = 'manual_review' WHERE id = $1`, refundID)
	if _, err := f.srv.refundEngine().Resolve(context.Background(), refunds.ResolveInput{
		OrgID: f.orgA, RefundID: refundID, Outcome: outcome,
		Actor: refunds.Actor{Type: "user", ID: uuid.NewString()}, Via: "test", Note: "checked at the provider",
	}); err != nil {
		f.t.Fatalf("resolve refund %s: %v", outcome, err)
	}
}

func (f *shopFixture) orderRefundHold(orderID uuid.UUID) any {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgA, "/orders/"+orderID.String()), f.ownerA, "")
	if code != http.StatusOK {
		f.t.Fatalf("GET order = %d %v", code, body)
	}
	return body["refund_hold"]
}

// A parked late order with a refund waiting at the provider: fulfil,
// handed_over and ship are refused and take nothing off the shelf; after the
// provider refused the refund, fulfil pays the order.
func TestShopRefundHold_ParkedOrderWithPendingRefund(t *testing.T) {
	f := newShopFixture(t)
	ctx := context.Background()
	f.pendingRefunds()
	_, variant := f.openShop(4500, 1)
	late := f.lateParked(variant)
	base := "/orders/" + late.ID.String()

	code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, base+"/resolve"), f.ownerA, `{"action":"refund_and_cancel"}`)
	if code != http.StatusOK {
		t.Fatalf("resolve refund_and_cancel = %d %v", code, body)
	}
	refund := body["refund"].(map[string]any)
	if refund["state"] != refunds.StateProviderPending {
		t.Fatalf("refund state = %v; want provider_pending", refund["state"])
	}
	refundID := uuid.MustParse(refund["id"].(string))
	if got, _ := f.q.GetShopOrder(ctx, late.ID, f.orgA); got.Status != shop.StatusManualReview {
		t.Fatalf("order with a pending refund = %s; want manual_review", got.Status)
	}
	if v := f.orderRefundHold(late.ID); v != shop.RefundHoldInProgress {
		t.Fatalf("refund_hold = %v; want in_progress", v)
	}

	// The goods are back on the shelf, but the money is on its way back.
	f.exec(`UPDATE shop_variants SET stock = stock + 1 WHERE id = $1`, variant)
	stock := f.variant(variant).Stock

	refused := func(what string, code int, body map[string]any) {
		t.Helper()
		if code != http.StatusConflict || shopErrCode(body) != "shop.refund_in_progress" {
			t.Fatalf("%s with a pending refund = %d %v; want 409 shop.refund_in_progress", what, code, body)
		}
		if v := f.variant(variant); v.Stock != stock {
			t.Fatalf("stock after the refused %s = %d; want %d", what, v.Stock, stock)
		}
		if got, _ := f.q.GetShopOrder(ctx, late.ID, f.orgA); got.Status != shop.StatusManualReview || got.ShippedAt != nil {
			t.Fatalf("order after the refused %s: status %s shipped_at %v; want manual_review, not shipped", what, got.Status, got.ShippedAt)
		}
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/resolve"), f.ownerA, `{"action":"fulfil"}`)
	refused("resolve fulfil", code, body)
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/fulfillment"), f.ownerA, `{"step":"handed_over"}`)
	refused("handed_over", code, body)
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/ship"), f.ownerA, `{}`)
	refused("ship", code, body)
	if n := f.outboxCount(shop.EventOrderPaid, late.ID); n != 0 {
		t.Fatalf("paid events = %d; want 0", n)
	}

	// The provider refused the refund: the money stayed, the goods may go.
	f.settleRefund(refundID, refunds.ResolveNotRefunded)
	if v := f.orderRefundHold(late.ID); v != nil {
		t.Fatalf("refund_hold after the refund failed = %v; want none", v)
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/resolve"), f.ownerA, `{"action":"fulfil"}`)
	if code != http.StatusOK || body["order"].(map[string]any)["status"] != shop.StatusPaid {
		t.Fatalf("resolve fulfil after the refund failed = %d %v; want 200, order paid", code, body)
	}
	if v := f.variant(variant); v.Stock != stock-1 {
		t.Fatalf("stock after fulfil = %d; want %d", v.Stock, stock-1)
	}
}

func TestShopRefundHold_ShippingFee(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 10)
	post := func(id uuid.UUID, action, payload string, want int, reason string) {
		t.Helper()
		path := f.orgPath(f.orgA, "/orders/"+id.String()+"/"+action)
		code, body, _ := f.do(http.MethodPost, path, f.ownerA, payload)
		if code != want || (reason != "" && shopErrCode(body) != reason) {
			t.Fatalf("%s = %d %v, want %d %s", action, code, body, want, reason)
		}
	}
	t.Run("refund first", func(t *testing.T) {
		o := f.paidOrder(variant, 1)
		post(o.ID, "refund", `{"amount_minor":4501}`, http.StatusOK, "")
		if hold := f.orderRefundHold(o.ID); hold != shop.RefundHoldShipping {
			t.Fatalf("refund_hold = %v, want shipping_refunded", hold)
		}
		post(o.ID, "ship", "{}", http.StatusConflict, "shop.shipping_refunded")
		post(o.ID, "fulfillment", `{"step":"handed_over"}`, http.StatusConflict, "shop.shipping_refunded")
		if got, err := f.q.GetShopOrder(context.Background(), o.ID, f.orgA); err != nil || got.ShippedAt != nil {
			t.Fatalf("shipped_at = %v, error = %v", got.ShippedAt, err)
		}
		post(o.ID, "refund", `{"amount_minor":4999}`, http.StatusOK, "")
	})
	t.Run("ship first", func(t *testing.T) {
		o := f.paidOrder(variant, 1)
		post(o.ID, "ship", "{}", http.StatusOK, "")
		post(o.ID, "refund", `{"amount_minor":4501}`, http.StatusUnprocessableEntity, "shop.invalid_refund_amount")
		post(o.ID, "ship", "{}", http.StatusOK, "")
	})
	t.Run("exact goods value", func(t *testing.T) {
		o := f.paidOrder(variant, 1)
		post(o.ID, "refund", `{"amount_minor":4500}`, http.StatusOK, "")
		if hold := f.orderRefundHold(o.ID); hold != nil {
			t.Fatalf("refund_hold = %v, want none", hold)
		}
		post(o.ID, "ship", "{}", http.StatusOK, "")
	})
}

// A paid order with a partial refund waiting at the provider is not shipped;
// once that refund succeeded the order ships (SA-10).
func TestShopRefundHold_PaidOrderShipsAfterTheRefundSettled(t *testing.T) {
	f := newShopFixture(t)
	ctx := context.Background()
	f.pendingRefunds()
	_, variant := f.openShop(4500, 3)
	o := f.placed(variant, 2)
	f.pay(o.OrderToken)
	base := "/orders/" + o.ID.String()

	code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, base+"/refund"), f.ownerA, `{"amount_minor":4500}`)
	if code != http.StatusOK {
		t.Fatalf("partial refund = %d %v", code, body)
	}
	refundID := uuid.MustParse(body["refund"].(map[string]any)["id"].(string))
	if v := f.orderRefundHold(o.ID); v != shop.RefundHoldInProgress {
		t.Fatalf("refund_hold = %v; want in_progress", v)
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/ship"), f.ownerA, `{}`)
	if code != http.StatusConflict || shopErrCode(body) != "shop.refund_in_progress" {
		t.Fatalf("ship with a pending refund = %d %v; want 409 shop.refund_in_progress", code, body)
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/fulfillment"), f.ownerA, `{"step":"handed_over"}`)
	if code != http.StatusConflict || shopErrCode(body) != "shop.refund_in_progress" {
		t.Fatalf("handed_over with a pending refund = %d %v; want 409 shop.refund_in_progress", code, body)
	}
	if got, _ := f.q.GetShopOrder(ctx, o.ID, f.orgA); got.ShippedAt != nil {
		t.Fatalf("order shipped while its refund was pending")
	}

	f.settleRefund(refundID, refunds.ResolveRefunded)
	if v := f.orderRefundHold(o.ID); v != nil {
		t.Fatalf("refund_hold after the refund succeeded = %v; want none", v)
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/ship"), f.ownerA, `{}`)
	if code != http.StatusOK {
		t.Fatalf("ship after a settled partial refund = %d %v; want 200", code, body)
	}
	if got, _ := f.q.GetShopOrder(ctx, o.ID, f.orgA); got.Status != shop.StatusPartiallyRefunded || got.ShippedAt == nil {
		t.Fatalf("order after ship: status %s shipped_at %v; want partially_refunded and shipped", got.Status, got.ShippedAt)
	}
}

// A parked late order of which part of the money already went back (a
// SETTLED partial refund) keeps its goods too, with its own refusal: the
// operator refunds the rest or reviews the order.
func TestShopRefundHold_ParkedOrderWithSettledPartialRefund(t *testing.T) {
	f := newShopFixture(t)
	ctx := context.Background()
	_, variant := f.openShop(4500, 1)
	late := f.lateParked(variant)
	base := "/orders/" + late.ID.String()

	code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, base+"/refund"), f.ownerA, `{"amount_minor":1000}`)
	if code != http.StatusOK || body["refund"].(map[string]any)["state"] != refunds.StateSucceeded {
		t.Fatalf("partial refund = %d %v; want 200, succeeded", code, body)
	}
	if got, _ := f.q.GetShopOrder(ctx, late.ID, f.orgA); got.Status != shop.StatusManualReview || got.RefundedMinor != 1000 {
		t.Fatalf("order after the partial refund: status %s refunded %d; want manual_review and 1000", got.Status, got.RefundedMinor)
	}
	if v := f.orderRefundHold(late.ID); v != shop.RefundHoldPartialRefund {
		t.Fatalf("refund_hold = %v; want partial_refund", v)
	}
	f.exec(`UPDATE shop_variants SET stock = stock + 1 WHERE id = $1`, variant)
	stock := f.variant(variant).Stock
	calls := []struct{ what, path, body string }{
		{"resolve fulfil", base + "/resolve", `{"action":"fulfil"}`},
		{"handed_over", base + "/fulfillment", `{"step":"handed_over"}`},
		{"ship", base + "/ship", `{}`},
	}
	for _, c := range calls {
		code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, c.path), f.ownerA, c.body)
		if code != http.StatusConflict || shopErrCode(body) != "shop.partial_refund_review" {
			t.Fatalf("%s after a partial refund = %d %v; want 409 shop.partial_refund_review", c.what, code, body)
		}
		if v := f.variant(variant); v.Stock != stock {
			t.Fatalf("stock after the refused %s = %d; want %d", c.what, v.Stock, stock)
		}
	}
	if got, _ := f.q.GetShopOrder(ctx, late.ID, f.orgA); got.Status != shop.StatusManualReview || got.ShippedAt != nil {
		t.Fatalf("order after the refusals: status %s shipped_at %v", got.Status, got.ShippedAt)
	}
}

// A delivery group's hand-over of an order with a pending refund is not an
// error for the sales bot: the answer is the outcome refund_hold with the
// card, and nothing ships.
func TestShopRefundHold_DeliveryGroupGetsAnOutcome(t *testing.T) {
	e := newDeliveryEnv(t)
	e.pendingRefunds()
	_, variant := e.openShop(4500, 3)
	o := e.paidOrder(variant, 1)
	chat := fmt.Sprintf("-100%d", 1000000+uuid.New().ID()%8999999)
	e.insertChat(&e.orgA, chat, "shop_delivery")
	if code, body, _ := e.do(http.MethodPost, e.orgPath(e.orgA, "/orders/"+o.ID.String()+"/refund"), e.ownerA, `{"amount_minor":1000}`); code != http.StatusOK {
		t.Fatalf("partial refund = %d %v", code, body)
	}
	code, body := e.botStep(deliverySvcToken, chat, o.ID, "handed_over", `,"tracking":"TG-9"`)
	if code != http.StatusOK || body["outcome"] != "refund_hold" || body["card"] == nil {
		t.Fatalf("group hand-over with a pending refund = %d %v; want 200 outcome refund_hold with the card", code, body)
	}
	if got, _ := e.q.GetShopOrder(context.Background(), o.ID, e.orgA); got.ShippedAt != nil || got.Status != shop.StatusPaid {
		t.Fatalf("order after the group's press: status %s shipped_at %v; want paid, not shipped", got.Status, got.ShippedAt)
	}
}
