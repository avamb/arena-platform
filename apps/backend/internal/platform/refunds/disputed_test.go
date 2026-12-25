package refunds

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// The dispute rule (disputed.go): an open dispute refuses every refund, a lost
// one counts as money already returned, nothing else blocks.
func TestDisputeRefusal(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name                     string
		hold                     DisputeHold
		live, extra, pay         int64
		wantReason               string
		wantRemaining, wantNoErr bool
		remaining                int64
	}{
		{name: "no dispute", hold: DisputeHold{}, extra: 5000, pay: 5000, wantNoErr: true},
		{name: "open", hold: DisputeHold{Open: true}, extra: 1, pay: 5000, wantReason: DisputeReasonOpen},
		{name: "lost half, the rest fits", hold: DisputeHold{Lost: 2500}, extra: 2500, pay: 5000, wantNoErr: true},
		{name: "lost half, more refused", hold: DisputeHold{Lost: 2500}, live: 2500, extra: 1, pay: 5000,
			wantReason: DisputeReasonLost, wantRemaining: true, remaining: 0},
		{name: "lost half, too much", hold: DisputeHold{Lost: 2500}, extra: 3000, pay: 5000,
			wantReason: DisputeReasonLost, wantRemaining: true, remaining: 2500},
		{name: "open and lost: open wins", hold: DisputeHold{Open: true, Lost: 5000}, extra: 1, pay: 5000, wantReason: DisputeReasonOpen},
	} {
		ref := DisputeRefusal(c.hold, c.live, c.extra, c.pay)
		if c.wantNoErr {
			if ref != nil {
				t.Errorf("%s: %v; want no refusal", c.name, ref)
			}
			continue
		}
		if ref == nil || ref.Status != http.StatusConflict || ref.Code != CodePaymentDisputed || ref.Details["reason"] != c.wantReason {
			t.Errorf("%s: %+v; want 409 %s %s", c.name, ref, CodePaymentDisputed, c.wantReason)
			continue
		}
		if c.wantRemaining && ref.Details["remaining"] != c.remaining {
			t.Errorf("%s: remaining %v; want %d", c.name, ref.Details["remaining"], c.remaining)
		}
		if got, ok := AsDisputeRefusal(fmt.Errorf("wrapped: %w", ref)); !ok || got != ref {
			t.Errorf("%s: AsDisputeRefusal did not find the refusal", c.name)
		}
	}
	if _, ok := AsDisputeRefusal(errors.New("other")); ok {
		t.Error("AsDisputeRefusal took another error")
	}
}
