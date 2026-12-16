package shop

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// TestSubscriptionHoldQueryContract covers the query-level part of spec 73
// §5.4: the order of a subscription attempt that is not final holds its goods
// past expires_at, in the availability every surface reads, and the attempt
// states that keep it are exactly the not-final ones.
func TestSubscriptionHoldQueryContract(t *testing.T) {
	held := strings.ToLower(gen.ShopHeldSQL)
	if !strings.Contains(held, "o.origin = 'subscription'") || !strings.Contains(held, "shop_subscription_charges") {
		t.Fatal("ShopHeldSQL does not hold the goods of a live subscription attempt")
	}
	live := gen.ShopSubscriptionOrderAttemptLiveSQL
	for _, st := range []string{"'prepared'", "'dispatched'", "'unknown'", "'link_creating'", "'link_open'", "'link_revoking'"} {
		if !strings.Contains(live, st) {
			t.Errorf("a %s attempt must hold its goods", st)
		}
	}
	for _, st := range []string{"'succeeded'", "'declined'", "'not_sent'", "'cancelled_unsent'", "'link_closed'", "'late_success'", "'refunded_before_confirm'"} {
		if strings.Contains(live, st) {
			t.Errorf("a %s attempt must not hold its goods", st)
		}
	}
}

func TestReviewSubscriptionLateChargeIsItsOwnCause(t *testing.T) {
	if ReviewSubscriptionLateCharge == ReviewLatePaymentNoStock || ReviewSubscriptionLateCharge == ReviewPaymentUnconfirmed {
		t.Fatal("a late subscription payment must be told apart from the shop's own review causes")
	}
}
