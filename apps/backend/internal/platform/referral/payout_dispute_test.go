package referral

import (
	"errors"
	"net/http"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// A dispute of the referrer's payment: an open one is waited out, a lost one
// ends the reward not_possible.
func TestDisputeOutcome(t *testing.T) {
	t.Parallel()
	open := refunds.DisputeRefusal(refunds.DisputeHold{Open: true}, 0, 100, 5000)
	if oc := disputeOutcome(open); oc == nil || !oc.waitDispute || oc.retry || oc.reason != reasonPaymentDisputed {
		t.Fatalf("open: %+v; want a wait, %s", oc, reasonPaymentDisputed)
	}
	lost := refunds.DisputeRefusal(refunds.DisputeHold{Lost: 5000}, 0, 100, 5000)
	if oc := disputeOutcome(lost); oc == nil || oc.retry || oc.state != StateNotPossible || oc.reason != reasonPaymentDisputedLost {
		t.Fatalf("lost: %+v; want %s %s", oc, StateNotPossible, reasonPaymentDisputedLost)
	}
	if oc := disputeOutcome(&refunds.Error{Status: http.StatusConflict, Code: refunds.CodeInProgress}); oc != nil {
		t.Fatalf("another refusal: %+v; want nil", oc)
	}
	if oc := disputeOutcome(errors.New("db down")); oc != nil {
		t.Fatalf("a plain error: %+v; want nil", oc)
	}
}

// A cashback the claim parked in manual_review because a dispute opened after
// its approval is NOT a final refusal: the reward takes the parked reason
// manual_review, which the referral sweep re-reads until an operator closes
// the refund (sweep.go), never refund_not_sent or a provider code.
func TestCashbackParkedByADisputeIsNotFinal(t *testing.T) {
	t.Parallel()
	state, reason, code, amount := resultOf([]refundView{{State: refunds.StateManualReview, FailureCode: refunds.FailurePaymentDisputed, Amount: 500}})
	if state != StateNotPossible || reason != reasonManualReview || code != refunds.FailurePaymentDisputed || amount != 0 {
		t.Fatalf("parked cashback = %s %s %s %d; want the parked not_possible/manual_review with code payment_disputed", state, reason, code, amount)
	}
}
