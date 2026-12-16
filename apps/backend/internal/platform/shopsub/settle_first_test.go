package shopsub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestLinkSuccessApplies(t *testing.T) {
	credited := uuid.New()
	sub := gen.ShopSubscriptionRow{LifecycleNo: 2, Status: StatusPendingPayment}
	charge := gen.ShopSubscriptionChargeRow{LifecycleNo: 2, State: ChargeLinkOpen}
	cycle := gen.ShopSubscriptionCycleRow{State: CycleLinkOpen}
	if !LinkSuccessApplies(charge, cycle, sub) {
		t.Fatal("a live link of the current lifecycle must pay its cycle")
	}
	for name, c := range map[string]struct {
		charge gen.ShopSubscriptionChargeRow
		cycle  gen.ShopSubscriptionCycleRow
		sub    gen.ShopSubscriptionRow
	}{
		"closed link":       {gen.ShopSubscriptionChargeRow{LifecycleNo: 2, State: ChargeLinkClosed}, cycle, sub},
		"older lifecycle":   {gen.ShopSubscriptionChargeRow{LifecycleNo: 1, State: ChargeLinkOpen}, cycle, sub},
		"cancelled":         {charge, cycle, gen.ShopSubscriptionRow{LifecycleNo: 2, Status: StatusCancelled}},
		"paused":            {charge, cycle, gen.ShopSubscriptionRow{LifecycleNo: 2, Status: StatusPaused}},
		"late in review":    {gen.ShopSubscriptionChargeRow{LifecycleNo: 2, State: ChargeLateSuccess}, gen.ShopSubscriptionCycleRow{State: CycleReview}, sub},
		"cycle unpaid":      {charge, gen.ShopSubscriptionCycleRow{State: CycleUnpaid}, sub},
		"cycle credited":    {charge, gen.ShopSubscriptionCycleRow{State: CycleLinkOpen, CreditedChargeID: &credited}, sub},
		"token attempt row": {gen.ShopSubscriptionChargeRow{LifecycleNo: 2, State: ChargeDispatched}, cycle, sub},
	} {
		if LinkSuccessApplies(c.charge, c.cycle, c.sub) {
			t.Errorf("%s: a late payment was applied to the subscription", name)
		}
	}
	// The cycle waits in review after this live attempt's payment was parked
	// in manual_review: its confirmation still pays the cycle.
	if !LinkSuccessApplies(charge, gen.ShopSubscriptionCycleRow{State: CycleReview}, sub) {
		t.Fatal("a parked payment confirmed later must pay its cycle")
	}
	for _, st := range []string{ChargeLinkCreating, ChargeLinkOpen, ChargeLinkRevoking} {
		if !liveLinkState(st) {
			t.Errorf("%s must be a live link", st)
		}
	}
}

func TestTokenProviderSupported(t *testing.T) {
	if !TokenProviderSupported("allpay") || !TokenProviderSupported(" AllPay ") {
		t.Fatal("AllPay saves cards and must carry subscriptions")
	}
	for _, p := range []string{"stripe", "flitt", "payplus", "mock", ""} {
		if TokenProviderSupported(p) {
			t.Errorf("%q must not carry subscriptions in v1", p)
		}
	}
}

// A service without its wiring refuses to take money instead of guessing.
func TestService_UnwiredRefuses(t *testing.T) {
	s := NewService(Options{})
	if _, err := s.StartCyclePayLink(context.Background(), PayLinkRequest{OrgID: uuid.New()}); !errors.Is(err, ErrPaymentPageUnavailable) {
		t.Fatalf("StartCyclePayLink: %v", err)
	}
	if _, err := s.Subscribe(context.Background(), SubscribeInput{}); !errors.Is(err, ErrPaymentPageUnavailable) {
		t.Fatalf("Subscribe: %v", err)
	}
}

func TestApplyLinkPayment_CheckoutPaymentIsNotOurs(t *testing.T) {
	cs := uuid.New()
	handled, err := ApplyLinkPaymentTx(context.Background(), nil, nil, gen.PaymentIntentRow{CheckoutSessionID: &cs, State: "succeeded"}, nil, nil)
	if handled || err != nil {
		t.Fatalf("a ticket checkout payment was taken: %v %v", handled, err)
	}
}

func TestBlockedError_CarriesTheReason(t *testing.T) {
	err := blockedError(&blockOutcome{Reason: BlockOutOfStock, Code: "x"})
	e, ok := AsError(err)
	if !ok || e.Code != ErrCycleBlocked.Code || e.Details["reason"] != BlockOutOfStock || e.Details["code"] != "x" {
		t.Fatalf("%+v", e)
	}
	if ErrCycleBlocked.Details != nil {
		t.Fatal("blockedError changed the shared refusal")
	}
}

func TestLinkExpired(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	hold := now.Add(LinkHoldExtra + time.Minute)
	if linkExpired(gen.ShopOrderRow{Status: "pending_payment", ExpiresAt: &hold}, now) {
		t.Fatal("a page with a minute left is live")
	}
	gone := now.Add(LinkHoldExtra)
	if !linkExpired(gen.ShopOrderRow{Status: "pending_payment", ExpiresAt: &gone}, now) {
		t.Fatal("a page whose time is over is live")
	}
	if !linkExpired(gen.ShopOrderRow{Status: "expired", ExpiresAt: &hold}, now) {
		t.Fatal("an order that left pending_payment has a live page")
	}
}
