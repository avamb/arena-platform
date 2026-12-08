//go:build integration

package httpserver

// shop_refund_hold_integration_test.go — while a refund of a shop order is not
// settled, the goods neither leave the shelf nor leave the shop: resolve
// fulfil, the handed_over step and ship answer 409 shop.refund_in_progress and
// the stock stays as it was. Once the provider refused the refund they work
// again. A refund that has SUCCEEDED in part does not stop the shipment of a
// paid order (SA-10). Run against a FRESH migrated and seeded database:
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

func (f *shopFixture) orderRefundInProgress(orderID uuid.UUID) any {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgA, "/orders/"+orderID.String()), f.ownerA, "")
	if code != http.StatusOK {
		f.t.Fatalf("GET order = %d %v", code, body)
	}
	return body["refund_in_progress"]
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
	if v := f.orderRefundInProgress(late.ID); v != true {
		t.Fatalf("refund_in_progress = %v; want true", v)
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
	if v := f.orderRefundInProgress(late.ID); v != false {
		t.Fatalf("refund_in_progress after the refund failed = %v; want false", v)
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/resolve"), f.ownerA, `{"action":"fulfil"}`)
	if code != http.StatusOK || body["order"].(map[string]any)["status"] != shop.StatusPaid {
		t.Fatalf("resolve fulfil after the refund failed = %d %v; want 200, order paid", code, body)
	}
	if v := f.variant(variant); v.Stock != stock-1 {
		t.Fatalf("stock after fulfil = %d; want %d", v.Stock, stock-1)
	}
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
	if v := f.orderRefundInProgress(o.ID); v != true {
		t.Fatalf("refund_in_progress = %v; want true", v)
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
	if v := f.orderRefundInProgress(o.ID); v != false {
		t.Fatalf("refund_in_progress after the refund succeeded = %v; want false", v)
	}
	code, body, _ = f.do(http.MethodPost, f.orgPath(f.orgA, base+"/ship"), f.ownerA, `{}`)
	if code != http.StatusOK {
		t.Fatalf("ship after a settled partial refund = %d %v; want 200", code, body)
	}
	if got, _ := f.q.GetShopOrder(ctx, o.ID, f.orgA); got.Status != shop.StatusPartiallyRefunded || got.ShippedAt == nil {
		t.Fatalf("order after ship: status %s shipped_at %v; want partially_refunded and shipped", got.Status, got.ShippedAt)
	}
}
