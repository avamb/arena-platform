package shop

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSaleRequiresEndDate(t *testing.T) {
	start := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	percent := int16(15)
	in := SaleInput{Title: "Holiday sale", DiscountKind: "percent", Scope: "all", StartsAt: &start, Percent: &percent}
	err, ok := normalizeSale(&in, false).(*Error)
	if !ok || err.Details["field"] != "ends_at" {
		t.Fatalf("normalizing a sale without an end returned %v, want ends_at error", err)
	}
	end := start.Add(time.Hour)
	in.EndsAt = &end
	if err := normalizeSale(&in, false); err != nil {
		t.Fatalf("normalizing a sale with a valid end: %v", err)
	}
}

func TestActiveSaleTargetChanges(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	first, second, third := uuid.New(), uuid.New(), uuid.New()
	before := Sale{Status: "active", SaleInput: SaleInput{
		StartsAt: &start, EndsAt: &end, Scope: "selected", DiscountKind: "percent",
		Items: []SaleItem{{ProductID: first}, {ProductID: second}},
	}}
	for _, tt := range []struct {
		name string
		ids  []uuid.UUID
		want error
	}{
		{"reorder selected products", []uuid.UUID{second, first}, nil},
		{"remove a selected product", []uuid.UUID{first}, nil},
		{"replace a selected product without growing the list", []uuid.UUID{first, third}, errSaleExpansion},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := before.SaleInput
			after.Items = make([]SaleItem, 0, len(tt.ids))
			for _, id := range tt.ids {
				after.Items = append(after.Items, SaleItem{ProductID: id})
			}
			if got := saleUpdateAllowed(before, after, now, false); got != tt.want {
				t.Errorf("update error = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestActiveSaleFixedPriceChanges(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	start, end := now.Add(-time.Hour), now.Add(time.Hour)
	product, first, second := uuid.New(), uuid.New(), uuid.New()
	items := func(a, b int64) []SaleItem {
		return []SaleItem{
			{ProductID: product, VariantID: &first, PriceMinor: &a},
			{ProductID: product, VariantID: &second, PriceMinor: &b},
		}
	}
	before := Sale{Status: "active", SaleInput: SaleInput{
		StartsAt: &start, EndsAt: &end, Scope: "selected", DiscountKind: "fixed_price",
		Items: items(1500, 1700),
	}}
	for _, tt := range []struct {
		name      string
		items     []SaleItem
		confirmed bool
		want      error
	}{
		{"keep prices", items(1500, 1700), false, nil},
		{"raise a price", items(1600, 1700), false, nil},
		{"lower one price while raising another", items(1600, 1699), false, errSaleExpansion},
		{"lower a price with confirmation", items(1400, 1700), true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := before.SaleInput
			after.Items = tt.items
			if got := saleUpdateAllowed(before, after, now, tt.confirmed); got != tt.want {
				t.Errorf("update error = %v, want %v", got, tt.want)
			}
		})
	}
}
