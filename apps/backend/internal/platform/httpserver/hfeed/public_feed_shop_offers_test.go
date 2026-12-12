package hfeed

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestBuildPublicShopOffers(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	soon := feedShopSession{ID: uuid.New(), StartAt: now.Add(2 * time.Hour), OnSale: true}
	later := feedShopSession{ID: uuid.New(), StartAt: now.Add(72 * time.Hour), OnSale: true}
	closed := feedShopSession{ID: uuid.New(), StartAt: now.Add(96 * time.Hour), OnSale: false}
	media := uuid.New()
	offer := func(cutoff int32, variants ...gen.ShopVariantRow) shop.FeedOffer {
		o := shop.FeedOffer{Product: gen.ShopProductRow{Title: "Wine", BodyHTML: "<p>Red</p>"}, Variants: variants}
		o.ProductID, o.CutoffMinutes, o.MaxPerOrder = uuid.New(), cutoff, 6
		o.Images = []gen.ShopProductImageRow{{MediaID: media}}
		return o
	}
	plenty := gen.ShopVariantRow{ID: uuid.New(), Title: "0.75", PriceMinor: 2500, TrackStock: true, Stock: 40}
	none := gen.ShopVariantRow{ID: uuid.New(), Title: "1.5", TrackStock: true, Stock: 1, Held: 1}

	block := shop.FeedOffersBlock{Currency: "EUR", Offers: []shop.FeedOffer{
		offer(1440, plenty, none), // only "later" is before its cutoff
		offer(0, none),            // no stock left
	}}
	got := buildPublicShopOffers(block, []feedShopSession{soon, later, closed}, now, func(id uuid.UUID) string { return "/v1/media-files/" + id.String() })
	if got == nil || len(got.Items) != 1 {
		t.Fatalf("items: %+v", got)
	}
	it := got.Items[0]
	if len(it.Variants) != 1 || it.Variants[0].Available != 10 || it.Variants[0].PriceMinor != 2500 {
		t.Errorf("variants %+v", it.Variants)
	}
	if len(it.Sessions) != 1 || it.Sessions[0].SessionID != later.ID.String() ||
		it.Sessions[0].OrderUntil != later.StartAt.Add(-24*time.Hour).Format(time.RFC3339) {
		t.Errorf("sessions %+v", it.Sessions)
	}
	if it.Description != "Red" || it.ImageURL == nil || it.MaxPerOrder != 6 {
		t.Errorf("item %+v", it)
	}

	if buildPublicShopOffers(shop.FeedOffersBlock{Offers: []shop.FeedOffer{offer(1440, plenty)}}, []feedShopSession{soon, closed}, now, nil) != nil {
		t.Error("an item with no session before its cutoff leaves the block null")
	}
}

func TestWithWidth(t *testing.T) {
	if got := withWidth("https://api.example/v1/media-files/x?expires=1&sig=a", 640); got != "https://api.example/v1/media-files/x?expires=1&sig=a&w=640" {
		t.Errorf("signed url %q", got)
	}
	if got := withWidth("/v1/media-files/x", 640); got != "/v1/media-files/x?w=640" {
		t.Errorf("relative url %q", got)
	}
	if got := withWidth("https://bucket.s3.example/k?X-Amz=1", 640); got != "https://bucket.s3.example/k?X-Amz=1" {
		t.Errorf("external url %q", got)
	}
}
