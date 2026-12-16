package shopsub

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

func tokenFail(no int16, finished time.Time, retryable, invalid bool) gen.ShopSubscriptionChargeRow {
	r := retryable
	f := finished
	code := "20004"
	if retryable {
		code = "20001"
	}
	return gen.ShopSubscriptionChargeRow{AttemptNo: no, Kind: ChargeToken, State: ChargeDeclined, Retryable: &r,
		DeclineCode: &code, CardInvalid: invalid, FinishedAt: &f, CreatedAt: finished}
}

func linkClosed(no int16, finished time.Time) gen.ShopSubscriptionChargeRow {
	f := finished
	return gen.ShopSubscriptionChargeRow{AttemptNo: no, Kind: ChargeLink, State: ChargeLinkClosed, FinishedAt: &f, CreatedAt: finished}
}

// TestDunningDecision is the retry table of spec 73 §6.1 with the default
// retry days {2,4}.
func TestDunningDecision(t *testing.T) {
	now := time.Date(2027, 3, 10, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	days := []int16{2, 4}
	base := DunningFacts{CycleState: CycleDunning, ChargeAt: now.Add(-day), PaymentMode: PaymentToken,
		RetryDays: days, CardLeft: true, Now: now}
	with := func(mod func(f *DunningFacts)) DunningFacts {
		f := base
		mod(&f)
		return f
	}
	cases := []struct {
		name string
		f    DunningFacts
		kind string
		at   time.Time
	}{
		{"technical refusal waits for the first retry day",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-day), true, false)}
			}),
			DunningRetry, now.Add(day)},
		{"technical refusal retried once the day came",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-3*day), true, false)}
			}),
			DunningRetry, now},
		{"second retry on day four",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-3*day), true, false), tokenFail(2, now.Add(-day), true, false)}
			}),
			DunningRetry, now.Add(day)},
		{"retries exhausted send the link",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-5*day), true, false),
					tokenFail(2, now.Add(-3*day), true, false), tokenFail(3, now.Add(-day), true, false)}
			}),
			DunningLink, time.Time{}},
		{"another card wanted sends the link at once",
			with(func(f *DunningFacts) { f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now, false, false)} }),
			DunningLink, time.Time{}},
		{"no card left sends the link",
			with(func(f *DunningFacts) {
				f.CardLeft = false
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now, false, true)}
			}),
			DunningLink, time.Time{}},
		{"a dead new card falls back to the old one at once",
			with(func(f *DunningFacts) {
				f.FallbackToActive = true
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now, false, true)}
			}),
			DunningRetry, now},
		{"link closed with retries left goes back to the card",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-6*day), true, false), linkClosed(2, now.Add(-time.Hour))}
			}),
			DunningRetry, now.Add(11 * time.Hour)},
		{"link closed after 'another card' never charges the card again",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-6*day), false, false), linkClosed(2, now.Add(-time.Hour))}
			}),
			DunningUnpaid, time.Time{}},
		{"a retry flag without an allowed code is not a retry",
			with(func(f *DunningFacts) {
				r, code := true, "20004"
				fail := tokenFail(1, now.Add(-3*day), true, false)
				fail.Retryable, fail.DeclineCode = &r, &code
				f.Attempts = []gen.ShopSubscriptionChargeRow{fail}
			}),
			DunningLink, time.Time{}},
		{"link closed and nothing left is unpaid",
			with(func(f *DunningFacts) {
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now.Add(-9*day), true, false), tokenFail(2, now.Add(-7*day), true, false),
					tokenFail(3, now.Add(-5*day), true, false), linkClosed(4, now)}
			}),
			DunningUnpaid, time.Time{}},
		{"link mode gets one link",
			with(func(f *DunningFacts) { f.PaymentMode = PaymentLink; f.CycleState = CycleScheduled }),
			DunningLink, time.Time{}},
		{"link mode after its link is unpaid",
			with(func(f *DunningFacts) {
				f.PaymentMode = PaymentLink
				f.Attempts = []gen.ShopSubscriptionChargeRow{linkClosed(1, now)}
			}),
			DunningUnpaid, time.Time{}},
		{"a blocked month without a card gets a link",
			with(func(f *DunningFacts) { f.CycleState = CycleBlocked; f.CardLeft = false }),
			DunningLink, time.Time{}},
		{"a month never waits for ever",
			with(func(f *DunningFacts) {
				f.ChargeAt = now.Add(-DunningMaxAge)
				f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, now, true, false)}
			}),
			DunningUnpaid, time.Time{}},
	}
	for _, c := range cases {
		got := DunningDecision(c.f)
		if got.Kind != c.kind || (!c.at.IsZero() && !got.At.Equal(c.at)) {
			t.Errorf("%s: got %+v, want %s at %v", c.name, got, c.kind, c.at)
		}
	}
}

// TestDunningDecision_NineDaysToPause: with the defaults, the first refusal
// to the pause takes at most 9 days (0, 2, 4, then a 5-day link).
func TestDunningDecision_NineDaysToPause(t *testing.T) {
	start := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	f := DunningFacts{CycleState: CycleDunning, ChargeAt: start, PaymentMode: PaymentToken, RetryDays: []int16{2, 4}, CardLeft: true}
	f.Attempts = []gen.ShopSubscriptionChargeRow{tokenFail(1, start, true, false)}
	f.Now = start
	s := DunningDecision(f)
	f.Attempts = append(f.Attempts, tokenFail(2, s.At, true, false))
	f.Now = s.At
	s = DunningDecision(f)
	f.Attempts = append(f.Attempts, tokenFail(3, s.At, true, false))
	f.Now = s.At
	if s = DunningDecision(f); s.Kind != DunningLink {
		t.Fatalf("after three refusals: %+v", s)
	}
	f.Attempts = append(f.Attempts, linkClosed(4, f.Now.Add(5*24*time.Hour)))
	f.Now = f.Now.Add(5 * 24 * time.Hour)
	if s = DunningDecision(f); s.Kind != DunningUnpaid {
		t.Fatalf("after the link: %+v", s)
	}
	if f.Now.Sub(start) > 9*24*time.Hour {
		t.Fatalf("the pause came %v after the first refusal", f.Now.Sub(start))
	}
}

// TestDunningDecision_UnsentWaits: an attempt arena itself did not send only
// delays the next one.
func TestDunningDecision_UnsentWaits(t *testing.T) {
	now := time.Date(2027, 3, 10, 10, 0, 0, 0, time.UTC)
	unsentAt := now.Add(-5 * time.Minute)
	f := DunningFacts{CycleState: CycleDunning, ChargeAt: now.Add(-48 * time.Hour), PaymentMode: PaymentToken,
		RetryDays: []int16{2, 4}, CardLeft: true, Now: now,
		Attempts: []gen.ShopSubscriptionChargeRow{
			tokenFail(1, now.Add(-72*time.Hour), true, false),
			{AttemptNo: 2, Kind: ChargeToken, State: ChargeCancelledUnsent, FinishedAt: &unsentAt},
		}}
	s := DunningDecision(f)
	if s.Kind != DunningRetry || !s.At.Equal(unsentAt.Add(UnsentRetryDelay)) {
		t.Fatalf("got %+v", s)
	}
}

func TestBlockedDecision(t *testing.T) {
	now := time.Date(2027, 3, 10, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		reason            string
		chargeAt, updated time.Time
		want              string
	}{
		{BlockOutOfStock, now.Add(-time.Hour), now.Add(-2 * time.Hour), BlockedRetry},
		{BlockOutOfStock, now.Add(-time.Hour), now.Add(-time.Minute), BlockedWait},
		{BlockOutOfStock, now.Add(-BlockedMaxAge), now, BlockedUnpaid},
		{BlockMerchantConfig, now.Add(-time.Hour), now.Add(-2 * time.Hour), BlockedWait},
		{BlockMerchantConfig, now.Add(-BlockedMaxAge - time.Hour), now, BlockedUnpaid},
	}
	for _, c := range cases {
		if got := BlockedDecision(c.reason, c.chargeAt, c.updated, now); got != c.want {
			t.Errorf("%s charge %v updated %v: %s, want %s", c.reason, c.chargeAt, c.updated, got, c.want)
		}
	}
}

func TestCardFitsConfig(t *testing.T) {
	cfg := uuid.New()
	test := gen.ShopSubscriptionCardRow{ProviderConfigID: cfg, TestMode: true}
	if why := CardFitsConfig(test, cfg, false); why != "" {
		t.Fatalf("a test card on a test configuration: %s", why)
	}
	if why := CardFitsConfig(test, cfg, true); why != CardInvalidTestOnLive {
		t.Fatalf("a test card on a live configuration: %q", why)
	}
	if why := CardFitsConfig(test, uuid.New(), false); why != CardInvalidOtherConfig {
		t.Fatalf("a card of another configuration: %q", why)
	}
	now := time.Date(2027, 3, 10, 10, 0, 0, 0, time.UTC)
	if CardUsable(gen.ShopSubscriptionCardRow{State: CardActive, CardExp: "0227"}, now) {
		t.Fatal("an expired card is usable")
	}
	if CardUsable(gen.ShopSubscriptionCardRow{State: CardInvalid, CardExp: "1239"}, now) {
		t.Fatal("an invalid card is usable")
	}
	if !CardUsable(gen.ShopSubscriptionCardRow{State: CardPending, CardExp: "1239"}, now) {
		t.Fatal("a pending card is not usable")
	}
}

func TestResumeRefusal(t *testing.T) {
	minAge := int16(18)
	plan := gen.ShopSubscriptionPlanRow{State: PlanActive, TermsVersion: 3, MinAge: &minAge}
	ok := ResumeRequest{Consent: Consent{At: time.Now(), TermsVersion: 3, TextSHA256: "abc"}, AgeConfirmedMin: 18}
	if err := ResumeRefusal(plan, ok); err != nil {
		t.Fatalf("a valid resume: %v", err)
	}
	old := ok
	old.Consent.TermsVersion = 2
	if err := ResumeRefusal(plan, old); code(err) != ErrResumeConsentRequired.Code {
		t.Fatalf("old terms: %v", err)
	}
	young := ok
	young.AgeConfirmedMin = 16
	if code(ResumeRefusal(plan, young)) != ErrResumeAgeRequired.Code {
		t.Fatal("an age under the plan's minimum was accepted")
	}
	closed := plan
	closed.State = "archived"
	if code(ResumeRefusal(closed, ok)) != ErrResumePlanClosed.Code {
		t.Fatal("an archived plan was resumed")
	}
}

func code(err error) string {
	if e, ok := AsError(err); ok {
		return e.Code
	}
	return ""
}

// TestShopSubscriptionAlert_NoBuyerData: the operator's alert names the
// subscription, never the buyer.
func TestShopSubscriptionAlert_NoBuyerData(t *testing.T) {
	for _, kind := range []string{opsalert.ShopSubLatePayment, opsalert.ShopSubRefundedBeforeConfirm,
		opsalert.ShopSubChargeUnknown, opsalert.ShopSubMerchantConfig} {
		text := opsalert.ShopSubscriptionAlert{Kind: kind, OrgID: "org-1", SubscriptionNumber: 7, CycleNo: 2,
			Ref: "buyer@example.com"}.Text()
		if strings.Contains(text, "buyer@example.com") || !strings.Contains(text, "#7") {
			t.Errorf("%s: %q", kind, text)
		}
	}
}
