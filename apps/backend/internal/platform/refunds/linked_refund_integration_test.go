//go:build integration

package refunds_test

import (
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestLinkedRefundUsesBothBalancesAndProjectsShopOrder(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t, testPool(t), "pay03fake")
	shopID := addShopPart(t, f)
	t.Cleanup(func() {
		f.exec(t, `DELETE FROM outbox_events WHERE aggregate_id = $1`, shopID.String())
	})
	f.exec(t, `UPDATE shop_orders SET origin = 'ticket_cart', checkout_session_id = $2,
		pickup_session_id = $3, delivery_kind = 'pickup' WHERE id = $1`, shopID, f.cs, f.session)
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, state, origin)
		VALUES ($1, $2, $3, 5200, 'EUR', 'succeeded', 'provider_dashboard')`, f.payment, f.org, f.order)
	products := shop.New(f.pool, nil)
	order, err := products.SyncRefunds(ctx, f.org, shopID)
	if err != nil || order.Status != shop.StatusPaid || order.RefundedMinor != 0 {
		t.Fatalf("shop order after unallocated refund = %s/%d, error = %v", order.Status, order.RefundedMinor, err)
	}

	// Record a refund without driving it, then let the engine settle it later.
	result, err := products.Refund(ctx, shop.RefundInput{OrgID: f.org, OrderID: shopID, IdempotencyKey: shopID.String()})
	if err != nil || result.Refund.Amount != 300 || result.Order.RefundedMinor != 0 {
		t.Fatalf("pending shop refund = %d, projected = %d, error = %v", result.Refund.Amount, result.Order.RefundedMinor, err)
	}
	module := &fakeModule{partial: true, lookup: payments.RefundResult{Status: payments.RefundFailed}}
	engine := f.engineWith(module, true, func(o *refunds.Options) {
		o.ProjectPayment = products.ProjectPaymentTx
	})
	refund, err := engine.Drive(ctx, result.Refund.ID)
	if err != nil || refund.State != refunds.StateSucceeded || refund.ProviderRefundID == nil {
		t.Fatalf("shop refund after drive = %s, error = %v", refund.State, err)
	}
	checkOrders := func(wantStatus string, wantAmount int64) {
		t.Helper()
		q := gen.New(f.pool)
		got, err := q.GetShopOrder(ctx, shopID, f.org)
		if err != nil || got.Status != wantStatus || got.RefundedMinor != wantAmount {
			t.Fatalf("shop order = %s/%d, want %s/%d, error = %v", got.Status, got.RefundedMinor, wantStatus, wantAmount, err)
		}
		tickets, err := q.GetOrderByCheckoutSession(ctx, f.cs)
		if err != nil || tickets.Status != "paid" {
			t.Fatalf("ticket order = %s, error = %v", tickets.Status, err)
		}
	}
	checkOrders(shop.StatusPartiallyRefunded, 300)
	found, err := engine.ApplyProviderRefund(ctx, f.org, "pay03fake", *refund.ProviderRefundID,
		payments.RefundResult{Status: payments.RefundFailed})
	if err != nil || !found {
		t.Fatalf("reversing shop refund: found = %t, error = %v", found, err)
	}
	checkOrders(shop.StatusPaid, 0)
}
