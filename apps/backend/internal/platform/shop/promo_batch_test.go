package shop

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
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

func TestPreparePromoCodes_NormalizesAndRejects(t *testing.T) {
	accepted, rejected, err := preparePromoCodes([]string{
		" vip-7k2q-mn4x ", "VIP7K2QMN4X", "vip 7k2q mn4x", "SHORT", "ANNA.7K2Q", strings.Repeat("Z", 33), "Q2W3E4R5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(accepted, ",") != "VIP7K2QMN4X,Q2W3E4R5" {
		t.Fatalf("accepted = %q", accepted)
	}
	want := []RejectedPromoCode{
		{"VIP7K2QMN4X", PromoCodeRejectDuplicate},
		{"VIP7K2QMN4X", PromoCodeRejectDuplicate},
		{"SHORT", PromoCodeRejectFormat},
		{"ANNA.7K2Q", PromoCodeRejectFormat},
		{strings.Repeat("Z", 33), PromoCodeRejectFormat},
	}
	if len(rejected) != len(want) {
		t.Fatalf("rejected = %+v; want %+v", rejected, want)
	}
	for i := range want {
		if rejected[i] != want[i] {
			t.Fatalf("rejected[%d] = %+v; want %+v", i, rejected[i], want[i])
		}
	}
	// Every accepted code satisfies the column's CHECK ^[A-Z0-9]{8,32}$.
	for _, c := range accepted {
		if len(c) < 8 || len(c) > 32 || strings.Trim(c, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
			t.Fatalf("accepted %q breaks the code format", c)
		}
	}
}

func TestPreparePromoCodes_EchoOfALongRejectIsBounded(t *testing.T) {
	_, rejected, err := preparePromoCodes([]string{"OKCODE123", strings.Repeat("ж", 500)})
	if err != nil {
		t.Fatal(err)
	}
	if len(rejected) != 1 || len([]rune(rejected[0].Code)) != promoRejectedEcho {
		t.Fatalf("rejected = %+v; want one entry echoed in %d characters", rejected, promoRejectedEcho)
	}
}

func distinctCodes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("TESTCODE%06d", i)
	}
	return out
}

func TestPreparePromoCodes_Boundaries(t *testing.T) {
	for _, n := range []int{1, MaxPromoBatchCodes} {
		accepted, _, err := preparePromoCodes(distinctCodes(n))
		if err != nil || len(accepted) != n {
			t.Fatalf("%d codes: accepted %d, err %v", n, len(accepted), err)
		}
	}
	for name, raw := range map[string][]string{
		"5001 distinct":      distinctCodes(MaxPromoBatchCodes + 1),
		"none":               {},
		"only malformed":     {"bad", "@@@@@@@@@"},
		"over the raw limit": make([]string, MaxPromoBatchRawCodes+1),
	} {
		_, _, err := preparePromoCodes(raw)
		e, ok := AsError(err)
		if !ok || e.Code != "shop.promo_batch_invalid" || e.Details["field"] != "codes" {
			t.Errorf("%s: err = %v; want shop.promo_batch_invalid on codes", name, err)
		}
	}
	// 5001 entries of which one repeats: 5000 distinct codes pass.
	raw := append(distinctCodes(MaxPromoBatchCodes), "TESTCODE000000")
	accepted, rejected, err := preparePromoCodes(raw)
	if err != nil || len(accepted) != MaxPromoBatchCodes || len(rejected) != 1 {
		t.Fatalf("5000 distinct + 1 repeat: accepted %d rejected %d err %v", len(accepted), len(rejected), err)
	}
}

func TestValidatePromoBatch_OwnCodesIgnoreCountAndCheckThreshold(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	withCodes := PromoBatchInput{Name: "x", DiscountPct: 10, Codes: []string{"ABCDEFGH"}}
	if err := validatePromoBatch(&withCodes, now); err != nil {
		t.Fatalf("own codes without count = %v; want accepted", err)
	}
	for _, m := range []int64{1, 5000, MaxPromoMinOrderMinor} {
		in := PromoBatchInput{Name: "x", DiscountPct: 10, Count: 1, MinOrderAfterDiscountMinor: &m}
		if err := validatePromoBatch(&in, now); err != nil {
			t.Fatalf("threshold %d = %v; want accepted", m, err)
		}
	}
	for _, m := range []int64{0, -1, MaxPromoMinOrderMinor + 1} {
		in := PromoBatchInput{Name: "x", DiscountPct: 10, Count: 1, MinOrderAfterDiscountMinor: &m}
		e, ok := AsError(validatePromoBatch(&in, now))
		if !ok || e.Status != 422 || e.Details["field"] != "min_order_after_discount_minor" {
			t.Fatalf("threshold %d: %v; want 422 on min_order_after_discount_minor", m, e)
		}
	}
}

func TestBatchPromoDiscount_LossGuard(t *testing.T) {
	minAfter := int64(4000)
	for _, c := range []struct {
		name         string
		subtotal     int64
		pct          int64
		min          *int64
		wantDiscount int64
		wantRefusal  string
	}{
		// 10 % of 4500 is 450: 4050 after the discount.
		{"above the threshold", 4500, 10, &minAfter, 450, ""},
		// 10 % of 4444 is 444: exactly 4000 after the discount passes.
		{"equal to the threshold", 4444, 10, &minAfter, 444, ""},
		// 10 % of 4443 is 444: 3999 after the discount is refused.
		{"below the threshold", 4443, 10, &minAfter, 0, PromoCodeBelowMinimum},
		{"no threshold", 100, 50, nil, 50, ""},
		{"100 percent under a threshold", 10000, 100, &minAfter, 0, PromoCodeBelowMinimum},
	} {
		d, refusal := batchPromoDiscount(c.subtotal, c.pct, c.min)
		if d != c.wantDiscount || refusal != c.wantRefusal {
			t.Errorf("%s: discount %d refusal %q; want %d %q", c.name, d, refusal, c.wantDiscount, c.wantRefusal)
		}
	}
}

// The batch discount is taken from the price the buyer pays now: a running
// sale's price is the subtotal the checkout hands in (PriceAt), and the loss
// guard is judged on what remains after both.
func TestBatchPromoDiscount_OnTopOfASalePrice(t *testing.T) {
	v := gen.ShopVariantRow{ID: uuid.New(), ProductID: uuid.New(), PriceMinor: 5000}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	pct := int16(20)
	sale := Sale{
		ID: uuid.New(), State: "published", CreatedAt: start,
		SaleInput: SaleInput{DiscountKind: "percent", Scope: "all", StartsAt: &start, EndsAt: &end, Percent: &pct},
	}
	price := PriceAt(v, []Sale{sale}, now)
	if price.PriceMinor != 4000 {
		t.Fatalf("sale price = %d; want 4000 (20 %% off 5000)", price.PriceMinor)
	}
	subtotal := price.PriceMinor * 2 // two units at the sale price
	minAfter := int64(7000)
	d, refusal := batchPromoDiscount(subtotal, 10, &minAfter)
	if refusal != "" || d != 800 {
		t.Fatalf("discount on the sale subtotal = %d %q; want 800 (10 %% of 8000, not of 10000)", d, refusal)
	}
	minAfter = 7201
	if _, refusal := batchPromoDiscount(subtotal, 10, &minAfter); refusal != PromoCodeBelowMinimum {
		t.Fatalf("7200 after sale and code under a 7201 guard = %q; want %s", refusal, PromoCodeBelowMinimum)
	}
}

func TestPromoBelowMinimum_NamesTheThreshold(t *testing.T) {
	m := int64(3000)
	e := promoBelowMinimum(&m)
	if e.Status != 422 || e.Code != PromoCodeBelowMinimum || e.Details["min_order_after_discount_minor"] != int64(3000) || e.Message == "" {
		t.Fatalf("refusal = %+v", e)
	}
}
