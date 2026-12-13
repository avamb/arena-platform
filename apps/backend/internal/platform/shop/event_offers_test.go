package shop

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func intp(v int) *int { return &v }

func TestNormalizeEventOffers_DefaultsAndOrder(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	got, err := NormalizeEventOffers([]EventOfferInput{
		{ProductID: a},
		{ProductID: b, MaxPerOrder: intp(2), CutoffMinutes: intp(0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ProductID != a || got[0].Position != 0 || got[0].MaxPerOrder != 6 || got[0].CutoffMinutes != 1440 {
		t.Fatalf("first offer: %+v", got)
	}
	if got[1].ProductID != b || got[1].Position != 1 || got[1].MaxPerOrder != 2 || got[1].CutoffMinutes != 0 {
		t.Fatalf("second offer: %+v", got[1])
	}
	empty, err := NormalizeEventOffers(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty list: %v %v", empty, err)
	}
}

func TestNormalizeEventOffers_Refusals(t *testing.T) {
	a := uuid.New()
	many := make([]EventOfferInput, MaxEventOffers+1)
	for i := range many {
		many[i] = EventOfferInput{ProductID: uuid.New()}
	}
	cases := []struct {
		name string
		in   []EventOfferInput
		code string
	}{
		{"too many", many, "event_shop.too_many_offers"},
		{"duplicate", []EventOfferInput{{ProductID: a}, {ProductID: a}}, "event_shop.duplicate_product"},
		{"nil product", []EventOfferInput{{}}, "event_shop.invalid_offer"},
		{"max 0", []EventOfferInput{{ProductID: a, MaxPerOrder: intp(0)}}, "event_shop.invalid_max_per_order"},
		{"max 100", []EventOfferInput{{ProductID: a, MaxPerOrder: intp(100)}}, "event_shop.invalid_max_per_order"},
		{"cutoff negative", []EventOfferInput{{ProductID: a, CutoffMinutes: intp(-1)}}, "event_shop.invalid_cutoff"},
		{"cutoff above 30 days", []EventOfferInput{{ProductID: a, CutoffMinutes: intp(43201)}}, "event_shop.invalid_cutoff"},
	}
	for _, c := range cases {
		_, err := NormalizeEventOffers(c.in)
		e, ok := AsError(err)
		if !ok || e.Code != c.code || e.Status != 422 {
			t.Errorf("%s: %v, want 422 %s", c.name, err, c.code)
		}
	}
	if _, err := NormalizeEventOffers(many[:MaxEventOffers]); err != nil {
		t.Errorf("exactly %d offers: %v", MaxEventOffers, err)
	}
}

func TestEventOffersVersion(t *testing.T) {
	if got := EventOffersVersion(0, nil); got != "0.0" {
		t.Errorf("empty list version %q", got)
	}
	at := time.Date(2026, 12, 11, 10, 0, 0, 123456000, time.UTC)
	v := EventOffersVersion(3, &at)
	if v != "3."+strconv.FormatInt(at.UnixMicro(), 10) {
		t.Errorf("version %q", v)
	}
	later := at.Add(time.Microsecond)
	if EventOffersVersion(3, &later) == v || EventOffersVersion(2, &at) == v {
		t.Error("a different count or stamp must give a different version")
	}
	for _, in := range []string{v, `"` + v + `"`, ` W/"` + v + `" `} {
		if NormalizeVersion(in) != v {
			t.Errorf("NormalizeVersion(%q) = %q", in, NormalizeVersion(in))
		}
	}
	if NormalizeVersion(`""`) != "" {
		t.Error("an empty quoted ETag is no version")
	}
}

func TestOfferUnsellableReason(t *testing.T) {
	active := gen.ShopProductRow{Status: ProductActive, Kind: KindPhysical}
	inStock := []gen.ShopVariantRow{{TrackStock: true, Stock: 3}}
	untracked := []gen.ShopVariantRow{{TrackStock: false}}
	empty := []gen.ShopVariantRow{{TrackStock: true, Stock: 2, Held: 2}}
	deleted := active
	now := time.Now()
	deleted.DeletedAt = &now
	cases := []struct {
		name                      string
		module, enabled, currency bool
		p                         gen.ShopProductRow
		v                         []gen.ShopVariantRow
		want                      string
	}{
		{"sellable", true, true, true, active, inStock, ""},
		{"untracked stock sells", true, true, true, active, untracked, ""},
		{"module first", false, false, false, gen.ShopProductRow{Status: ProductArchived}, nil, OfferModuleClosed},
		{"shop closed", true, false, true, active, inStock, OfferShopDisabled},
		{"currency", true, true, false, active, inStock, OfferCurrencyMismatch},
		{"archived", true, true, true, gen.ShopProductRow{Status: ProductArchived, Kind: KindPhysical}, inStock, OfferProductArchived},
		{"draft", true, true, true, gen.ShopProductRow{Status: ProductDraft, Kind: KindPhysical}, inStock, OfferProductArchived},
		{"deleted", true, true, true, deleted, inStock, OfferProductArchived},
		{"digital", true, true, true, gen.ShopProductRow{Status: ProductActive, Kind: KindDigital}, untracked, OfferProductNotPhysical},
		{"held out", true, true, true, active, empty, OfferOutOfStock},
		{"no variants", true, true, true, active, nil, OfferOutOfStock},
	}
	for _, c := range cases {
		if got := OfferUnsellableReason(c.module, c.enabled, c.currency, c.p, c.v); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCurrenciesMatch(t *testing.T) {
	if !CurrenciesMatch("EUR", nil) || !CurrenciesMatch("EUR", []string{"EUR", "eur"}) {
		t.Error("same currency must match")
	}
	if CurrenciesMatch("EUR", []string{"EUR", "ILS"}) {
		t.Error("a second currency must not match")
	}
}

func TestFeedAvailableAndOrderUntil(t *testing.T) {
	if FeedAvailable(gen.ShopVariantRow{TrackStock: true, Stock: 50}) != 10 {
		t.Error("stock above the cap shows the cap")
	}
	if FeedAvailable(gen.ShopVariantRow{TrackStock: true, Stock: 4, Held: 1}) != 3 {
		t.Error("stock below the cap shows itself")
	}
	if FeedAvailable(gen.ShopVariantRow{}) != 10 {
		t.Error("untracked stock shows the cap")
	}
	start := time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC)
	if got := OfferOrderUntil(start, 1440); !got.Equal(start.Add(-24 * time.Hour)) {
		t.Errorf("order until %v", got)
	}
}

func TestPlainSummary(t *testing.T) {
	p := gen.ShopProductRow{BodyHTML: "<p>Red   wine</p><p>from &amp; the <b>hills</b></p>"}
	if got := PlainSummary(p); got != "Red wine from & the hills" {
		t.Errorf("summary %q", got)
	}
	seo := "Short line"
	p.SEODescription = &seo
	if PlainSummary(p) != seo {
		t.Error("the SEO description wins")
	}
	long := gen.ShopProductRow{BodyHTML: strings.Repeat("слово ", 100)}
	got := PlainSummary(long)
	if n := len([]rune(got)); n > MaxSummaryLen || !strings.HasSuffix(got, "…") {
		t.Errorf("long summary %d runes %q", n, got)
	}
}
