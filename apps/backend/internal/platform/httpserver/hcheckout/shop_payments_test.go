package hcheckout

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

type fakeShopPayments struct {
	fulfilled, failed, review int
	linkedIntent              uuid.UUID
	linkedOutcome             shop.LinkedTicketOutcome
	linkedErr                 error
}

func (f *fakeShopPayments) FulfillLinkedOrderTx(_ context.Context, _ pgx.Tx, id uuid.UUID, outcome shop.LinkedTicketOutcome, _ map[string]any) error {
	f.linkedIntent = id
	f.linkedOutcome = outcome
	return f.linkedErr
}

func (f *fakeShopPayments) FulfillPaidOrderTx(context.Context, pgx.Tx, uuid.UUID, map[string]any) (bool, error) {
	f.fulfilled++
	return true, nil
}

func TestApplyLinkedShopTx(t *testing.T) {
	ctx := context.Background()
	csID := uuid.New()
	pi := gen.PaymentIntentRow{ID: uuid.New(), CheckoutSessionID: &csID}
	for _, outcome := range []ticketOutcome{ticketsUnchanged, ticketsSecondPayment, ticketsFailed} {
		h := &Handler{} // These outcomes need no shop writes.
		if err := h.applyLinkedShopTx(ctx, nil, pi, outcome); err != nil {
			t.Errorf("outcome %d: %v", outcome, err)
		}
	}
	for _, outcome := range []ticketOutcome{ticketsLateRefundAll, ticketsLateNoProviderRefund} {
		h := &Handler{}
		if err := h.applyLinkedShopTx(ctx, nil, pi, outcome); !errors.Is(err, errLateLinkedNotImplemented) {
			t.Errorf("outcome %d: got %v, want %v", outcome, err, errLateLinkedNotImplemented)
		}
	}

	fake := &fakeShopPayments{linkedErr: errors.New("shop write failed")}
	h := &Handler{shopPayments: fake}
	if err := h.applyLinkedShopTx(ctx, nil, pi, ticketsCompleted); !errors.Is(err, fake.linkedErr) {
		t.Errorf("completed: got %v, want %v", err, fake.linkedErr)
	}
	if fake.linkedIntent != pi.ID || fake.linkedOutcome != shop.LinkedTicketsCompleted {
		t.Errorf("got intent %v and outcome %q", fake.linkedIntent, fake.linkedOutcome)
	}
}

func (f *fakeShopPayments) MarkPaymentFailedTx(context.Context, pgx.Tx, uuid.UUID) (bool, error) {
	f.failed++
	return true, nil
}

func (f *fakeShopPayments) MarkPaymentReviewTx(context.Context, pgx.Tx, uuid.UUID, map[string]any) (bool, error) {
	f.review++
	return true, nil
}

// SA-09: a payment parked in manual_review (amount mismatch, an untrusted
// payment status) is handed to the shop, so the order is parked with it
// instead of staying pending for the expiry sweep.
func TestApplyShopPayment_RoutesEveryStateToTheShop(t *testing.T) {
	for _, c := range []struct {
		state                  string
		fulfilled, failed, rev int
	}{
		{"succeeded", 1, 0, 0},
		{"failed", 0, 1, 0},
		{"manual_review", 0, 0, 1},
		{"processing", 0, 0, 0},
	} {
		fake := &fakeShopPayments{}
		h := &Handler{shopPayments: fake}
		handled, err := h.applyShopPayment(context.Background(), nil, uuid.New(), gen.PaymentIntentRow{State: c.state}, webhookPaymentIntentRequest{})
		if err != nil {
			t.Fatalf("%s: %v", c.state, err)
		}
		if want := c.fulfilled+c.failed+c.rev > 0; handled != want {
			t.Errorf("%s: handled = %v; want %v", c.state, handled, want)
		}
		if fake.fulfilled != c.fulfilled || fake.failed != c.failed || fake.review != c.rev {
			t.Errorf("%s: calls fulfilled=%d failed=%d review=%d; want %d/%d/%d", c.state,
				fake.fulfilled, fake.failed, fake.review, c.fulfilled, c.failed, c.rev)
		}
	}
}
