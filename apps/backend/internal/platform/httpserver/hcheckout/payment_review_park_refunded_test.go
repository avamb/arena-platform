package hcheckout

import (
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// A payment AllPay reported paid and already refunded before arena confirmed
// it (spec 73 §4.4) stays parked: a redelivered "paid" never moves it.
func TestParkedUntilOperator_RefundedBeforeConfirm(t *testing.T) {
	code := shopsub.FailureRefundedBeforeConfirm
	if !parkedUntilOperator(gen.PaymentIntentRow{State: "manual_review", FailureCode: &code}) {
		t.Fatal("a payment refunded before it was confirmed is not parked")
	}
	if parkedUntilOperator(gen.PaymentIntentRow{State: "created", FailureCode: &code}) {
		t.Fatal("only a manual_review intent is parked")
	}
	other := "paid_amount_mismatch"
	if parkedUntilOperator(gen.PaymentIntentRow{State: "manual_review", FailureCode: &other}) {
		t.Fatal("an amount mismatch must still be settled by the provider's next event")
	}
}
