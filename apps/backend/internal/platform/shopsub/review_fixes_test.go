package shopsub

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestMarkNotSentRefusal(t *testing.T) {
	now := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)
	old := now.Add(-DefaultUnknownSettle - time.Minute)
	fresh := now.Add(-time.Minute)
	cases := []struct {
		name string
		c    gen.ShopSubscriptionChargeRow
		want string
	}{
		{"unknown long ago", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeUnknown, DispatchedAt: &old}, ""},
		{"dispatched long ago", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeDispatched, DispatchedAt: &old}, ""},
		{"too early", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeUnknown, DispatchedAt: &fresh}, "too_early"},
		{"never dispatched", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeUnknown}, "charge_not_dispatched"},
		{"prepared", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargePrepared, DispatchedAt: &old}, "charge_not_waiting"},
		{"succeeded", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeSucceeded, DispatchedAt: &old}, "charge_not_waiting"},
		{"refunded before confirm", gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeRefundedBeforeConfirm, DispatchedAt: &old}, "charge_not_waiting"},
		{"link", gen.ShopSubscriptionChargeRow{Kind: ChargeLink, State: ChargeLinkOpen, DispatchedAt: &old}, "not_a_card_charge"},
	}
	for _, c := range cases {
		if got := MarkNotSentRefusal(c.c, now, DefaultUnknownSettle); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMarkChargeNotSent_RefusesWithoutReasonOrWiring(t *testing.T) {
	var s *Service
	err := s.MarkChargeNotSent(context.Background(), MarkChargeNotSentRequest{OrgID: uuid.New(), ChargeID: uuid.New(), Reason: "  "})
	if e, ok := AsError(err); !ok || e.Code != ErrNotSentReasonRequired.Code {
		t.Fatalf("empty reason: got %v", err)
	}
	err = s.MarkChargeNotSent(context.Background(), MarkChargeNotSentRequest{OrgID: uuid.New(), ChargeID: uuid.New(), Reason: "provider confirmed by phone"})
	if e, ok := AsError(err); !ok || e.Code != ErrRefundUnavailable.Code {
		t.Fatalf("unwired: got %v", err)
	}
}

func TestHasDueOpenCycle(t *testing.T) {
	now := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	cyc := func(state string, at time.Time) gen.ShopSubscriptionCycleRow {
		return gen.ShopSubscriptionCycleRow{State: state, ChargeAt: at}
	}
	if HasDueOpenCycle(nil, now) {
		t.Fatal("no cycles: nothing due")
	}
	if HasDueOpenCycle([]gen.ShopSubscriptionCycleRow{cyc(CyclePaid, past), cyc(CycleScheduled, future)}, now) {
		t.Fatal("paid past + scheduled future: nothing due")
	}
	for _, st := range []string{CycleScheduled, CycleCharging, CycleDunning, CycleBlocked, CycleLinkOpen, CycleReview} {
		if !HasDueOpenCycle([]gen.ShopSubscriptionCycleRow{cyc(CyclePaid, past), cyc(st, past)}, now) {
			t.Errorf("%s in the past must count as a due open cycle", st)
		}
	}
	for _, st := range []string{CycleSkipped, CycleUnpaid, CycleCancelled} {
		if HasDueOpenCycle([]gen.ShopSubscriptionCycleRow{cyc(st, past)}, now) {
			t.Errorf("%s is closed and must not block a new cycle", st)
		}
	}
}

func TestNotSentBlock(t *testing.T) {
	wrap := func(cause error) error { return fmt.Errorf("%w: %w", payments.ErrTokenChargeNotSent, cause) }
	cases := []struct {
		err   error
		block string
	}{
		{wrap(errCardUnreadable), BlockNoCard},
		{wrap(payments.ErrTokenChargeCardUnusable), BlockNoCard},
		{wrap(errNoCharger), BlockMerchantConfig},
		{wrap(payments.ErrTokenChargeMerchantConfig), BlockMerchantConfig},
		{wrap(errors.New("allpay: the context ended before the call")), ""},
		{payments.ErrTokenChargeNotSent, ""},
	}
	for _, c := range cases {
		if got, why := NotSentBlock(c.err); got != c.block || why == "" {
			t.Errorf("%v: got %q (%q), want %q", c.err, got, why, c.block)
		}
	}
}

func TestCreditReadBackRefusal(t *testing.T) {
	cases := []struct {
		name string
		st   payments.TokenPaymentStatus
		err  error
		want *Error
	}{
		{"paid", payments.TokenPaymentStatus{Status: 1}, nil, nil},
		{"refunded 3", payments.TokenPaymentStatus{Status: 3}, nil, ErrCreditRefundedAtProvider},
		{"refunded 4", payments.TokenPaymentStatus{Status: 4}, nil, ErrCreditRefundedAtProvider},
		{"read-back failed", payments.TokenPaymentStatus{}, errors.New("bad gateway"), ErrCreditReadBackFailed},
		{"no such order", payments.TokenPaymentStatus{}, payments.ErrPaymentOrderNotFound, ErrCreditNotPaidAtProvider},
		{"declined", payments.TokenPaymentStatus{Status: 0, DeclineCode: "x"}, nil, ErrCreditNotPaidAtProvider},
		{"reservation", payments.TokenPaymentStatus{Status: 1, Reservation: true}, nil, ErrCreditNotPaidAtProvider},
	}
	for _, c := range cases {
		if got := CreditReadBackRefusal(c.st, c.err); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAcknowledgeRefundedCharge_RefusesWithoutReasonOrWiring(t *testing.T) {
	var s *Service
	err := s.AcknowledgeRefundedCharge(context.Background(), AcknowledgeRefundedRequest{OrgID: uuid.New(), ChargeID: uuid.New()})
	if e, ok := AsError(err); !ok || e.Code != ErrAckReasonRequired.Code {
		t.Fatalf("empty reason: got %v", err)
	}
	err = s.AcknowledgeRefundedCharge(context.Background(), AcknowledgeRefundedRequest{OrgID: uuid.New(), ChargeID: uuid.New(), Reason: "seen"})
	if e, ok := AsError(err); !ok || e.Code != ErrRefundUnavailable.Code {
		t.Fatalf("unwired: got %v", err)
	}
}
