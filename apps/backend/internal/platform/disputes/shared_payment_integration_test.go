//go:build integration

package disputes_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/disputes"
)

func TestSharedPaymentDispute(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := newEmailFixture(t, ctx, pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE payment_intents SET amount = 15000, shop_amount = 3000 WHERE id = $1`, f.pay)
	shopID, topupID := uuid.New(), uuid.New()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM shop_orders WHERE id IN ($1, $2)`, shopID, topupID)
	})
	exec(`INSERT INTO shop_orders
			(id, org_id, order_token, status, delivery_kind, currency, subtotal, total, origin,
			 checkout_session_id, ticket_order_id, pickup_session_id, payment_intent_id, paid_at, shipped_at, fulfillment_step)
		VALUES ($1, $3, replace($1::uuid::text, '-', '') || repeat('0', 32), 'shipped', 'pickup',
			 'ILS', 3000, 3000, 'ticket_cart', $4, $5, $6, $7, now(), now(), 'handed_over'),
			($2, $3, replace($2::uuid::text, '-', '') || repeat('0', 32), 'paid', 'pickup',
			 'ILS', 1000, 1000, 'ticket_topup', NULL, $5, $6, NULL, now(), NULL, 'waiting')`,
		shopID, topupID, f.org, f.cs, f.order, f.session, f.pay)
	exec(`INSERT INTO shop_order_items (order_id, product_title, variant_title, qty, unit_price_minor, total_minor, ordinal)
		VALUES ($1, 'Poster', 'Large', 2, 1500, 3000, 1)`, shopID)
	retryRef := uuid.NewString()
	exec(`INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, shop_amount, currency, state)
		VALUES ($1, $2, 'allpay', $3, 15000, 3000, 'ILS', 'succeeded')`, f.cs, f.org, retryRef)

	svc := disputes.New(disputes.Options{DB: pool})
	event := disputes.RecordInput{OrgID: f.org, Provider: "allpay", Event: payments.NormalizedEvent{
		Kind: payments.EventDisputeOpened, Type: "allpay.chargeback",
		Dispute: &payments.Dispute{ID: f.cs.String(), PaymentIntentID: f.cs.String(), Status: "chargeback"},
	}}
	first, err := svc.RecordProviderEvent(ctx, event)
	if err != nil || !first.Created {
		t.Fatalf("record dispute = %+v, %v", first, err)
	}
	out, err := svc.Build(ctx, f.org, first.DisputeID, disputes.Actor{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := svc.Get(ctx, f.org, first.DisputeID)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := disputes.CollectFacts(ctx, pool, d)
	if err != nil || facts.Order == nil || facts.Order.ID != f.order || len(facts.ShopOrders) != 1 {
		t.Fatalf("evidence orders = %v / %v, %v", facts.Order, facts.ShopOrders, err)
	}
	shop := facts.ShopOrders[0]
	if shop.ID != shopID || shop.HandedOverAt == nil || len(shop.Lines) != 1 {
		t.Fatalf("pickup evidence = %+v", shop)
	}
	if desc := out.Package.Fields["product_description"]; !strings.Contains(desc, "Poster / Large") ||
		!strings.Contains(desc, strconv.FormatInt(shop.Number, 10)) {
		t.Fatalf("product description = %q", desc)
	}

	assertState := func(org, order uuid.UUID, want string) {
		t.Helper()
		list, total, err := svc.List(ctx, org, disputes.ListFilter{OrderID: &order})
		if want == "" {
			if err != nil || total != 0 || len(list) != 0 {
				t.Fatalf("unrelated order matched %d disputes, %v", total, err)
			}
			return
		}
		if err != nil || total != 1 || len(list) != 1 || list[0].ID != first.DisputeID || list[0].State != want {
			t.Fatalf("order %s: disputes = %+v, total %d, %v", order, list, total, err)
		}
	}
	assertState(f.org, f.order, disputes.StateDraftReady)
	assertState(f.org, shopID, disputes.StateDraftReady)
	assertState(f.org, topupID, "")
	assertState(uuid.New(), shopID, "")

	event.Event.Kind = payments.EventDisputeUpdated
	event.Event.Type = "allpay.chargeback_revert"
	event.Event.Dispute.Status = "chargeback_revert"
	if got, err := svc.RecordProviderEvent(ctx, event); err != nil || got.DisputeID != first.DisputeID {
		t.Fatalf("revert = %+v, %v", got, err)
	}
	assertState(f.org, f.order, disputes.StateClosed)
	assertState(f.org, shopID, disputes.StateClosed)

	// If another attempt also took money, its dispute has no pickup order.
	event.Event.Kind = payments.EventDisputeOpened
	event.Event.Type = "allpay.chargeback"
	event.Event.Dispute = &payments.Dispute{ID: retryRef, PaymentIntentID: retryRef, Status: "chargeback"}
	retry, err := svc.RecordProviderEvent(ctx, event)
	if err != nil || !retry.Created {
		t.Fatalf("record the other attempt = %+v, %v", retry, err)
	}
	retryDispute, err := svc.Get(ctx, f.org, retry.DisputeID)
	if err != nil {
		t.Fatal(err)
	}
	retryFacts, err := disputes.CollectFacts(ctx, pool, retryDispute)
	if err != nil || len(retryFacts.ShopOrders) != 0 {
		t.Fatalf("the other attempt included product orders: %+v, %v", retryFacts.ShopOrders, err)
	}
	assertState(f.org, shopID, disputes.StateClosed)

	manual, err := svc.CreateManual(ctx, f.org, disputes.ManualInput{OrderID: f.order}, disputes.Actor{})
	if err != nil || manual.AmountMinor != 15000 || manual.PaymentIntentID == nil || *manual.PaymentIntentID != f.pay {
		t.Fatalf("manual dispute did not use the paid attempt: %+v, %v", manual, err)
	}
}
