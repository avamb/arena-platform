package shop

import (
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestPriceAt(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	end := now.Add(time.Hour)
	v := gen.ShopVariantRow{ID: uuid.New(), ProductID: uuid.New(), PriceMinor: 8990}
	percent := int16(15)
	percentage := Sale{
		ID: uuid.New(), State: "published", CreatedAt: now,
		SaleInput: SaleInput{DiscountKind: "percent", Scope: "all", StartsAt: &now, EndsAt: &end, Percent: &percent},
	}
	fixedPrice := int64(7000)
	fixed := Sale{
		ID: uuid.New(), State: "published", CreatedAt: now.Add(time.Second),
		SaleInput: SaleInput{
			DiscountKind: "fixed_price", Scope: "selected", StartsAt: &now, EndsAt: &end,
			Items: []SaleItem{{ProductID: v.ProductID, VariantID: &v.ID, PriceMinor: &fixedPrice}},
		},
	}
	highPrice, equalPrice, freePrice := int64(9000), int64(7641), int64(0)
	withPrice := func(price *int64) Sale {
		copy := fixed
		copy.Items = []SaleItem{{ProductID: v.ProductID, VariantID: &v.ID, PriceMinor: price}}
		copy.indexItems()
		return copy
	}
	draft, stopped := percentage, percentage
	draft.State, stopped.State = "draft", "stopped"
	for _, tt := range []struct {
		name   string
		at     time.Time
		sales  []Sale
		want   int64
		winner uuid.UUID
	}{
		{"before start", now.Add(-time.Nanosecond), []Sale{percentage}, 8990, uuid.Nil},
		{"start and floor", now, []Sale{percentage}, 7641, percentage.ID},
		{"just before end", end.Add(-time.Nanosecond), []Sale{percentage}, 7641, percentage.ID},
		{"end", end, []Sale{percentage}, 8990, uuid.Nil},
		{"draft and stopped", now, []Sale{draft, stopped}, 8990, uuid.Nil},
		{"lower fixed price wins", now, []Sale{percentage, fixed}, 7000, fixed.ID},
		{"higher fixed price ignored", now, []Sale{withPrice(&highPrice)}, 8990, uuid.Nil},
		{"tie goes to earlier sale", now, []Sale{withPrice(&equalPrice), percentage}, 7641, percentage.ID},
		{"zero fixed price", now, []Sale{withPrice(&freePrice)}, 0, fixed.ID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := PriceAt(v, tt.sales, tt.at)
			winner := uuid.Nil
			if got.Sale != nil {
				winner = got.Sale.ID
			}
			if got.PriceMinor != tt.want || winner != tt.winner {
				t.Fatalf("got price %d and sale %s; want %d and %s", got.PriceMinor, winner, tt.want, tt.winner)
			}
		})
	}
	v.PriceMinor = math.MaxInt64
	if got := PriceAt(v, []Sale{percentage}, now).PriceMinor; got != 7839866231326559435 {
		t.Fatalf("price at int64 limit = %d", got)
	}
}

func TestSalePricingMaxAge(t *testing.T) {
	now := time.Now()
	start := now.Add(12*time.Second + 900*time.Millisecond)
	end := now.Add(time.Minute)
	pricing := SalePricing{ServerNow: now, Sales: []Sale{{SaleInput: SaleInput{StartsAt: &start, EndsAt: &end}}}}
	if got := pricing.MaxAge(0); got != 12 {
		t.Fatalf("cache age = %d; want 12", got)
	}
	pricing.ServerNow = end.Add(-500 * time.Millisecond)
	if got := pricing.MaxAge(700 * time.Millisecond); got != 0 {
		t.Fatalf("cache age immediately before end = %d; want 0", got)
	}
}
