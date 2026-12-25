//go:build integration

package refunds_test

// Shared cart (spec 71 §8.1): a payment carries tickets AND shop goods
// (payment_intents.shop_amount). A shop refund (refunds.shop_order_id set)
// spends the shop part only: it never reduces the tickets' budget, never
// makes a ticket refund look "full" and never cancels a ticket. Checks that
// talk to the provider (a whole-only provider, the dashboard budget) use the
// whole payment.

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// addShopPartOf makes the fixture's payment total+shop: tickets 5000 plus a
// paid shop order of shop.
func addShopPartOf(t *testing.T, f *fixture, shop int64) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	shopOrderID := uuid.New()
	token := strings.NewReplacer("-", "").Replace(uuid.NewString() + uuid.NewString())
	f.exec(t, `UPDATE payment_intents SET amount = 5000 + $2::bigint, shop_amount = $2 WHERE id = $1`, f.payment, shop)
	f.exec(t, `INSERT INTO shop_orders
		(id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, paid_at)
		VALUES ($1, $2, $3, 'paid', 'EUR', $4, $4, $5, now())`, shopOrderID, f.org, token, shop, f.payment)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(ctx, `DELETE FROM refunds WHERE shop_order_id = $1`, shopOrderID)
		_, _ = f.pool.Exec(ctx, `DELETE FROM shop_orders WHERE id = $1`, shopOrderID)
	})
	return shopOrderID
}

// shopRefund writes a refund of the shop order in state.
func shopRefund(t *testing.T, f *fixture, shopOrderID uuid.UUID, amount int64, state string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO refunds
		(payment_intent_id, org_id, shop_order_id, amount, currency, reason, requested_by, state,
		 approved_at, succeeded_at, settlement, provider, provider_refund_id, origin, cancel_ticket)
		VALUES ($1, $2, $3, $4, 'EUR', 'shop refund', 'integration', $5, now(),
		 CASE WHEN $5 = 'succeeded' THEN now() END, 'provider', 'pay03fake',
		 CASE WHEN $5 = 'succeeded' THEN 're_shop_' || gen_random_uuid()::text END, 'arena', false)
		RETURNING id`, f.payment, f.org, shopOrderID, amount, state).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Defect 1: a provider that refunds only the whole payment cannot refund the
// tickets alone when the payment also paid for shop goods.
func TestShopPart_WholeOnlyProviderRefusesTicketsOnlyBatch(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	addShopPartOf(t, f, 500)
	m := &fakeModule{partial: false}
	_, err := f.engine(m, true).CreateBatch(context.Background(), f.batch("shop-whole-only", true,
		refunds.Item{TicketID: f.tickets[0]}, refunds.Item{TicketID: f.tickets[1]}))
	if refusalCode(err) != refunds.CodePartialNotSupported {
		t.Fatalf("tickets-only batch on a whole-only provider = %v; want %s", err, refunds.CodePartialNotSupported)
	}
	if m.callCount() != 0 {
		t.Fatalf("provider called %d times; want 0", m.callCount())
	}
}

// Defect 2a: a shop refund does not shrink what is left for the tickets.
func TestShopPart_OptionsPaymentLeftIgnoresShopRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	shopOrderID := addShopPartOf(t, f, 500)
	shopRefund(t, f, shopOrderID, 500, "succeeded")
	opts, err := f.engine(&fakeModule{partial: true}, true).Options(context.Background(), f.org, f.order)
	if err != nil {
		t.Fatal(err)
	}
	if opts.PaymentLeft != 5000 {
		t.Fatalf("PaymentLeft = %d; want 5000 (the ticket part, untouched by the shop refund)", opts.PaymentLeft)
	}
}

func TestShopPart_BatchCannotSpendTheProductAllocation(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	addShopPartOf(t, f, 500)
	ctx := context.Background()
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement)
		VALUES ($1, $2, $3, 3000, 'EUR', 'partial payment refund', 'succeeded', 'provider')`, f.payment, f.org, f.order)
	m := &fakeModule{partial: true}
	engine := f.engine(m, true)
	amount := int64(2001) // The ticket allocation has 2000 left. The charge has 2500.
	_, err := engine.CreateBatch(ctx, f.batch("ticket-allocation", true,
		refunds.Item{TicketID: f.tickets[0], Amount: &amount}))
	if refusalCode(err) != refunds.CodeAmountExceeds {
		t.Fatalf("batch above the ticket allocation = %v; want %s", err, refunds.CodeAmountExceeds)
	}
	if m.callCount() != 0 {
		t.Fatalf("provider called %d times; want 0", m.callCount())
	}
}

func TestShopPart_ReviewHoldCountsOnlyTheUnattributedRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	shopOrderID := addShopPartOf(t, f, 500)
	ctx := context.Background()
	engine := f.engine(&fakeModule{partial: true}, true)
	id := shopRefund(t, f, shopOrderID, 500, "provider_pending")
	check := func(wantHeld int, wantAmount int64) {
		t.Helper()
		var held int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1 AND review_hold`, f.cs).Scan(&held); err != nil {
			t.Fatal(err)
		}
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		amount, _, err := refunds.UnattributedForTicket(ctx, tx, f.tickets[0])
		if err != nil {
			t.Fatal(err)
		}
		if held != wantHeld || amount != wantAmount {
			t.Fatalf("held tickets = %d, unattributed amount = %d; want %d/%d", held, amount, wantHeld, wantAmount)
		}
	}
	if got, err := engine.Drive(ctx, id); err != nil || got.State != refunds.StateSucceeded {
		t.Fatalf("drive product refund = %s, %v; want succeeded", got.State, err)
	}
	check(0, 0)

	var partialID uuid.UUID
	if err := f.pool.QueryRow(ctx, `INSERT INTO refunds
		(payment_intent_id, org_id, order_id, amount, currency, reason, state, approved_at, settlement, provider)
		VALUES ($1, $2, $3, 1000, 'EUR', 'partial payment refund', 'provider_pending', now(), 'provider', 'pay03fake')
		RETURNING id`, f.payment, f.org, f.order).Scan(&partialID); err != nil {
		t.Fatal(err)
	}
	if got, err := engine.Drive(ctx, partialID); err != nil || got.State != refunds.StateSucceeded {
		t.Fatalf("drive partial ticket refund = %s, %v; want succeeded", got.State, err)
	}
	check(len(f.tickets), 1000)
}

// Defect 2b: a dashboard refund of the tickets' money after a shop refund is
// within the payment's budget and is not capped.
func TestShopPart_DashboardRefundNotCappedByShopRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	f.cleanProviderEvents(t)
	shopOrderID := addShopPartOf(t, f, 500)
	shopRefund(t, f, shopOrderID, 500, "succeeded")
	m := &fakeModule{lookup: payments.RefundResult{Status: payments.RefundSucceeded, AmountMinor: 5000, Currency: "eur"}}
	ev := payments.NormalizedEvent{ProviderRefundID: "re_shopdash_" + uuid.NewString()[:8],
		ProviderChargeRef: f.paymentRef(t), RefundStatus: payments.RefundSucceeded}
	res, err := f.engine(m, true).RecordDashboardRefund(context.Background(), f.org, "pay03fake", ev, nil)
	if err != nil || !res.Created {
		t.Fatalf("dashboard refund = %+v %v; want recorded", res, err)
	}
	if res.Capped || res.Refund.Amount != 5000 {
		t.Fatalf("capped=%v amount=%d; want not capped, 5000", res.Capped, res.Refund.Amount)
	}
	if !res.Full {
		t.Fatal("Full = false; the dashboard refund covers the whole ticket part")
	}
}

// Defect 2c: a shop refund does not count towards a full ticket refund.
func TestShopPart_DashboardPartialStaysPartialAfterShopRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	f.cleanProviderEvents(t)
	shopOrderID := addShopPartOf(t, f, 500)
	shopRefund(t, f, shopOrderID, 500, "succeeded")
	m := &fakeModule{lookup: payments.RefundResult{Status: payments.RefundSucceeded, AmountMinor: 4500, Currency: "eur"}}
	ev := payments.NormalizedEvent{ProviderRefundID: "re_shopdash_" + uuid.NewString()[:8],
		ProviderChargeRef: f.paymentRef(t), RefundStatus: payments.RefundSucceeded}
	res, err := f.engine(m, true).RecordDashboardRefund(context.Background(), f.org, "pay03fake", ev, nil)
	if err != nil || !res.Created {
		t.Fatalf("dashboard refund = %+v %v; want recorded", res, err)
	}
	if res.Full {
		t.Fatal("Full = true; 4500 of 5000 ticket money is not a full ticket refund")
	}
}

// Defect 4: a shop refund as big as the ticket part cancels no ticket.
func TestShopPart_ShopRefundNeverCancelsTickets(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	shopOrderID := addShopPartOf(t, f, 5000)
	id := shopRefund(t, f, shopOrderID, 5000, "provider_pending")
	got, err := f.engine(&fakeModule{partial: true}, true).Drive(context.Background(), id)
	if err != nil || got.State != refunds.StateSucceeded {
		t.Fatalf("drive shop refund = %s, %v; want succeeded", got.State, err)
	}
	for _, tk := range f.tickets {
		if status, refundID := f.ticketStatus(t, tk); status != "active" || refundID != nil {
			t.Fatalf("ticket %s = %s (refund %v); want active and unlinked", tk, status, refundID)
		}
	}
}

// Review (a): a shop refund does not move the ticket order to
// partially_refunded nor write a refund event on it.
func TestShopPart_ShopRefundLeavesTicketOrderStatus(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	shopOrderID := addShopPartOf(t, f, 500)
	id := shopRefund(t, f, shopOrderID, 500, "provider_pending")
	got, err := f.engine(&fakeModule{partial: true}, true).Drive(context.Background(), id)
	if err != nil || got.State != refunds.StateSucceeded {
		t.Fatalf("drive shop refund = %s, %v; want succeeded", got.State, err)
	}
	var status string
	var events int
	if err := f.pool.QueryRow(context.Background(), `SELECT status,
		(SELECT count(*) FROM order_events WHERE order_id = $1 AND type IN ('ticket_refunded', 'refunded'))
		FROM orders WHERE id = $1`, f.order).Scan(&status, &events); err != nil {
		t.Fatal(err)
	}
	if status != "paid" || events != 0 {
		t.Fatalf("ticket order = %s with %d refund events; want paid, 0", status, events)
	}
}

// Review (b): a dashboard refund of the whole payment (tickets + goods) is
// recorded at the whole amount, not capped to the ticket part. Nothing of the
// payment is left, so the tickets go; the goods, which no refund names, are
// for an operator.
func TestShopPart_DashboardRefundOfWholePaymentNotCapped(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	f.cleanProviderEvents(t)
	addShopPartOf(t, f, 1000)
	m := &fakeModule{lookup: payments.RefundResult{Status: payments.RefundSucceeded, AmountMinor: 6000, Currency: "eur"}}
	ev := payments.NormalizedEvent{ProviderRefundID: "re_shopdash_" + uuid.NewString()[:8],
		ProviderChargeRef: f.paymentRef(t), RefundStatus: payments.RefundSucceeded}
	res, err := f.engine(m, true).RecordDashboardRefund(context.Background(), f.org, "pay03fake", ev, nil)
	if err != nil || !res.Created {
		t.Fatalf("dashboard refund = %+v %v; want recorded", res, err)
	}
	if res.Capped || res.Refund.Amount != 6000 || !res.Full || res.Refund.ShopOrderID != nil ||
		res.Refund.FailureCode == nil || *res.Refund.FailureCode != "dashboard_goods_returned" {
		t.Fatalf("dashboard refund = %+v; want 6000 recorded in full, the goods for operator review", res)
	}
}
