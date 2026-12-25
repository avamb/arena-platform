package hfeed

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// The quote charges the price the feed shows for the same sales.
func TestPriceQuotedShopItemsUsesActiveSale(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	product, variant := uuid.New(), uuid.New()
	percent, fixed := int16(15), int64(500)
	sale := func(kind, state string, end time.Duration) shop.Sale {
		start, until := now.Add(-2*time.Hour), now.Add(end)
		s := shop.Sale{ID: uuid.New(), State: state, SaleInput: shop.SaleInput{DiscountKind: kind, StartsAt: &start, EndsAt: &until}}
		if kind == "percent" {
			s.Scope, s.Percent = "all", &percent
		} else {
			s.Scope = "selected"
			s.Items = []shop.SaleItem{{ProductID: product, VariantID: &variant, PriceMinor: &fixed}}
		}
		return s
	}
	for _, tt := range []struct {
		name    string
		regular int64
		sales   []shop.Sale
		want    int64 // 0: refused as too large
	}{
		{"no sale", 700, nil, 1400},
		{"percent", 700, []shop.Sale{sale("percent", "published", time.Hour)}, 1190},
		{"fixed price", 700, []shop.Sale{sale("fixed_price", "published", time.Hour)}, 1000},
		{"lowest of two", 700, []shop.Sale{sale("percent", "published", time.Hour), sale("fixed_price", "published", time.Hour)}, 1000},
		{"ended", 700, []shop.Sale{sale("percent", "published", -time.Hour)}, 1400},
		{"stopped", 700, []shop.Sale{sale("percent", "stopped", time.Hour)}, 1400},
		{"regular price too large", math.MaxInt64, nil, 0},
		{"sale price too large", math.MaxInt64, []shop.Sale{sale("percent", "published", time.Hour)}, 0},
		{"only the regular price too large", math.MaxInt64, []shop.Sale{sale("fixed_price", "published", time.Hour)}, 1000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := priceQuotedShopItems(hcheckout.PricingBreakdown{Total: 2500, Currency: "ILS"}, now.Add(48*time.Hour), now, 10,
				[]shop.LinkedItem{{VariantID: variant, Qty: 2}},
				map[uuid.UUID]gen.EventShopOfferRow{product: {ProductID: product, MaxPerOrder: 6}},
				map[uuid.UUID]gen.ShopVariantRow{variant: {ID: variant, ProductID: product, PriceMinor: tt.regular}},
				shop.SalePricing{ServerNow: now, Sales: tt.sales})
			if tt.want == 0 {
				if e, ok := shop.AsError(err); !ok || e.Status != http.StatusUnprocessableEntity || e.Code != "shop.invalid_items" {
					t.Fatalf("got %+v, %v; want shop.invalid_items", got, err)
				}
				return
			}
			if err != nil || got.ShopTotal != tt.want || got.Total != 2500+tt.want {
				t.Fatalf("quote = %+v, %v; want shop total %d", got, err, tt.want)
			}
		})
	}
}
