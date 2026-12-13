//go:build integration

// external_budget_integration_test.go — a refund booked as returned outside
// arena (settlement 'external': it names the order and the ticket, never the
// payment) takes its share of the payment's budget on every engine path:
// a new refund operation, the refund options, the claim before a provider
// call, and the queue's retry verdict.
package refunds_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// spendHalfInsideHalfOutside books 2500 of the 5000 payment as a refund of
// the payment that names no ticket, and 2500 of ticket 0 as returned outside
// arena. Ticket 1 still has its whole price left, the payment has nothing.
func spendHalfInsideHalfOutside(t *testing.T, f *fixture) {
	t.Helper()
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state, settlement,
		provider, provider_attempts, provider_refund_id, provider_status, succeeded_at, settled_at)
		VALUES ($1, $2, $3, 2500, 'EUR', 'payment level', 'succeeded', 'provider',
		        'pay03fake', 1, 're_pl_'||gen_random_uuid(), 'succeeded', now(), now())`, f.payment, f.org, f.order)
	reason, by := "returned by the site", "gateway:1"
	if _, err := gen.New(f.pool).InsertExternalRefund(context.Background(), f.org, &f.order, f.tickets[0], 2500, "EUR", &reason, &by); err != nil {
		t.Fatalf("external refund: %v", err)
	}
}

func TestExternalBudget_CreateBatchCountsTheExternalRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	spendHalfInsideHalfOutside(t, f)
	m := &fakeModule{partial: true}
	_, err := f.engine(m, true).CreateBatch(context.Background(), f.batch("k-ext-budget", true, refunds.Item{TicketID: f.tickets[1]}))
	if code := refusalCode(err); code != refunds.CodeAmountExceeds {
		t.Fatalf("CreateBatch of ticket 1 with the payment spent: err %v; want %s", err, refunds.CodeAmountExceeds)
	}
	if m.callCount() != 0 {
		t.Fatalf("provider calls = %d; want 0", m.callCount())
	}
	if n := f.count(t, `SELECT count(*) FROM refunds WHERE org_id = $1 AND settlement = 'provider' AND state <> 'succeeded'`); n != 0 {
		t.Fatalf("new refund rows = %d; want 0", n)
	}
}

func TestExternalBudget_OptionsCountTheExternalRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	spendHalfInsideHalfOutside(t, f)
	opts, err := f.engine(&fakeModule{partial: true}, true).Options(context.Background(), f.org, f.order)
	if err != nil {
		t.Fatal(err)
	}
	if opts.PaymentLeft != 0 {
		t.Errorf("payment left = %d; want 0", opts.PaymentLeft)
	}
	for _, tk := range opts.Tickets {
		if tk.Refundable != 0 {
			t.Errorf("ticket %s refundable %d; want 0 (the payment is spent)", tk.TicketID, tk.Refundable)
		}
	}
}

// A refund created before the money was returned outside arena and never
// sent is parked at the claim, not sent.
func TestExternalBudget_ClaimParksARefundTheExternalMoneyCovers(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, order_id, ticket_id, amount, currency,
		reason, state, settlement, provider, approved_at)
		VALUES ($1, $2, $3, $4, 2500, 'EUR', 'queued', 'provider_pending', 'provider', 'pay03fake', now()) RETURNING id`,
		f.payment, f.org, f.order, f.tickets[1]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	spendHalfInsideHalfOutside(t, f)
	m := &fakeModule{partial: true}
	r, err := f.engine(m, true).Drive(context.Background(), id)
	if err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if m.callCount() != 0 {
		t.Fatalf("provider calls = %d; want 0 (the payment is spent)", m.callCount())
	}
	if r.State != refunds.StateManualReview || deref(r.FailureCode) != "budget_taken_by_another_refund" {
		t.Fatalf("refund = %s %q; want manual_review budget_taken_by_another_refund", r.State, deref(r.FailureCode))
	}
}

// The queue does not offer a retry the payment can no longer pay.
func TestExternalBudget_QueueRetryBlockedByTheExternalRefund(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, order_id, ticket_id, amount, currency,
		reason, state, settlement, provider, provider_attempts, failure_code, failed_at)
		VALUES ($1, $2, $3, $4, 2500, 'EUR', 'refused', 'failed', 'provider', 'pay03fake', 1, 'card_closed', now()) RETURNING id`,
		f.payment, f.org, f.order, f.tickets[1]).Scan(&id); err != nil {
		t.Fatal(err)
	}
	spendHalfInsideHalfOutside(t, f)
	page, err := f.engine(&fakeModule{partial: true}, true).List(context.Background(), f.org, refunds.ListFilter{State: refunds.StateFailed, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range page.Items {
		if it.ID == id {
			if !it.RetryBlocked {
				t.Fatal("the failed refund is offered for a retry although the payment is spent")
			}
			return
		}
	}
	t.Fatalf("the failed refund %s is not in the queue", id)
}

// TicketPriceLeftTx counts every refund of the ticket that still counts,
// whether it names the ticket (ticket_id) or is the ticket-cancel route's
// refund (cancelled_ticket_id).
func TestTicketPriceLeft_CountsBothTicketColumns(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	ctx := context.Background()
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, ticket_id, amount, currency, reason, state, settlement)
		VALUES ($1, $2, $3, $4, 700, 'EUR', 'named', 'requested', 'provider')`, f.payment, f.org, f.order, f.tickets[0])
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, amount, currency, reason, state, settlement, cancelled_ticket_id)
		VALUES ($1, $2, 600, 'EUR', 'cancel route', 'requested', 'provider', $3)`, f.payment, f.org, f.tickets[0])
	// Neither of these counts: a failed refund, and another ticket's refund.
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, ticket_id, amount, currency, reason, state, settlement, failed_at)
		VALUES ($1, $2, $3, $4, 900, 'EUR', 'failed', 'failed', 'provider', now())`, f.payment, f.org, f.order, f.tickets[0])
	f.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, ticket_id, amount, currency, reason, state, settlement)
		VALUES ($1, $2, $3, $4, 800, 'EUR', 'other', 'requested', 'provider')`, f.payment, f.org, f.order, f.tickets[1])
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	left, priced, err := refunds.TicketPriceLeftTx(ctx, tx, f.tickets[0])
	if err != nil {
		t.Fatal(err)
	}
	if !priced || left != 2500-700-600 {
		t.Fatalf("left = %d priced = %v; want %d (2500 less 700 named and 600 by the cancel route)", left, priced, 2500-700-600)
	}
}
