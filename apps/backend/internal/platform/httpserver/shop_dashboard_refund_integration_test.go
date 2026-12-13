//go:build integration

package httpserver

// shop_dashboard_refund_integration_test.go — a refund the organizer makes in
// the payment provider's own dashboard for a merchandise shop order (a payment
// with no checkout session) moves the shop order exactly like a refund made
// from the panel: status, refunded_minor and the refund event, in the same
// transaction that records the refund. Only Stripe reads a dashboard refund
// back (payments.Capabilities.RefundLookup), so only Stripe reaches this path.
// Run against a FRESH migrated and seeded database (AGENTS.md CI-Integration
// recipe):
//
//	go test -tags integration -run TestShopDashboardRefund ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// dashboardRefund registers a succeeded refund of the order's payment with
// the stub provider and delivers its refund.updated event to the
// organization's per-config webhook route.
func (f *shopFixture) dashboardRefund(o gen.ShopOrderRow, refundID string, amount int64) (int, string) {
	f.t.Helper()
	ctx := context.Background()
	var ref string
	if err := f.pool.QueryRow(ctx, `SELECT COALESCE(provider_charge_ref, '') FROM payment_intents WHERE id = $1`,
		*o.PaymentIntentID).Scan(&ref); err != nil {
		f.t.Fatalf("payment charge ref: %v", err)
	}
	if ref == "" {
		ref = "pi_shopdash_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		f.exec(`UPDATE payment_intents SET provider_charge_ref = $2 WHERE id = $1`, *o.PaymentIntentID, ref)
	}
	f.stripe.setRefund(refundID, "succeeded", int(amount), "ils", ref)
	body := []byte(fmt.Sprintf(`{"id":"evt_%s","type":"refund.updated","data":{"object":{"id":%q,"object":"refund","status":"succeeded","amount":%d,"currency":"ils","payment_intent":%q}}}`,
		refundID, refundID, amount, ref))
	code, raw := postSignedWebhookTo(f.t, f.srv, "/v1/payment-intents/webhook/"+f.configA.String(), body, f.webhookSecretA)
	return code, string(raw)
}

func (f *shopFixture) shopOrder(id uuid.UUID) gen.ShopOrderRow {
	f.t.Helper()
	o, err := f.q.GetShopOrder(context.Background(), id, f.orgA)
	if err != nil {
		f.t.Fatalf("GetShopOrder: %v", err)
	}
	return o
}

func (f *shopFixture) dashboardRows(paymentIntentID uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM refunds
		WHERE payment_intent_id = $1 AND origin = 'provider_dashboard'`, paymentIntentID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// A full refund made in the provider's dashboard refunds the shop order, and
// the order can no longer be fulfilled or shipped; a replay changes nothing.
func TestShopDashboardRefund_FullRefundsTheOrder(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 5)
	o := f.paidOrder(variant, 1) // 4500 + 5000 shipping
	if o.Status != shop.StatusPaid {
		t.Fatalf("order status before the refund = %s; want paid", o.Status)
	}

	refundID := "re_shopdash_" + uuid.NewString()[:8]
	if code, body := f.dashboardRefund(o, refundID, o.Total); code != http.StatusOK {
		t.Fatalf("dashboard refund webhook = %d %s", code, body)
	}
	got := f.shopOrder(o.ID)
	if got.Status != shop.StatusRefunded || got.RefundedMinor != o.Total {
		t.Fatalf("after a full dashboard refund status %s refunded %d; want refunded and %d", got.Status, got.RefundedMinor, o.Total)
	}
	if n := f.outboxCount(shop.EventOrderRefunded, o.ID); n != 1 {
		t.Fatalf("refunded events = %d; want 1", n)
	}

	// A redelivery of the same event doubles nothing.
	if code, body := f.dashboardRefund(o, refundID, o.Total); code != http.StatusOK {
		t.Fatalf("replayed webhook = %d %s", code, body)
	}
	got = f.shopOrder(o.ID)
	if got.Status != shop.StatusRefunded || got.RefundedMinor != o.Total || f.dashboardRows(*o.PaymentIntentID) != 1 {
		t.Fatalf("after a replay status %s refunded %d rows %d; want refunded, %d, 1",
			got.Status, got.RefundedMinor, f.dashboardRows(*o.PaymentIntentID), o.Total)
	}
	if n := f.outboxCount(shop.EventOrderRefunded, o.ID); n != 1 {
		t.Fatalf("refunded events after a replay = %d; want 1", n)
	}

	base := "/orders/" + o.ID.String()
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, base+"/ship"), f.ownerA, `{"tracking_note":"TRK1"}`); code != http.StatusConflict {
		t.Fatalf("ship of a refunded order = %d %v; want 409", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, base+"/fulfillment"), f.ownerA, `{"step":"packed"}`); code != http.StatusConflict {
		t.Fatalf("fulfillment step of a refunded order = %d %v; want 409", code, body)
	}
}

// A partial refund made in the provider's dashboard makes the order
// partially_refunded with the refunded amount; a replay doubles nothing and a
// second partial refund adds up.
func TestShopDashboardRefund_PartialRefundsAddUp(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 5)
	o := f.paidOrder(variant, 2) // 9000 + 5000 shipping

	first := "re_shopdash_" + uuid.NewString()[:8]
	if code, body := f.dashboardRefund(o, first, 2000); code != http.StatusOK {
		t.Fatalf("partial dashboard refund webhook = %d %s", code, body)
	}
	got := f.shopOrder(o.ID)
	if got.Status != shop.StatusPartiallyRefunded || got.RefundedMinor != 2000 {
		t.Fatalf("after a partial refund status %s refunded %d; want partially_refunded and 2000", got.Status, got.RefundedMinor)
	}
	if code, body := f.dashboardRefund(o, first, 2000); code != http.StatusOK {
		t.Fatalf("replayed webhook = %d %s", code, body)
	}
	if got = f.shopOrder(o.ID); got.RefundedMinor != 2000 || f.dashboardRows(*o.PaymentIntentID) != 1 {
		t.Fatalf("after a replay refunded %d rows %d; want 2000 and 1", got.RefundedMinor, f.dashboardRows(*o.PaymentIntentID))
	}
	if n := f.outboxCount(shop.EventOrderRefunded, o.ID); n != 1 {
		t.Fatalf("refunded events after a replay = %d; want 1", n)
	}

	if code, body := f.dashboardRefund(o, "re_shopdash_"+uuid.NewString()[:8], 1000); code != http.StatusOK {
		t.Fatalf("second partial dashboard refund webhook = %d %s", code, body)
	}
	if got = f.shopOrder(o.ID); got.Status != shop.StatusPartiallyRefunded || got.RefundedMinor != 3000 {
		t.Fatalf("after two partial refunds status %s refunded %d; want partially_refunded and 3000", got.Status, got.RefundedMinor)
	}
	// The order can still be shipped.
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.ID.String()+"/ship"), f.ownerA, `{"tracking_note":"TRK1"}`); code != http.StatusOK {
		t.Fatalf("ship of a partly refunded order = %d %v; want 200", code, body)
	}
}

// When the order cannot be updated, the refund is not recorded either: the
// webhook answers 500, the provider delivers it again, and the redelivery
// records the refund and refunds the order.
func TestShopDashboardRefund_FailedProjectionIsRetried(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 5)
	o := f.paidOrder(variant, 1)
	ctx := context.Background()

	fn := "shopdash_block_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	f.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF OLD.id = '%s'::uuid THEN RAISE EXCEPTION 'blocked by test'; END IF;
			RETURN NEW;
		END $$`, fn, o.ID))
	f.exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE UPDATE ON shop_orders FOR EACH ROW EXECUTE FUNCTION %s()`, fn, fn))
	dropped := false
	drop := func() {
		if dropped {
			return
		}
		dropped = true
		_, _ = f.pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON shop_orders`, fn))
		_, _ = f.pool.Exec(ctx, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn))
	}
	t.Cleanup(drop)

	refundID := "re_shopdash_" + uuid.NewString()[:8]
	if code, body := f.dashboardRefund(o, refundID, o.Total); code != http.StatusInternalServerError {
		t.Fatalf("webhook while the order cannot be updated = %d %s; want 500", code, body)
	}
	if n := f.dashboardRows(*o.PaymentIntentID); n != 0 {
		t.Fatalf("a refund whose order was not updated was recorded (%d row(s)); want none", n)
	}
	if got := f.shopOrder(o.ID); got.Status != shop.StatusPaid || got.RefundedMinor != 0 {
		t.Fatalf("order after the failed delivery status %s refunded %d; want paid and 0", got.Status, got.RefundedMinor)
	}

	drop()
	if code, body := f.dashboardRefund(o, refundID, o.Total); code != http.StatusOK {
		t.Fatalf("redelivered webhook = %d %s", code, body)
	}
	if got := f.shopOrder(o.ID); got.Status != shop.StatusRefunded || got.RefundedMinor != o.Total {
		t.Fatalf("after the redelivery status %s refunded %d; want refunded and %d", got.Status, got.RefundedMinor, o.Total)
	}
	if n := f.dashboardRows(*o.PaymentIntentID); n != 1 {
		t.Fatalf("dashboard refunds after the redelivery = %d; want 1", n)
	}
}

// A dashboard refund recorded before the shop order followed it (an order
// left paid) is caught up when the provider delivers the same event again.
func TestShopDashboardRefund_ReplayCatchesUpAnOrderLeftBehind(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 5)
	o := f.paidOrder(variant, 1)

	refundID := "re_shopdash_" + uuid.NewString()[:8]
	if code, body := f.dashboardRefund(o, refundID, o.Total); code != http.StatusOK {
		t.Fatalf("dashboard refund webhook = %d %s", code, body)
	}
	// Put the order back where a refund recorded without the projection left it.
	f.exec(`UPDATE shop_orders SET status = 'paid', refunded_minor = 0 WHERE id = $1`, o.ID)
	if code, body := f.dashboardRefund(o, refundID, o.Total); code != http.StatusOK {
		t.Fatalf("replayed webhook = %d %s", code, body)
	}
	if got := f.shopOrder(o.ID); got.Status != shop.StatusRefunded || got.RefundedMinor != o.Total {
		t.Fatalf("after the replay status %s refunded %d; want refunded and %d", got.Status, got.RefundedMinor, o.Total)
	}
	if n := f.dashboardRows(*o.PaymentIntentID); n != 1 {
		t.Fatalf("dashboard refunds after the replay = %d; want 1", n)
	}
}
