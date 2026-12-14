//go:build integration

package refunds_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/handoverlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestTicketTopUpDashboardRefund(t *testing.T) {
	for name, amount := range map[string]int64{"full": 1000, "partial": 300} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t, testPool(t), "pay03fake")
			f.cleanProviderEvents(t)
			q := gen.New(f.pool)
			ref := uuid.NewString()
			pi, err := q.InsertPaymentIntent(ctx, nil, f.org, "pay03fake", &ref, 1000, "EUR", "succeeded", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.New()
			f.exec(t, `INSERT INTO shop_orders
				(id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, paid_at,
				 origin, ticket_order_id, pickup_session_id, delivery_kind)
				VALUES ($1, $2, md5($1::uuid::text) || md5($2::uuid::text), 'paid', 'EUR', 1000, 1000, $3, now(),
				 'ticket_topup', $4, $5, 'pickup')`, id, f.org, pi.ID, f.order, f.session)
			t.Cleanup(func() {
				f.exec(t, `DELETE FROM outbox_events WHERE aggregate_id = $1`, id.String())
				f.exec(t, `DELETE FROM shop_orders WHERE id = $1`, id)
			})
			products := shop.New(f.pool, nil)
			m := &fakeModule{lookup: payments.RefundResult{Status: payments.RefundSucceeded, AmountMinor: amount, Currency: "EUR"}}
			e := f.engineWith(m, true, func(o *refunds.Options) {
				o.ProjectPayment = products.ProjectPaymentTx
			})
			ev := payments.NormalizedEvent{ProviderRefundID: uuid.NewString(), ProviderChargeRef: ref, RefundStatus: payments.RefundSucceeded}
			res, err := e.RecordDashboardRefund(ctx, f.org, "pay03fake", ev, nil)
			if err != nil || !res.Created || res.Full != (amount == 1000) {
				t.Fatalf("dashboard refund = %+v, error = %v", res, err)
			}
			want := shop.StatusPartiallyRefunded
			if amount == 1000 {
				want = shop.StatusRefunded
			}
			order, err := q.GetShopOrder(ctx, id, f.org)
			if err != nil || order.Status != want || order.RefundedMinor != amount {
				t.Fatalf("order = %s/%d, want %s/%d, error = %v", order.Status, order.RefundedMinor, want, amount, err)
			}
			if amount < 1000 {
				return
			}
			requireClosed := func(err error) {
				t.Helper()
				var se *shop.Error
				if !errors.As(err, &se) || se.Code != "shop.fulfillment_order_closed" {
					t.Fatalf("expected closed order, got %v", err)
				}
			}
			_, err = products.Ship(ctx, f.org, id, "", shop.StepInput{})
			requireClosed(err)
			_, _, err = products.ApplyFulfillmentStep(ctx, f.org, id, shop.StepHandedOver, shop.StepInput{})
			requireClosed(err)
			scope := handoverlist.Scope{OrgID: f.org, SessionID: f.session}
			if err := f.pool.QueryRow(ctx, `SELECT event_id FROM sessions WHERE id=$1`, f.session).Scan(&scope.EventID); err != nil {
				t.Fatal(err)
			}
			list := handoverlist.New(f.pool, products, nil)
			changed, err := list.Mark(ctx, scope, handoverlist.ShopOrder, id, handoverlist.Actor{UserID: uuid.New(), Via: "web"})
			if changed || !errors.Is(err, handoverlist.ErrNotFound) {
				t.Fatalf("pickup changed=%t, error=%v", changed, err)
			}
		})
	}
}

func TestLinkedDashboardAllocation(t *testing.T) {
	for name, amount := range map[string]int64{"whole": 6000, "parts": 1000} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t, testPool(t), "pay03fake")
			f.cleanProviderEvents(t)
			id := addShopPartOf(t, f, 1000)
			t.Cleanup(func() {
				f.exec(t, `DELETE FROM outbox_events WHERE aggregate_id = $1`, id.String())
			})
			f.exec(t, `UPDATE shop_orders SET origin='ticket_cart', checkout_session_id=$2,
				pickup_session_id=$3, delivery_kind='pickup' WHERE id=$1`, id, f.cs, f.session)
			m := &fakeModule{lookup: payments.RefundResult{Status: payments.RefundSucceeded, AmountMinor: amount, Currency: "eur"}}
			e := f.engineWith(m, true, func(o *refunds.Options) {
				o.ProjectPayment = shop.New(f.pool, nil).ProjectPaymentTx
			})
			ev := payments.NormalizedEvent{ProviderRefundID: uuid.NewString(), ProviderChargeRef: f.paymentRef(t), RefundStatus: payments.RefundSucceeded}
			res, err := e.RecordDashboardRefund(ctx, f.org, "pay03fake", ev, nil)
			if err != nil || !res.Created || res.Full != (amount == 6000) || res.Refund.Amount != min(amount, 5000) {
				t.Fatalf("first: %+v %v", res, err)
			}
			order, err := gen.New(f.pool).GetShopOrder(ctx, id, f.org)
			if err != nil || order.Status != shop.StatusRefunded || order.RefundedMinor != 1000 {
				t.Fatalf("shop: %s %d %v", order.Status, order.RefundedMinor, err)
			}
			if replay, err := e.RecordDashboardRefund(ctx, f.org, "pay03fake", ev, nil); err != nil || replay.Created {
				t.Fatalf("replay: %+v %v", replay, err)
			}
			if amount == 1000 {
				ev.ProviderRefundID = uuid.NewString()
				next, err := e.RecordDashboardRefund(ctx, f.org, "pay03fake", ev, nil)
				if err != nil || !next.Created || next.Refund.ShopOrderID != nil || next.Full || next.Refund.FailureCode == nil || *next.Refund.FailureCode != refunds.DashboardPartial {
					t.Fatalf("next: %+v %v", next, err)
				}
			}
			var total, goods int64
			err = f.pool.QueryRow(ctx, `SELECT sum(amount),sum(amount) FILTER (WHERE shop_order_id=$2)
				FROM refunds WHERE payment_intent_id=$1`, f.payment, id).Scan(&total, &goods)
			if err != nil || total != min(amount, 5000)+1000 || goods != 1000 {
				t.Fatalf("total=%d goods=%d %v", total, goods, err)
			}
		})
	}
}

func TestLinkedRefundSweepRepairsShopProjection(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t, testPool(t), "pay03fake")
	shopID := addShopPart(t, f)
	t.Cleanup(func() {
		f.exec(t, `DELETE FROM outbox_events WHERE aggregate_id = $1`, shopID.String())
	})
	f.exec(t, `UPDATE shop_orders SET origin = 'ticket_cart', checkout_session_id = $2,
		pickup_session_id = $3, delivery_kind = 'pickup' WHERE id = $1`, shopID, f.cs, f.session)
	id := shopRefund(t, f, shopID, 300, "provider_pending")
	module := &fakeModule{partial: true}
	products := shop.New(f.pool, nil)
	blocked := true
	engine := f.engineWith(module, true, func(o *refunds.Options) {
		o.ProjectPayment = func(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
			if blocked {
				return errors.New("projection unavailable")
			}
			return products.ProjectPaymentTx(ctx, tx, id)
		}
	})
	check := func(wantStatus string, wantAmount int64, wantSettled bool) {
		t.Helper()
		order, err := gen.New(f.pool).GetShopOrder(ctx, shopID, f.org)
		if err != nil || order.Status != wantStatus || order.RefundedMinor != wantAmount {
			t.Fatalf("shop order = %s/%d, want %s/%d, error = %v", order.Status, order.RefundedMinor, wantStatus, wantAmount, err)
		}
		var settled bool
		err = f.pool.QueryRow(ctx, `SELECT settled_at IS NOT NULL FROM refunds WHERE id = $1`, id).Scan(&settled)
		if err != nil || settled != wantSettled {
			t.Fatalf("settled = %t, want %t, error = %v", settled, wantSettled, err)
		}
	}
	got, err := engine.Drive(ctx, id)
	if err != nil || got.State != refunds.StateSucceeded || module.callCount() != 1 {
		t.Fatalf("drive = %s, provider calls = %d, error = %v", got.State, module.callCount(), err)
	}
	check(shop.StatusPaid, 0, false)

	blocked = false
	f.exec(t, `UPDATE refunds SET updated_at = now() - interval '2 minutes' WHERE id = $1`, id)
	if report, err := engine.Sweep(ctx, time.Now(), nil); err != nil || report.Repaired != 1 {
		t.Fatalf("sweep = %+v, error = %v", report, err)
	}
	check(shop.StatusPartiallyRefunded, 300, true)
	if report, err := engine.Sweep(ctx, time.Now(), nil); err != nil || report.Repaired != 0 || module.callCount() != 1 {
		t.Fatalf("second sweep = %+v, provider calls = %d, error = %v", report, module.callCount(), err)
	}
}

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
