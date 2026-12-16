package shop

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizePromoCode(t *testing.T) {
	for in, want := range map[string]string{
		"abcd-efgh-jkmn":        "ABCDEFGHJKMN",
		"  AbCd EfGh 2345 ":     "ABCDEFGH2345",
		"SHORT":                 "",
		"ANNA.7K2Q":             "",
		"код12345":              "",
		strings.Repeat("A", 33): "",
	} {
		if got := NormalizePromoCode(in); got != want {
			t.Errorf("NormalizePromoCode(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestNewPromoCodes_DistinctAndUnambiguous(t *testing.T) {
	codes, err := newPromoCodes(MaxPromoBatchCodes)
	if err != nil {
		t.Fatal(err)
	}
	// A collision among 5000 draws of 60 bits is practically impossible.
	if len(codes) != MaxPromoBatchCodes {
		t.Fatalf("got %d codes; want %d", len(codes), MaxPromoBatchCodes)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != PromoCodeLen || NormalizePromoCode(c) != c || strings.ContainsAny(c, "01IO") {
			t.Fatalf("code %q is not a %d-character code of the alphabet", c, PromoCodeLen)
		}
		if seen[c] {
			t.Fatalf("duplicate code %q", c)
		}
		seen[c] = true
	}
}

func TestValidatePromoBatch(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	past, future, later := now.Add(-time.Hour), now.Add(time.Hour), now.Add(2*time.Hour)
	ok := PromoBatchInput{Name: " Spring ", DiscountPct: 15, Count: 2000}
	if err := validatePromoBatch(&ok, now); err != nil || ok.Name != "Spring" {
		t.Fatalf("valid input = %v (name %q)", err, ok.Name)
	}
	for field, in := range map[string]PromoBatchInput{
		"name":         {Name: "", DiscountPct: 15, Count: 1},
		"discount_pct": {Name: "x", DiscountPct: 101, Count: 1},
		"count":        {Name: "x", DiscountPct: 15, Count: MaxPromoBatchCodes + 1},
		"valid_until":  {Name: "x", DiscountPct: 15, Count: 1, ValidUntil: &past},
	} {
		err := validatePromoBatch(&in, now)
		e, isErr := AsError(err)
		if !isErr || e.Code != "shop.promo_batch_invalid" || e.Details["field"] != field {
			t.Errorf("%s: got %v; want shop.promo_batch_invalid on %s", field, err, field)
		}
	}
	reversed := PromoBatchInput{Name: "x", DiscountPct: 15, Count: 1, ValidFrom: &later, ValidUntil: &future}
	if err := validatePromoBatch(&reversed, now); err == nil {
		t.Fatal("valid_until before valid_from was accepted")
	}
}

func TestPromoBatchEffective(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	before, after := now.Add(-time.Minute), now.Add(time.Minute)
	cases := []struct {
		status      string
		from, until *time.Time
		want        string
	}{
		{PromoBatchActive, nil, nil, PromoBatchActive},
		{PromoBatchActive, &after, nil, PromoBatchScheduled},
		{PromoBatchActive, nil, &before, PromoBatchEnded},
		{PromoBatchActive, nil, &now, PromoBatchEnded},
		{PromoBatchActive, &now, &after, PromoBatchActive},
		{PromoBatchDeactivated, nil, nil, PromoBatchDeactivated},
	}
	for i, c := range cases {
		if got := promoBatchEffective(c.status, c.from, c.until, now); got != c.want {
			t.Errorf("case %d = %s; want %s", i, got, c.want)
		}
	}
}

func TestPromoDiscount_GoodsOnlyRoundedDown(t *testing.T) {
	for _, c := range []struct{ subtotal, pct, want int64 }{
		{4500, 15, 675}, {999, 15, 149}, {0, 15, 0}, {1000, 100, 1000}, {1000, 150, 1000}, {1000, 0, 0},
	} {
		if got := promoDiscount(c.subtotal, c.pct); got != c.want {
			t.Errorf("promoDiscount(%d, %d) = %d; want %d", c.subtotal, c.pct, got, c.want)
		}
	}
}

func TestNewPromoCodes_RefusesAnUnboundedCount(t *testing.T) {
	for _, n := range []int{0, -1, MaxPromoBatchCodes + 1} {
		if _, err := newPromoCodes(n); err == nil {
			t.Errorf("newPromoCodes(%d) allocated; want a refusal", n)
		}
	}
}
