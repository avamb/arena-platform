package shopsub

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func plan() gen.ShopSubscriptionPlanRow {
	return gen.ShopSubscriptionPlanRow{
		ID: uuid.New(), Currency: "ILS", Timezone: "Asia/Jerusalem", BoxSizes: []int16{3, 6, 12},
		ShippingFeeMinor: 2000, MaxCycleMinor: 200000, ShipCountries: []string{"IL"}, TermsText: "Terms",
		SkipNoticeDays: 3, MaxSkipsPerYear: 2, ChargeHourLocal: 10,
	}
}

func TestBuildItems_PricesAndChecks(t *testing.T) {
	p := plan()
	a, b, c, foreign := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	list := map[uuid.UUID]bool{a: true, b: true, c: true}
	current := map[uuid.UUID]int64{a: 9000, b: 12000, c: 7000}
	keep := map[uuid.UUID]int64{a: 8000} // a was chosen when it cost 80.00

	items, err := BuildItems(p, list, 3, []ItemChoice{{a, 2}, {c, 1}}, current, keep)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]int64{}
	for _, it := range items {
		got[it.VariantID] = it.UnitPriceMinor
	}
	if got[a] != 8000 || got[c] != 7000 {
		t.Fatalf("a kept position keeps its price, an added one takes the current price: %v", got)
	}
	total, err := BoxTotal(items, p.ShippingFeeMinor)
	if err != nil || total != 2*8000+7000+2000 {
		t.Fatalf("BoxTotal = %d %v", total, err)
	}

	for name, tc := range map[string]struct {
		size   int
		choice []ItemChoice
		want   error
	}{
		"size not offered":   {4, []ItemChoice{{a, 4}}, ErrInvalidBoxSize},
		"does not fill box":  {6, []ItemChoice{{a, 5}}, ErrInvalidItems},
		"overfills box":      {3, []ItemChoice{{a, 2}, {b, 2}}, ErrInvalidItems},
		"not on plan list":   {3, []ItemChoice{{foreign, 3}}, ErrInvalidItems},
		"duplicate position": {3, []ItemChoice{{a, 1}, {a, 2}}, ErrInvalidItems},
		"zero qty":           {3, []ItemChoice{{a, 0}, {b, 3}}, ErrInvalidItems},
	} {
		if _, err := BuildItems(p, list, tc.size, tc.choice, current, nil); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	offSale := map[uuid.UUID]int64{a: 9000}
	if _, err := BuildItems(p, list, 3, []ItemChoice{{b, 3}}, offSale, nil); !errors.Is(err, ErrInvalidItems) {
		t.Errorf("a variant no longer on sale must be refused, got %v", err)
	}
}

func TestFromCycleNo(t *testing.T) {
	now := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	// Cycle 4 is 2 days away (too close), cycle 5 is 32 days away.
	refs := []CycleRef{
		{No: 3, ChargeAt: now.Add(-28 * day), State: CyclePaid, Pinned: true},
		{No: 4, ChargeAt: now.Add(2 * day), State: CycleScheduled},
		{No: 5, ChargeAt: now.Add(32 * day), State: CycleScheduled},
	}
	if got := FromCycleNo(now, time.UTC, 3, refs); got != 5 {
		t.Fatalf("too-close cycle: got %d, want 5", got)
	}
	// Far enough but pinned (its first attempt started): the next one.
	refs[1] = CycleRef{No: 4, ChargeAt: now.Add(10 * day), State: CycleCharging, Pinned: true}
	if got := FromCycleNo(now, time.UTC, 3, refs); got != 5 {
		t.Fatalf("pinned cycle: got %d, want 5", got)
	}
	// Exactly the notice: allowed.
	refs[1] = CycleRef{No: 4, ChargeAt: now.Add(3 * day), State: CycleScheduled}
	if got := FromCycleNo(now, time.UTC, 3, refs); got != 4 {
		t.Fatalf("exact notice: got %d, want 4", got)
	}
	// Nothing qualifies: after the last.
	if got := FromCycleNo(now, time.UTC, 3, []CycleRef{{No: 7, ChargeAt: now.Add(day), State: CycleScheduled}}); got != 8 {
		t.Fatalf("none qualifies: got %d, want 8", got)
	}
}

// TestFromCycleNo_SameDayRuleAsSkip: the version cut-off and the skip
// deadline are one rule in local calendar days, also across a DST change and
// midnight, where a 72-hour duration would disagree.
func TestFromCycleNo_SameDayRuleAsSkip(t *testing.T) {
	jer, _ := LoadLocation("Asia/Jerusalem")
	// Israel moves to summer time on Friday 26 March 2027.
	charge := time.Date(2027, 3, 28, 10, 0, 0, 0, jer)
	for _, now := range []time.Time{
		time.Date(2027, 3, 25, 23, 30, 0, 0, jer), // 3 local days before, less than 72 hours
		time.Date(2027, 3, 26, 0, 30, 0, 0, jer),  // just past midnight: too late
		time.Date(2027, 3, 24, 12, 0, 0, 0, jer),
	} {
		refs := []CycleRef{{No: 4, ChargeAt: charge, State: CycleScheduled}, {No: 5, ChargeAt: charge.AddDate(0, 1, 0), State: CycleScheduled}}
		skipOK := SkipAllowedAt(now, charge, jer, 3)
		got := FromCycleNo(now, jer, 3, refs)
		if (got == 4) != skipOK {
			t.Errorf("now %v: skip allowed=%v but the version starts at cycle %d", now, skipOK, got)
		}
	}
	if !SkipAllowedAt(time.Date(2027, 3, 25, 23, 30, 0, 0, jer), charge, jer, 3) {
		t.Fatal("the 25th is 3 local days before the 28th")
	}
	if SkipAllowedAt(time.Date(2027, 3, 26, 0, 30, 0, 0, jer), charge, jer, 3) {
		t.Fatal("the 26th is only 2 local days before the 28th")
	}
}

func TestCurrenciesAgree(t *testing.T) {
	if !CurrenciesAgree("ILS", "ILS", "ILS") || CurrenciesAgree("ILS", "ILS", "USD") || CurrenciesAgree("USD", "ILS", "ILS") || CurrenciesAgree("", "", "") {
		t.Fatal("CurrenciesAgree is wrong")
	}
}

func TestNormalizeAddress(t *testing.T) {
	p := plan()
	ok := AddressInput{Line1: "Herzl 1", City: "Haifa", Postal: "3100000", Country: " il "}
	a, err := NormalizeAddress(ok, "Dana", p)
	if err != nil || a.ShipCountry != "IL" || a.ShipName != "Dana" {
		t.Fatalf("NormalizeAddress = %+v %v", a, err)
	}
	for name, c := range map[string]struct {
		in     AddressInput
		reason string
	}{
		"Israeli postal code of 5 digits": {AddressInput{Line1: "Herzl 1", City: "Haifa", Postal: "31000", Country: "IL"}, "shop.invalid_postal"},
		"no postal code":                  {AddressInput{Line1: "Herzl 1", City: "Haifa", Country: "IL"}, "shop.postal_required"},
		"postal code too short abroad":    {AddressInput{Line1: "Main 1", City: "Boston", Postal: "12", Country: "US"}, "shop.invalid_postal"},
		"no street":                       {AddressInput{City: "Haifa", Postal: "3100000", Country: "IL"}, "shop.invalid_address"},
	} {
		pl := plan()
		pl.ShipCountries = []string{"IL", "US"}
		_, err := NormalizeAddress(c.in, "Dana", pl)
		e, ok := AsError(err)
		if !ok || e.Code != ErrInvalidAddress.Code || e.Details["reason"] != c.reason {
			t.Errorf("%s: want %s/%s, got %v %+v", name, ErrInvalidAddress.Code, c.reason, err, e)
		}
		// The very rule every attempt applies refuses it too, so a subscription
		// can never start with an address its orders would refuse.
		addr := gen.ShopSubscriptionAddressRow{ShipName: "Dana", ShipLine1: c.in.Line1, ShipCity: c.in.City, ShipPostal: c.in.Postal}
		if shop.ValidateShippingAddress(ShopAddress(addr, c.in.Country)) == nil {
			t.Errorf("%s: shop rule accepts what the subscription refused", name)
		}
	}
	de := ok
	de.Country, de.Postal = "DE", "10115"
	p.ShipCountries = []string{"IL", "DE"} // even a plan that lists it (the CHECK forbids this)
	if _, err := NormalizeAddress(de, "Dana", p); !errors.Is(err, ErrCountryNotAllowed) {
		t.Fatalf("an EU address must be refused, got %v", err)
	}
	us := ok
	us.Country, us.Postal = "US", "10001"
	if _, err := NormalizeAddress(us, "Dana", plan()); !errors.Is(err, ErrCountryNotAllowed) {
		t.Fatalf("a country outside the plan must be refused, got %v", err)
	}
}

func TestCheckPublishable(t *testing.T) {
	good := PublishInput{Plan: plan(), Variants: []PlanVariant{{PriceMinor: 5000, Active: true}, {PriceMinor: 9000, Active: true}},
		ShopCurrency: "ILS", TokenCharge: true}
	if err := CheckPublishable(good); err != nil {
		t.Fatalf("good plan refused: %v", err)
	}
	bad := good
	bad.TokenCharge, bad.MerchantOfRecord, bad.ShopCurrency = false, true, "USD"
	bad.Plan.TermsText = " "
	bad.Plan.ShipCountries = []string{"IL", "FR", "il"}
	bad.Plan.MaxCycleMinor = 1000
	err := CheckPublishable(bad)
	e, ok := AsError(err)
	if !ok {
		t.Fatalf("want typed error, got %v", err)
	}
	problems, _ := e.Details["problems"].([]string)
	want := map[string]bool{ProblemNoTokenCharge: true, ProblemMerchantOfRecord: true, ProblemCurrency: true,
		ProblemNoTerms: true, ProblemEUCountry: true, ProblemCountry: true, ProblemBoxOverLimit: true}
	if len(problems) != len(want) {
		t.Fatalf("problems = %v", problems)
	}
	for _, p := range problems {
		if !want[p] {
			t.Errorf("unexpected problem %s", p)
		}
	}
	cheap := good
	cheap.Plan.ShippingFeeMinor = 0
	cheap.Variants = []PlanVariant{{PriceMinor: 100, Active: true}}
	if err := CheckPublishable(cheap); err == nil {
		t.Fatal("a box under 5 shekels must be refused")
	}
}

func TestNormalizeLocaleAndFingerprint(t *testing.T) {
	for in, want := range map[string]string{"he-IL": "he", "RU": "ru", "pt": "en", "": "en", "fr": "fr"} {
		if got := NormalizeLocale(in); got != want {
			t.Errorf("NormalizeLocale(%q) = %q, want %q", in, got, want)
		}
	}
	if RequestFingerprint("ab", "c") == RequestFingerprint("a", "bc") {
		t.Fatal("fingerprint must separate parts")
	}
	if a, b := RequestFingerprint("x"), RequestFingerprint("x"); a != b || len(a) != 64 {
		t.Fatal("fingerprint must be stable")
	}
	keys := GiftKeys(" Dana@Example.com ", "+972501234567")
	if len(keys) != 2 || keys[0] != "e:dana@example.com" || keys[1] != "p:+972501234567" {
		t.Fatalf("GiftKeys = %v", keys)
	}
	if len(GiftKeys("a@b.c", "")) != 1 {
		t.Fatal("no phone, one key")
	}
}

func TestJournal_RefusesToken(t *testing.T) {
	if !mentionsToken(map[string]any{"card": map[string]any{"allpay_token": "x"}}) {
		t.Fatal("nested token key not found")
	}
	if !mentionsToken(map[string]any{"list": []any{map[string]any{"Token": 1}}}) {
		t.Fatal("token key in a list not found")
	}
	if mentionsToken(map[string]any{"card_mask": "4580********1234"}) {
		t.Fatal("false positive")
	}
}

// TestVersionCandidates_NoSecondChargeInTheFirstMonth reproduces CI run of
// PR 565: a subscription started at 00:59 local on its anchor day (charge
// hour 10:00) has cycle 1 charged at once; the next cycle is the NEXT
// month's anchor day, never 10:00 the same day.
func TestVersionCandidates_NoSecondChargeInTheFirstMonth(t *testing.T) {
	jer, _ := LoadLocation("Asia/Jerusalem")
	start := time.Date(2026, 12, 16, 0, 59, 0, 0, jer)
	p := plan()
	sub := gen.ShopSubscriptionRow{AnchorDay: int16(AnchorDayOf(start, jer)), CycleSeq: 1}
	cycles := []gen.ShopSubscriptionCycleRow{{CycleNo: 1, PeriodMonth: PeriodMonthOf(start, jer), ChargeAt: start, State: CycleScheduled}}
	refs := versionCandidates(sub, cycles, p, jer, start)
	if len(refs) != 3 {
		t.Fatalf("refs = %+v", refs)
	}
	want2 := time.Date(2027, 1, 16, 10, 0, 0, 0, jer)
	want3 := time.Date(2027, 2, 16, 10, 0, 0, 0, jer)
	if !refs[1].ChargeAt.Equal(want2) || !refs[2].ChargeAt.Equal(want3) {
		t.Fatalf("projected cycles 2 and 3 at %v and %v, want %v and %v", refs[1].ChargeAt.In(jer), refs[2].ChargeAt.In(jer), want2, want3)
	}
	// So a box change made right after subscribing starts with cycle 2.
	if got := FromCycleNo(start, jer, int(p.SkipNoticeDays), refs); got != 2 {
		t.Fatalf("FromCycleNo = %d, want 2", got)
	}
	// A cancelled cycle's month does not count as the last month.
	cycles = append(cycles, gen.ShopSubscriptionCycleRow{CycleNo: 2, PeriodMonth: PeriodMonthOf(want3, jer), ChargeAt: want3, State: CycleCancelled})
	sub.CycleSeq = 2
	refs = versionCandidates(sub, cycles, p, jer, start)
	if !refs[2].ChargeAt.Equal(want2) {
		t.Fatalf("after a cancelled cycle the next is still %v, got %v", want2, refs[2].ChargeAt.In(jer))
	}
}
