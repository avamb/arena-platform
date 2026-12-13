//go:build integration

package httpserver

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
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

func TestLatePaymentLinkedCartRefunds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		freeTickets bool
		sellerRoute bool
	}{
		{name: "both_parts_with_rollback"},
		{name: "only_products", freeTickets: true},
		{name: "no_automatic_refund", sellerRoute: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := integrationPool(t)
			f, cleanup := lateFixture(t, ctx, pool, "cart-late")
			t.Cleanup(cleanup)
			variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
			stub := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, stub)
			if tc.freeTickets {
				shopCartExec(t, pool, `UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, f.tierID)
			}
			start := lateStartCheckout(t, srv, f, map[string]any{
				"shop_items":    []any{checkoutShopItem(f.sessionID, variant, 1)},
				"age_confirmed": true,
			})
			csID := uuid.MustParse(start.CheckoutSession.ID)
			q := gen.New(pool)
			pi, err := q.GetPaymentIntentByProviderID(ctx, csID.String())
			if err != nil || pi.ShopAmount != 700 {
				t.Fatalf("intent shop amount = %d, err = %v", pi.ShopAmount, err)
			}
			if tc.freeTickets != (pi.TicketAmount() == 0) {
				t.Fatalf("unexpected ticket amount %d for scenario %s", pi.TicketAmount(), tc.name)
			}
			ord, err := q.GetOrderByCheckoutSession(ctx, csID)
			if err != nil {
				t.Fatal(err)
			}
			var shopID uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM shop_orders WHERE checkout_session_id = $1`, csID).Scan(&shopID); err != nil {
				t.Fatal(err)
			}
			// Leave the product hold in place when the ticket checkout closes.
			shopCartExec(t, pool, `UPDATE checkout_sessions SET state = 'abandoned' WHERE id = $1`, csID)
			shopCartExec(t, pool, `UPDATE orders SET status = 'cancelled' WHERE id = $1`, ord.ID)
			if tc.sellerRoute {
				shopCartExec(t, pool, `UPDATE orders SET source = 'bil24_gateway' WHERE id = $1`, ord.ID)
			}
			stub.markPaid(t, csID.String())
			hook := f.webhook(t, csID.String(), 1, pi.Amount, f.apiKey)
			post := func(want int) {
				t.Helper()
				if got, body := postAllPayWebhook(t, srv, f.configWebhookPath(), hook); got != want {
					t.Fatalf("webhook = %d %s, want %d", got, body, want)
				}
			}
			if !tc.freeTickets && !tc.sellerRoute {
				shopCartExec(t, pool, `UPDATE shop_orders SET subtotal = 800, total = 800 WHERE id = $1`, shopID)
				post(http.StatusInternalServerError)
				var refunds, late int
				var state, shopState string
				err := pool.QueryRow(ctx, `SELECT pi.state, o.status,
				    (SELECT count(*) FROM refunds WHERE payment_intent_id = pi.id),
				    (SELECT count(*) FROM late_payments WHERE payment_intent_id = pi.id)
				    FROM payment_intents pi JOIN shop_orders o ON o.id = $2 WHERE pi.id = $1`,
					pi.ID, shopID).Scan(&state, &shopState, &refunds, &late)
				if err != nil || state != pi.State || shopState != "pending_payment" || refunds != 0 || late != 0 {
					t.Fatalf("rollback: intent=%s shop=%s refunds=%d late=%d err=%v", state, shopState, refunds, late, err)
				}
				shopCartExec(t, pool, `UPDATE shop_orders SET subtotal = 700, total = 700 WHERE id = $1`, shopID)
			}
			post(http.StatusOK)
			post(http.StatusOK)

			var shopState, checkoutState, outcome, reason, shopReason string
			var stock, releases, jobs int
			err = pool.QueryRow(ctx, `SELECT o.status, c.state, l.outcome, l.reason,
			    COALESCE(o.metadata->>'linked_review_reason', ''), v.stock,
			    (SELECT count(*) FROM shop_stock_moves WHERE order_id = o.id AND reason = 'release'),
			    (SELECT count(*) FROM worker_jobs WHERE job_type = $4 AND payload->>'payment_intent_id' = l.payment_intent_id::text)
			    FROM shop_orders o JOIN checkout_sessions c ON c.id = o.checkout_session_id
			    JOIN late_payments l ON l.payment_intent_id = $2
			    JOIN shop_variants v ON v.id = $3 WHERE o.id = $1`, shopID, pi.ID, variant, latepayment.JobTypeEmail).
				Scan(&shopState, &checkoutState, &outcome, &reason, &shopReason, &stock, &releases, &jobs)
			if err != nil || stock != 4 || jobs != 1 {
				t.Fatalf("late settlement: stock=%d letter jobs=%d err=%v", stock, jobs, err)
			}
			key := "late_payment:" + pi.ID.String()
			var count, tickets, products int
			var sum int64
			err = pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(amount), 0),
			    count(*) FILTER (WHERE order_id = $2 AND shop_order_id IS NULL AND amount = $4
			        AND state = 'provider_pending' AND idempotency_key = $6),
			    count(*) FILTER (WHERE shop_order_id = $3 AND order_id IS NULL AND amount = $5
			        AND state = 'provider_pending' AND idempotency_key = $7)
			    FROM refunds WHERE payment_intent_id = $1`,
				pi.ID, ord.ID, shopID, pi.TicketAmount(), pi.ShopAmount, key, key+":shop:"+shopID.String()).
				Scan(&count, &sum, &tickets, &products)
			if err != nil {
				t.Fatal(err)
			}
			if tc.sellerRoute {
				if shopState != "manual_review" || checkoutState != "manual_review" || outcome != latepayment.OutcomeOperatorReview ||
					reason != latepayment.ReasonProviderRefundUnavailable || shopReason != reason || releases != 0 || count != 0 {
					t.Fatalf("manual review: shop=%s checkout=%s outcome=%s reason=%s shop reason=%s releases=%d refunds=%d",
						shopState, checkoutState, outcome, reason, shopReason, releases, count)
				}
				return
			}
			wantTickets := 1
			if tc.freeTickets {
				wantTickets = 0
			}
			if shopState != "cancelled" || outcome != latepayment.OutcomeRefundRequested || releases != 1 ||
				count != wantTickets+1 || tickets != wantTickets || products != 1 || sum != pi.Amount {
				t.Fatalf("late refunds: shop=%s outcome=%s releases=%d count=%d tickets=%d products=%d sum=%d",
					shopState, outcome, releases, count, tickets, products, sum)
			}
		})
	}
}
