package shopsub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func TestTokenSuccessDecision(t *testing.T) {
	dispatched := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	before, after := dispatched.Add(-time.Hour), dispatched.Add(time.Hour)
	credited := uuid.New()
	charging := gen.ShopSubscriptionCycleRow{State: CycleCharging}
	open := gen.ShopSubscriptionChargeRow{LifecycleNo: 3, State: ChargeDispatched, DispatchedAt: &dispatched}
	active := gen.ShopSubscriptionRow{LifecycleNo: 3, Status: StatusActive}
	for name, c := range map[string]struct {
		charge gen.ShopSubscriptionChargeRow
		cycle  gen.ShopSubscriptionCycleRow
		sub    gen.ShopSubscriptionRow
		want   string
	}{
		"current lifecycle":    {open, charging, active, TokenSuccessApplies},
		"past due":             {open, charging, gen.ShopSubscriptionRow{LifecycleNo: 3, Status: StatusPastDue}, TokenSuccessApplies},
		"unknown answer":       {gen.ShopSubscriptionChargeRow{LifecycleNo: 3, State: ChargeUnknown, DispatchedAt: &dispatched}, charging, active, TokenSuccessApplies},
		"declined before":      {gen.ShopSubscriptionChargeRow{LifecycleNo: 3, State: ChargeDeclined, DispatchedAt: &dispatched}, charging, active, TokenSuccessLate},
		"not sent before":      {gen.ShopSubscriptionChargeRow{LifecycleNo: 3, State: ChargeNotSent, DispatchedAt: &dispatched}, charging, active, TokenSuccessLate},
		"cycle credited":       {open, gen.ShopSubscriptionCycleRow{State: CycleCharging, CreditedChargeID: &credited}, active, TokenSuccessLate},
		"cycle cancelled":      {open, gen.ShopSubscriptionCycleRow{State: CycleCancelled}, active, TokenSuccessLate},
		"cancel after permit":  {open, charging, gen.ShopSubscriptionRow{LifecycleNo: 4, Status: StatusCancelled, CancelNoticeAt: &after}, TokenSuccessShipOnly},
		"cancel before permit": {open, charging, gen.ShopSubscriptionRow{LifecycleNo: 4, Status: StatusCancelled, CancelNoticeAt: &before}, TokenSuccessLate},
		"paused since":         {open, charging, gen.ShopSubscriptionRow{LifecycleNo: 4, Status: StatusPaused}, TokenSuccessShipOnly},
		"resumed since":        {open, charging, gen.ShopSubscriptionRow{LifecycleNo: 5, Status: StatusActive}, TokenSuccessShipOnly},
		"ended":                {open, charging, gen.ShopSubscriptionRow{LifecycleNo: 4, Status: StatusEnded}, TokenSuccessLate},
		"never permitted":      {gen.ShopSubscriptionChargeRow{LifecycleNo: 3, State: ChargePrepared}, charging, gen.ShopSubscriptionRow{LifecycleNo: 4, Status: StatusPaused}, TokenSuccessLate},
	} {
		if got := TokenSuccessDecision(c.charge, c.cycle, c.sub); got != c.want {
			t.Errorf("%s: got %s, want %s", name, got, c.want)
		}
	}
}

func TestReadBackDecision(t *testing.T) {
	now := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	recent, old := now.Add(-5*time.Minute), now.Add(-time.Hour)
	live, test := false, true
	paid := func(mode *bool) payments.TokenPaymentStatus {
		return payments.TokenPaymentStatus{Status: 1, AmountMinor: 1000, AmountKnown: true, Currency: "ILS", TestMode: mode}
	}
	for name, c := range map[string]struct {
		st         payments.TokenPaymentStatus
		err        error
		configLive bool
		final      bool
		at         *time.Time
		want       string
		code       string
	}{
		"paid live on live":          {paid(&live), nil, true, false, &recent, ReadBackSettle, ""},
		"paid test on live":          {paid(&test), nil, true, false, &recent, ReadBackReview, FailureTestModeMismatch},
		"paid mode unknown on live":  {paid(nil), nil, true, false, &recent, ReadBackReview, FailureTestModeMismatch},
		"paid test on test":          {paid(&test), nil, false, false, &recent, ReadBackSettle, ""},
		"paid without amount":        {payments.TokenPaymentStatus{Status: 1, Currency: "ILS"}, nil, false, false, &recent, ReadBackReview, FailureNotSettleable},
		"charged in other currency":  {payments.TokenPaymentStatus{Status: 1, AmountMinor: 10, AmountKnown: true, Currency: "ILS", ChargeCurrency: "USD"}, nil, false, false, &recent, ReadBackReview, FailureNotSettleable},
		"reservation":                {payments.TokenPaymentStatus{Status: 1, AmountMinor: 10, AmountKnown: true, Currency: "ILS", Reservation: true}, nil, false, false, &recent, ReadBackWait, ""},
		"refunded":                   {payments.TokenPaymentStatus{Status: 3}, nil, true, false, &recent, ReadBackRefunded, FailureRefundedBeforeConfirm},
		"partially refunded":         {payments.TokenPaymentStatus{Status: 4}, nil, true, false, &recent, ReadBackRefunded, FailureRefundedBeforeConfirm},
		"declined":                   {payments.TokenPaymentStatus{Status: 0, DeclineCode: "20004"}, nil, true, false, &recent, ReadBackDeclined, ""},
		"processing":                 {payments.TokenPaymentStatus{Status: 0}, nil, true, false, &recent, ReadBackWait, ""},
		"no answer":                  {payments.TokenPaymentStatus{}, errors.New("timeout"), true, false, &recent, ReadBackWait, ""},
		"error 6 not final yet":      {payments.TokenPaymentStatus{NotFound: true}, nil, true, false, &old, ReadBackWait, ""},
		"error 6 final but early":    {payments.TokenPaymentStatus{NotFound: true}, nil, true, true, &recent, ReadBackWait, ""},
		"error 6 final and settled":  {payments.TokenPaymentStatus{NotFound: true}, nil, true, true, &old, ReadBackNotSent, ""},
		"error 6 as an error, final": {payments.TokenPaymentStatus{}, payments.ErrPaymentOrderNotFound, true, true, &old, ReadBackNotSent, ""},
	} {
		got := ReadBackDecision(c.st, c.err, c.configLive, c.final, c.at, DefaultUnknownSettle, now)
		if got.Kind != c.want || got.FailureCode != c.code {
			t.Errorf("%s: got %+v, want %s/%s", name, got, c.want, c.code)
		}
	}
}

func TestCreditRefusal(t *testing.T) {
	t0 := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	before, after := t0.Add(-time.Minute), t0.Add(time.Minute)
	credited := uuid.New()
	charge := gen.ShopSubscriptionChargeRow{State: ChargeLateSuccess, DispatchedAt: &t0, CreatedAt: t0.Add(-time.Second)}
	review := gen.ShopSubscriptionCycleRow{State: CycleReview}
	active := gen.ShopSubscriptionRow{Status: StatusActive}
	if why := CreditRefusal(charge, review, active, false); why != "" {
		t.Fatalf("a late payment of a cycle in review may be credited: %s", why)
	}
	if why := CreditRefusal(charge, gen.ShopSubscriptionCycleRow{State: CycleUnpaid}, active, false); why != "" {
		t.Fatalf("an unpaid cycle may be credited: %s", why)
	}
	for _, st := range []string{CycleScheduled, CycleBlocked} {
		if why := CreditRefusal(charge, gen.ShopSubscriptionCycleRow{State: st}, active, false); why != "" {
			t.Fatalf("a %s cycle the late success left alone may be credited: %s", st, why)
		}
	}
	if why := CreditRefusal(charge, review, gen.ShopSubscriptionRow{Status: StatusCancelled, CancelNoticeAt: &after}, false); why != "" {
		t.Fatalf("a charge permitted before the cancellation may be credited: %s", why)
	}
	for name, c := range map[string]struct {
		cycle    gen.ShopSubscriptionCycleRow
		sub      gen.ShopSubscriptionRow
		refunded bool
	}{
		"refund decided":          {review, active, true},
		"cycle paid":              {gen.ShopSubscriptionCycleRow{State: CyclePaid}, active, false},
		"cycle credited":          {gen.ShopSubscriptionCycleRow{State: CycleReview, CreditedChargeID: &credited}, active, false},
		"cancelled before permit": {review, gen.ShopSubscriptionRow{Status: StatusCancelled, CancelNoticeAt: &before}, false},
		"ended":                   {review, gen.ShopSubscriptionRow{Status: StatusEnded}, false},
	} {
		if CreditRefusal(charge, c.cycle, c.sub, c.refunded) == "" {
			t.Errorf("%s: credit allowed", name)
		}
	}
}

func TestChargeCardAndExpiry(t *testing.T) {
	now := time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC)
	cfg, other := uuid.New(), uuid.New()
	pending := gen.ShopSubscriptionCardRow{ID: uuid.New(), ProviderConfigID: cfg, CardExp: "0429", State: CardPending}
	active := gen.ShopSubscriptionCardRow{ID: uuid.New(), ProviderConfigID: cfg, CardExp: "0429", State: CardActive}
	if c, ok := ChargeCard(&pending, &active, cfg, true, now); !ok || c.ID != pending.ID {
		t.Fatal("the pending card is tried first")
	}
	foreign := pending
	foreign.ProviderConfigID = other
	if c, ok := ChargeCard(&foreign, &active, cfg, true, now); !ok || c.ID != active.ID {
		t.Fatal("a card of another configuration is skipped for the active one")
	}
	expired := active
	expired.CardExp = "0227"
	if _, ok := ChargeCard(nil, &expired, cfg, true, now); ok {
		t.Fatal("an expired card was charged")
	}
	testCard := active
	testCard.TestMode = true
	if _, ok := ChargeCard(nil, &testCard, cfg, true, now); ok {
		t.Fatal("a test card was charged on a live configuration")
	}
	if _, ok := ChargeCard(nil, &active, cfg, false, now); ok {
		t.Fatal("a live card was charged on a test configuration")
	}
	if _, ok := ChargeCard(nil, nil, cfg, true, now); ok {
		t.Fatal("no card, no charge")
	}
	if CardExpired("0327", now) || !CardExpired("0227", now) || CardExpired("", now) || CardExpired("1x27", now) {
		t.Fatal("card expiry is valid through the last day of its month; an unreadable one is left to the provider")
	}
}

func TestInChargeWindow(t *testing.T) {
	loc, err := LoadLocation("Asia/Jerusalem")
	if err != nil {
		t.Fatal(err)
	}
	for h, want := range map[int]bool{7: false, 8: true, 12: true, 19: true, 20: false, 23: false} {
		if got := InChargeWindow(time.Date(2027, 3, 1, h, 30, 0, 0, loc), loc); got != want {
			t.Errorf("%02d:30 local: got %v", h, got)
		}
	}
}

func TestNextReconcileAt(t *testing.T) {
	d := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct{ now, want time.Time }{
		{d.Add(30 * time.Second), d.Add(2 * time.Minute)},
		{d.Add(2 * time.Minute), d.Add(5 * time.Minute)},
		{d.Add(6 * time.Minute), d.Add(15 * time.Minute)},
		{d.Add(20 * time.Minute), d.Add(30 * time.Minute)},
		{d.Add(40 * time.Minute), d.Add(100 * time.Minute)},
	} {
		if got := NextReconcileAt(d, c.now); !got.Equal(c.want) {
			t.Errorf("now +%s: got %s, want %s", c.now.Sub(d), got.Sub(d), c.want.Sub(d))
		}
	}
}

func TestNextChargeFromCycles(t *testing.T) {
	loc, _ := LoadLocation("Asia/Jerusalem")
	march := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	april := time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)
	paid := gen.ShopSubscriptionCycleRow{State: CyclePaid, PeriodMonth: march, ChargeAt: ChargeAtFor(march, 5, 10, loc)}
	if got, want := NextChargeFromCycles([]gen.ShopSubscriptionCycleRow{paid}, 5, 10, loc), ChargeAtFor(april, 5, 10, loc); !got.Equal(want) {
		t.Fatalf("after a paid March: got %s, want %s", got, want)
	}
	waiting := gen.ShopSubscriptionCycleRow{State: CycleScheduled, PeriodMonth: april, ChargeAt: ChargeAtFor(april, 5, 10, loc)}
	if got := NextChargeFromCycles([]gen.ShopSubscriptionCycleRow{paid, waiting}, 5, 10, loc); !got.Equal(waiting.ChargeAt) {
		t.Fatalf("a waiting cycle names the next charge: %s", got)
	}
	skipped := waiting
	skipped.State = CycleSkipped
	may := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
	if got, want := NextChargeFromCycles([]gen.ShopSubscriptionCycleRow{paid, skipped}, 5, 10, loc), ChargeAtFor(may, 5, 10, loc); !got.Equal(want) {
		t.Fatalf("a skipped April moves the charge to May: got %s, want %s", got, want)
	}
}

func TestTokenOutcomeIsPerAttempt(t *testing.T) {
	id := uuid.New()
	ctx := withTokenOutcome(context.Background(), tokenOutcome{ChargeID: id, Confirmed: true})
	if o, ok := tokenOutcomeFor(ctx, id); !ok || !o.Confirmed {
		t.Fatal("the outcome of the attempt is lost")
	}
	if _, ok := tokenOutcomeFor(ctx, uuid.New()); ok {
		t.Fatal("another attempt's outcome was taken")
	}
	if _, ok := tokenOutcomeFor(context.Background(), id); ok {
		t.Fatal("a webhook without arena's read-back carries an outcome")
	}
}

func TestChargeLines(t *testing.T) {
	o := gen.ShopOrderRow{Total: 3500, ShippingFee: 500}
	lines := chargeLines(o, []gen.ShopOrderItemRow{
		{ProductTitle: "Box", VariantTitle: "Red", Qty: 2, TotalMinor: 3000},
		{ProductTitle: "Gift", Qty: 1, TotalMinor: 0},
	})
	if !payments.LinesMatch(lines, o.Total) || len(lines) != 2 || lines[0].Name != "Box - Red" || lines[1].Name != "Delivery" {
		t.Fatalf("lines %+v", lines)
	}
}

// A webhook "paid" of an open token attempt without arena's own read-back is
// never applied; the decision is made before anything is written.
func TestErrTokenChargeUnconfirmedIsDistinct(t *testing.T) {
	if errors.Is(ErrTokenChargeUnconfirmed, ErrCycleBusy) || ErrTokenChargeUnconfirmed.Error() == "" {
		t.Fatal("unexpected error identity")
	}
}

// The sweep without its wiring refuses to run instead of guessing.
func TestSweeper_UnwiredRefuses(t *testing.T) {
	if _, err := NewSweeper(SweepOptions{}).RunOnce(context.Background()); err == nil {
		t.Fatal("an unwired sweep ran")
	}
	if _, err := NewService(Options{}).ResolveLateCharge(context.Background(), ResolveLateChargeRequest{Decision: LateRefund}); !errors.Is(err, ErrRefundUnavailable) {
		t.Fatalf("ResolveLateCharge unwired: %v", err)
	}
	if _, err := NewService(Options{}).ResolveLateCharge(context.Background(), ResolveLateChargeRequest{Decision: "ship"}); !errors.Is(err, ErrLateDecision) {
		t.Fatalf("ResolveLateCharge decision: %v", err)
	}
}
