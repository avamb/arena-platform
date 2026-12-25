//go:build integration

package httpserver

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestSharedDashboardRefundAllocatesAnExactPart(t *testing.T) {
	tests := []struct {
		name                string
		shopAmount          int
		refundAmount        int
		priorAmount         int
		wantShop            bool
		wantTicketCancelled bool
		wantReview          bool
		// One refund of the whole charge splits into the tickets and the goods.
		alsoGoods bool
	}{
		{name: "shop", shopAmount: 1000, refundAmount: 1000, wantShop: true},
		{name: "tickets", shopAmount: 1000, refundAmount: 5000, wantTicketCancelled: true},
		{name: "both parts", shopAmount: 1000, refundAmount: 6000, wantTicketCancelled: true, alsoGoods: true},
		{name: "equal parts", shopAmount: 5000, refundAmount: 5000, wantReview: true},
		// The whole payment is back: the tickets go, and the capped amount and
		// the goods' order are for an operator.
		{name: "capped to an exact part", shopAmount: 1000, refundAmount: 6000, priorAmount: 1000, wantTicketCancelled: true, wantReview: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newDashEnv(t, "DASHCART")
			ctx := t.Context()
			shopID := uuid.New()
			token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
			e.exec(t, `UPDATE payment_intents SET shop_amount = $2, amount = 5000 + $2::bigint WHERE id = $1`, e.f.pay, tt.shopAmount)
			e.exec(t, `INSERT INTO shop_orders
				(id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, paid_at,
				 origin, checkout_session_id, pickup_session_id, delivery_kind)
				VALUES ($1, $2, $3, 'paid', 'EUR', $4, $4, $5, now(), 'ticket_cart', $6, $7, 'pickup')`,
				shopID, e.org, token, tt.shopAmount, e.f.pay, e.f.cs, e.f.session)
			t.Cleanup(func() {
				e.exec(t, `DELETE FROM outbox_events WHERE aggregate_id = $1 OR aggregate_id IN
					(SELECT id::text FROM refunds WHERE payment_intent_id = $2)`, shopID.String(), e.f.pay)
				e.exec(t, `DELETE FROM shop_orders WHERE id = $1`, shopID)
			})
			if tt.priorAmount > 0 {
				e.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, state, origin)
					VALUES ($1, $2, $3, $4, 'EUR', 'succeeded', 'provider_dashboard')`, e.f.pay, e.org, e.f.order, tt.priorAmount)
			}

			ref := "re_cart_" + uuid.NewString()
			e.stub.setRefund(ref, "succeeded", tt.refundAmount, "eur", e.piRef)
			if tt.wantShop {
				constraint := "shop_dashboard_" + token[:16]
				e.exec(t, fmt.Sprintf(`ALTER TABLE shop_orders ADD CONSTRAINT %s
					CHECK (id <> '%s' OR refunded_minor = 0) NOT VALID`, constraint, shopID))
				drop := "ALTER TABLE shop_orders DROP CONSTRAINT IF EXISTS " + constraint
				t.Cleanup(func() { e.exec(t, drop) })
				code, body := e.post(t, "refund.updated", ref, e.piRef, tt.refundAmount)
				if code != http.StatusInternalServerError {
					t.Fatalf("delivery when shop projection fails = %d %v, want 500", code, body)
				}
				if n := e.count(t, `payment_intent_id = $1 AND provider_refund_id = $2`, e.f.pay, ref); n != 0 {
					t.Fatalf("dashboard refunds after failed projection = %d, want 0", n)
				}
				e.exec(t, drop)
			}
			code, body := e.post(t, "refund.updated", ref, e.piRef, tt.refundAmount)
			if code != http.StatusOK || body["processed"] != true {
				t.Fatalf("delivery = %d %v, want processed", code, body)
			}
			if code, body := e.post(t, "refund.updated", ref, e.piRef, tt.refundAmount); code != http.StatusOK {
				t.Fatalf("replayed delivery = %d %v", code, body)
			}
			if n := e.count(t, `payment_intent_id = $1 AND provider_refund_id = $2`, e.f.pay, ref); n != 1 {
				t.Fatalf("dashboard refunds = %d, want 1", n)
			}
			var linked, ticketOrder *uuid.UUID
			var failureCode string
			err := e.f.pool.QueryRow(ctx, `SELECT shop_order_id, order_id, COALESCE(failure_code, '') FROM refunds
				WHERE payment_intent_id = $1 AND provider_refund_id = $2`, e.f.pay, ref).Scan(&linked, &ticketOrder, &failureCode)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantShop {
				if linked == nil || *linked != shopID || ticketOrder != nil || failureCode != "" {
					t.Fatalf("refund targets = %v/%v, reason = %q", linked, ticketOrder, failureCode)
				}
			} else if linked != nil || ticketOrder == nil || *ticketOrder != e.f.order {
				t.Fatalf("refund targets = %v/%v, want checkout order reference only", linked, ticketOrder)
			}
			review := failureCode == refunds.DashboardPartial || failureCode == refunds.DashboardCapped
			if review != tt.wantReview {
				t.Fatalf("refund reason = %q, want review=%t", failureCode, tt.wantReview)
			}
			var shopStatus, ticketStatus string
			var refunded int
			err = e.f.pool.QueryRow(ctx, `SELECT status, refunded_minor FROM shop_orders WHERE id = $1`, shopID).Scan(&shopStatus, &refunded)
			if err != nil {
				t.Fatal(err)
			}
			wantShopStatus, wantRefunded := "paid", 0
			if tt.wantShop || tt.alsoGoods {
				wantShopStatus, wantRefunded = "refunded", tt.shopAmount
			}
			if shopStatus != wantShopStatus || refunded != wantRefunded {
				t.Fatalf("shop order = %s/%d, want %s/%d", shopStatus, refunded, wantShopStatus, wantRefunded)
			}
			var shopEvents int
			err = e.f.pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE event_type = $1 AND aggregate_id = $2`,
				shop.EventOrderRefunded, shopID.String()).Scan(&shopEvents)
			if err != nil || (tt.wantShop || tt.alsoGoods) && shopEvents != 1 || !tt.wantShop && !tt.alsoGoods && shopEvents != 0 {
				t.Fatalf("shop refund events = %d, want one only for an allocated shop refund, error = %v", shopEvents, err)
			}
			err = e.f.pool.QueryRow(ctx, `SELECT status FROM orders WHERE id = $1`, e.f.order).Scan(&ticketStatus)
			if err != nil {
				t.Fatal(err)
			}
			wantOrderStatus, wantTicketStatus := "paid", "active"
			if tt.wantTicketCancelled {
				wantOrderStatus, wantTicketStatus = "refunded", "cancelled"
			}
			if ticketStatus != wantOrderStatus {
				t.Fatalf("ticket order = %s, want %s", ticketStatus, wantOrderStatus)
			}
			wantHeld := tt.wantReview && !tt.wantTicketCancelled
			for _, id := range e.f.tickets {
				var status string
				var held bool
				err := e.f.pool.QueryRow(ctx, `SELECT status, review_hold FROM tickets WHERE id = $1`, id).Scan(&status, &held)
				if err != nil || status != wantTicketStatus || held != wantHeld {
					t.Fatalf("ticket = %s/%t, want %s/%t, error = %v", status, held, wantTicketStatus, wantHeld, err)
				}
			}
		})
	}
}
