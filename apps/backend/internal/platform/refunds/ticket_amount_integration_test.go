//go:build integration

package refunds_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

func addShopPart(t *testing.T, f *fixture) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	shopOrderID := uuid.New()
	token := strings.NewReplacer("-", "").Replace(uuid.NewString() + uuid.NewString())
	if _, err := f.pool.Exec(ctx, `UPDATE payment_intents SET amount = 5500, shop_amount = 500 WHERE id = $1`, f.payment); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO shop_orders
		(id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, paid_at)
		VALUES ($1, $2, $3, 'paid', 'EUR', 500, 500, $4, now())`, shopOrderID, f.org, token, f.payment); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM shop_orders WHERE id = $1`, shopOrderID)
	})
	return shopOrderID
}

func TestEngine_FullTicketRefundUsesTicketAmount(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	shopOrderID := addShopPart(t, f)
	engine := f.engine(&fakeModule{partial: true}, true)
	res, err := engine.CreateBatch(context.Background(), f.batch("ticket-part-only", true,
		refunds.Item{TicketID: f.tickets[0]}, refunds.Item{TicketID: f.tickets[1]}))
	if err != nil || len(res.Refunds) != 2 {
		t.Fatalf("full ticket refund: %v, refunds=%d", err, len(res.Refunds))
	}
	var status string
	var refunded int64
	if err := f.pool.QueryRow(context.Background(), `SELECT status, refunded_minor FROM shop_orders WHERE id = $1`, shopOrderID).Scan(&status, &refunded); err != nil {
		t.Fatal(err)
	}
	if status != "paid" || refunded != 0 {
		t.Fatalf("shop order after ticket refund = %s/%d; want paid/0", status, refunded)
	}
}

func TestEngine_ShopRefundDoesNotHoldTicketsForReview(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	shopOrderID := addShopPart(t, f)
	var refundID uuid.UUID
	err := f.pool.QueryRow(context.Background(), `INSERT INTO refunds
		(payment_intent_id, org_id, shop_order_id, amount, currency, reason, requested_by, state,
		 approved_at, settlement, provider, origin, cancel_ticket)
		VALUES ($1, $2, $3, 500, 'EUR', 'shop refund', 'integration', 'provider_pending', now(),
		 'provider', 'pay03fake', 'arena', false) RETURNING id`, f.payment, f.org, shopOrderID).Scan(&refundID)
	if err != nil {
		t.Fatal(err)
	}
	engine := f.engine(&fakeModule{partial: true}, true)
	got, err := engine.Drive(context.Background(), refundID)
	if err != nil || got.State != refunds.StateSucceeded {
		t.Fatalf("drive shop refund = %s, %v; want succeeded", got.State, err)
	}
	var held int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND review_hold`, f.cs).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Fatalf("review-held tickets = %d; want 0", held)
	}
}
