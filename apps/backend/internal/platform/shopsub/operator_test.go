package shopsub

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

func TestLateRefundRetryable(t *testing.T) {
	pid := "re_1"
	for _, c := range []struct {
		row  gen.ShopLateRefundRow
		want bool
	}{
		{gen.ShopLateRefundRow{State: refunds.StateFailed}, true},
		{gen.ShopLateRefundRow{State: "rejected"}, true},
		{gen.ShopLateRefundRow{State: refunds.StateFailed, ProviderRefundID: &pid}, false},
		{gen.ShopLateRefundRow{State: "succeeded"}, false},
		{gen.ShopLateRefundRow{State: "approved"}, false},
		{gen.ShopLateRefundRow{State: "manual_review"}, false},
	} {
		if got := LateRefundRetryable(c.row); got != c.want {
			t.Errorf("%+v: got %v, want %v", c.row, got, c.want)
		}
	}
}

func TestRetryRefusal(t *testing.T) {
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	earlier := now.Add(-13 * time.Hour)
	justNow := now.Add(-2 * time.Hour)
	code := "20001"
	sub := gen.ShopSubscriptionRow{Status: StatusPastDue, PaymentMode: PaymentToken, LifecycleNo: 1}
	plan := gen.ShopSubscriptionPlanRow{RetryDays: []int16{2, 4}}
	dunning := gen.ShopSubscriptionCycleRow{State: CycleDunning}
	refused := gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeDeclined, DeclineCode: &code, LifecycleNo: 1, FinishedAt: &earlier}
	if why := RetryRefusal(sub, plan, dunning, []gen.ShopSubscriptionChargeRow{refused}, nil, now); why != "" {
		t.Fatalf("a retryable refusal may be retried: %s", why)
	}
	recent := now.Add(-time.Hour)
	dead := refused
	dead.CardInvalid = true
	live := gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeUnknown, LifecycleNo: 1}
	fresh := refused
	fresh.FinishedAt = &justNow
	cases := map[string]struct {
		sub      gen.ShopSubscriptionRow
		cycle    gen.ShopSubscriptionCycleRow
		attempts []gen.ShopSubscriptionChargeRow
		last     *time.Time
	}{
		"paused":          {gen.ShopSubscriptionRow{Status: StatusPaused, PaymentMode: PaymentToken}, dunning, []gen.ShopSubscriptionChargeRow{refused}, nil},
		"link mode":       {gen.ShopSubscriptionRow{Status: StatusActive, PaymentMode: PaymentLink}, dunning, []gen.ShopSubscriptionChargeRow{refused}, nil},
		"not dunning":     {sub, gen.ShopSubscriptionCycleRow{State: CycleScheduled}, []gen.ShopSubscriptionChargeRow{refused}, nil},
		"retried today":   {sub, dunning, []gen.ShopSubscriptionChargeRow{refused}, &recent},
		"dead card":       {sub, dunning, []gen.ShopSubscriptionChargeRow{dead}, nil},
		"under way":       {sub, dunning, []gen.ShopSubscriptionChargeRow{refused, live}, nil},
		"retries used up": {sub, dunning, []gen.ShopSubscriptionChargeRow{refused, refused, refused}, nil},
		"too soon":        {sub, dunning, []gen.ShopSubscriptionChargeRow{fresh}, nil},
	}
	for name, c := range cases {
		if RetryRefusal(c.sub, plan, c.cycle, c.attempts, c.last, now) == "" {
			t.Errorf("%s: retry allowed", name)
		}
	}
}

func TestDunningDecision_OperatorRetryBringsTheRetryForward(t *testing.T) {
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	failed := now.Add(-3 * time.Hour)
	code := "20001"
	refused := gen.ShopSubscriptionChargeRow{Kind: ChargeToken, State: ChargeDeclined, DeclineCode: &code, FinishedAt: &failed, CreatedAt: failed}
	f := DunningFacts{CycleState: CycleDunning, ChargeAt: failed, PaymentMode: PaymentToken, CardLeft: true,
		Attempts: []gen.ShopSubscriptionChargeRow{refused}, RetryDays: []int16{2, 4}, Now: now}
	if step := DunningDecision(f); step.Kind != DunningRetry || !step.At.After(now) {
		t.Fatalf("without an operator the retry waits for its day: %+v", step)
	}
	f.OperatorRetryAt = now.Add(-time.Minute)
	if step := DunningDecision(f); step.Kind != DunningRetry || !step.At.Equal(failed.Add(RetryMinGap)) {
		t.Fatalf("an operator retry still keeps RetryMinGap after the refusal: %+v", step)
	}
	f.Now = failed.Add(RetryMinGap + time.Hour)
	if step := DunningDecision(f); step.Kind != DunningRetry || !step.At.Equal(f.Now) {
		t.Fatalf("past the gap an operator retry is due now: %+v", step)
	}
	f.Now = now
	f.OperatorRetryAt = failed.Add(-time.Hour) // asked before the last refusal: spent
	if step := DunningDecision(f); !step.At.After(now) {
		t.Fatalf("an operator retry older than the last attempt is spent: %+v", step)
	}
}

func TestCreditMovesSubscription(t *testing.T) {
	credited, other := uuid.New(), uuid.New()
	charge := gen.ShopSubscriptionChargeRow{LifecycleNo: 2}
	sub := gen.ShopSubscriptionRow{Status: StatusPastDue, LifecycleNo: 2}
	quiet := []gen.ShopSubscriptionCycleRow{{ID: credited, State: CycleReview}, {ID: other, State: CycleScheduled}}
	if !CreditMovesSubscription(charge, sub, credited, quiet) {
		t.Fatal("a current-lifecycle credit with no other month being paid moves the subscription")
	}
	for st, want := range map[string]bool{StatusPendingPayment: true, StatusActive: true, StatusPastDue: true,
		StatusPaused: false, StatusCancelled: false, StatusEnded: false} {
		s := sub
		s.Status = st
		if got := CreditMovesSubscription(charge, s, credited, quiet); got != want {
			t.Errorf("%s: got %v, want %v", st, got, want)
		}
	}
	old := charge
	old.LifecycleNo = 1
	if CreditMovesSubscription(old, sub, credited, quiet) {
		t.Error("an attempt of an earlier lifecycle must not move the subscription")
	}
	for _, st := range []string{CycleDunning, CycleLinkOpen, CycleCharging} {
		busy := []gen.ShopSubscriptionCycleRow{{ID: credited, State: CycleReview}, {ID: other, State: st}}
		if CreditMovesSubscription(charge, sub, credited, busy) {
			t.Errorf("another month in %s: past_due must stay", st)
		}
	}
}

func TestCreditSchedule_NeverInThePastNoBurst(t *testing.T) {
	loc, _ := LoadLocation("Asia/Jerusalem")
	now := time.Date(2027, 6, 20, 12, 0, 0, 0, loc)
	floor := now.Add(CreditNextChargeLead)
	credited := uuid.New()
	may, jun := uuid.New(), uuid.New()
	cycles := []gen.ShopSubscriptionCycleRow{
		{ID: credited, State: CycleReview, ChargeAt: time.Date(2027, 4, 10, 10, 0, 0, 0, loc)},
		{ID: jun, State: CycleScheduled, ChargeAt: time.Date(2027, 6, 10, 10, 0, 0, 0, loc)},
		{ID: may, State: CycleScheduled, ChargeAt: time.Date(2027, 5, 10, 10, 0, 0, 0, loc)},
	}
	moved, next := CreditSchedule(cycles, credited, floor, 10, 10, loc)
	if len(moved) != 2 {
		t.Fatalf("moved %v, want both overdue months", moved)
	}
	if !moved[may].After(floor) || !moved[jun].After(moved[may]) {
		t.Fatalf("overdue months must start after the floor, oldest first: may %v jun %v", moved[may], moved[jun])
	}
	if gap := moved[jun].Sub(moved[may]); gap < 27*24*time.Hour {
		t.Fatalf("two overdue months a month apart, got %v", gap)
	}
	if next.Before(floor) || !next.Equal(moved[may]) {
		t.Fatalf("next %v, want the first moved month %v (not before %v)", next, moved[may], floor)
	}
	// Nothing open: the next anchor time after the floor.
	_, next = CreditSchedule(cycles[:1], credited, floor, 10, 10, loc)
	if !next.After(floor) || next.Day() != 10 {
		t.Fatalf("next without open months: %v", next)
	}
	// A month already ahead of the floor keeps its time.
	ahead := []gen.ShopSubscriptionCycleRow{{ID: credited, State: CycleReview},
		{ID: jun, State: CycleScheduled, ChargeAt: floor.Add(48 * time.Hour)}}
	moved, next = CreditSchedule(ahead, credited, floor, 10, 10, loc)
	if len(moved) != 0 || !next.Equal(ahead[1].ChargeAt) {
		t.Fatalf("a month ahead must stay: moved %v next %v", moved, next)
	}
}
