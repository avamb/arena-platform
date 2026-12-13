//go:build integration

package httpserver

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestCheckoutShopWebhookSettlesBothOrders(t *testing.T) {
	for _, amountMismatch := range []bool{false, true} {
		name := "rollback_and_redelivery"
		if amountMismatch {
			name = "amount_mismatch"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			pool := integrationPool(t)
			f := newAllPayFixture(t, ctx, pool, "cart-webhook")
			t.Cleanup(f.cleanup)
			variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
			t.Cleanup(func() {
				if _, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM outbox_events WHERE aggregate_id IN
					(SELECT id::text FROM shop_orders WHERE org_id = $1)`, f.orgID); err != nil {
					t.Error(err)
				}
			})
			stub := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, stub)
			start := lateStartCheckout(t, srv, f, map[string]any{
				"shop_items":    []any{checkoutShopItem(f.sessionID, variant, 1)},
				"age_confirmed": true,
			})
			csID := uuid.MustParse(start.CheckoutSession.ID)
			pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, csID.String())
			if err != nil || pi.ShopAmount != 700 {
				t.Fatalf("intent shop amount = %d, err = %v", pi.ShopAmount, err)
			}
			stub.markPaid(t, csID.String())
			if amountMismatch {
				stub.setAmount(csID.String(), pi.Amount-100)
			}
			body := f.webhook(t, csID.String(), 1, pi.Amount, f.apiKey)
			post := func(want int) {
				t.Helper()
				if code, reply := postAllPayWebhook(t, srv, f.configWebhookPath(), body); code != want {
					t.Fatalf("webhook = %d %s, want %d", code, reply, want)
				}
			}
			checkShop := func(wantState string, wantStock int, checkIntent bool) {
				t.Helper()
				var state string
				var stock int
				var intent *uuid.UUID
				err := pool.QueryRow(ctx, `
					SELECT o.status, v.stock, o.payment_intent_id
					FROM shop_orders o JOIN shop_order_items i ON i.order_id = o.id
					JOIN shop_variants v ON v.id = i.variant_id
					WHERE o.checkout_session_id = $1`, csID).Scan(&state, &stock, &intent)
				if err != nil || state != wantState || stock != wantStock || (checkIntent && (intent == nil || *intent != pi.ID)) {
					t.Fatalf("shop = %q, stock = %d, intent = %v, err = %v", state, stock, intent, err)
				}
			}

			if amountMismatch {
				post(http.StatusOK)
				m := moneyFootprintOf(t, ctx, pool, csID, csID.String())
				if m.IntentState != "manual_review" || m.FailureCode != "paid_amount_mismatch" ||
					m.Checkout != "manual_review" || m.Order != "manual_review" || m.IssueJobs != 0 {
					t.Fatalf("amount mismatch left %+v", m)
				}
				checkShop("manual_review", 4, false)
				return
			}

			// A mismatched shop snapshot fails after the ticket writes.
			shopCartExec(t, pool, `UPDATE shop_orders SET subtotal = 800, total = 800 WHERE checkout_session_id = $1`, csID)
			post(http.StatusInternalServerError)
			m := moneyFootprintOf(t, ctx, pool, csID, csID.String())
			if m.IntentState != pi.State || m.Checkout != "pricing_confirmed" || m.Order != "pending_payment" || m.IssueJobs != 0 {
				t.Fatalf("rollback left %+v", m)
			}
			checkShop("pending_payment", 4, false)

			shopCartExec(t, pool, `UPDATE shop_orders SET subtotal = 700, total = 700 WHERE checkout_session_id = $1`, csID)
			post(http.StatusOK)
			post(http.StatusOK)
			m = moneyFootprintOf(t, ctx, pool, csID, csID.String())
			if m.IntentState != "succeeded" || m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 {
				t.Fatalf("redelivery left %+v", m)
			}
			checkShop("paid", 3, true)
		})
	}
}
