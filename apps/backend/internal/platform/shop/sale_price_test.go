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
	v.PriceMinor = 1
	if got := PriceAt(v, []Sale{percentage}, now); got.PriceMinor != 1 || got.Sale != nil {
		t.Fatalf("percent sale at minimum price = %+v; want ordinary price of 1", got)
	}
	v.PriceMinor = 2
	percent = 90
	if got := PriceAt(v, []Sale{percentage}, now); got.PriceMinor != 1 || got.Sale == nil {
		t.Fatalf("discounted price at minimum = %+v; want sale price of 1", got)
	}
}

func TestSalePricingMaxAge(t *testing.T) {
	now := time.Now()
	start := now.Add(12*time.Second + 900*time.Millisecond)
	end := now.Add(time.Minute)
	earlier := now.Add(time.Second)
	pricing := SalePricing{ServerNow: now, Sales: []Sale{
		{State: "published", SaleInput: SaleInput{StartsAt: &start, EndsAt: &end}},
		{State: "stopped", SaleInput: SaleInput{StartsAt: &earlier, EndsAt: &start}},
	}}
	if got := pricing.NextPriceChangeAt(); got == nil || !got.Equal(start) {
		t.Fatalf("boundary = %v; want %v", got, start)
	}
	if got := pricing.MaxAge(0); got != 12 {
		t.Fatalf("cache age = %d; want 12", got)
	}
	pricing.ServerNow = end.Add(-500 * time.Millisecond)
	if got := pricing.MaxAge(700 * time.Millisecond); got != 0 {
		t.Fatalf("cache age immediately before end = %d; want 0", got)
	}
	pricing.ServerNow = end
	if got := pricing.NextPriceChangeAt(); got != nil {
		t.Fatalf("boundary at end = %v; want none", got)
	}
}

func TestSalePricingAnnouncement(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour)
	near := now.Add(time.Hour)
	far := now.Add(2 * time.Hour)
	active := Sale{
		ID: uuid.New(), State: "published", CreatedAt: start,
		SaleInput: SaleInput{StartsAt: &start, EndsAt: &near, ShowCountdown: true},
	}
	later, tie, silent, finished, upcoming, stopped := active, active, active, active, active, active
	later.ID, later.EndsAt = uuid.New(), &far
	tie.ID, tie.CreatedAt = uuid.New(), now
	silent.ShowCountdown = false
	finished.EndsAt = &now
	upcoming.StartsAt, upcoming.EndsAt = &near, &far
	stopped.State = "stopped"

	pricing := SalePricing{ServerNow: now, Sales: []Sale{silent, finished, upcoming, stopped}}
	if got := pricing.Announcement(); got != nil {
		t.Fatalf("announcement = %v, want none", got)
	}
	pricing.Sales = append(pricing.Sales, later, tie, active)
	if got := pricing.Announcement(); got == nil || got.ID != active.ID {
		t.Fatalf("announcement = %v, want the earlier sale ending at %v", got, near)
	}
}
