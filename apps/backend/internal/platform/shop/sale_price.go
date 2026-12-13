package shop

import (
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

type SaleItem struct {
	ProductID  uuid.UUID  `json:"product_id"`
	VariantID  *uuid.UUID `json:"variant_id"`
	PriceMinor *int64     `json:"price_minor"`
}

type SaleInput struct {
	Title            string     `json:"title"`
	DiscountKind     string     `json:"discount_kind"`
	Percent          *int16     `json:"percent"`
	Scope            string     `json:"scope"`
	StartsAt         *time.Time `json:"starts_at"`
	EndsAt           *time.Time `json:"ends_at"`
	ShowCountdown    bool       `json:"show_countdown"`
	BadgeText        string     `json:"badge_text"`
	PageSlug         *string    `json:"page_slug"`
	PageTitle        string     `json:"page_title"`
	PageBody         string     `json:"page_body"`
	PageImageMediaID *uuid.UUID `json:"page_image_media_id"`
	Items            []SaleItem `json:"items"`
}

type Sale struct {
	SaleInput
	ID        uuid.UUID  `json:"id"`
	OrgID     uuid.UUID  `json:"org_id"`
	State     string     `json:"state"`
	Status    string     `json:"status"`
	Version   int        `json:"version"`
	CreatedBy *uuid.UUID `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	StoppedAt *time.Time `json:"stopped_at"`
	itemIndex map[uuid.UUID]SaleItem
}

func (s Sale) statusAt(now time.Time) string {
	if s.State != "published" {
		return s.State
	}
	if s.StartsAt == nil || s.EndsAt == nil || !now.Before(*s.EndsAt) {
		return "ended"
	}
	if now.Before(*s.StartsAt) {
		return "upcoming"
	}
	return "active"
}

func (s Sale) match(v gen.ShopVariantRow) (SaleItem, bool) {
	if s.Scope == "all" {
		return SaleItem{}, true
	}
	if s.itemIndex != nil {
		id := v.ProductID
		if s.DiscountKind == "fixed_price" {
			id = v.ID
		}
		item, ok := s.itemIndex[id]
		return item, ok && item.ProductID == v.ProductID
	}
	for _, item := range s.Items {
		if item.ProductID == v.ProductID && (item.VariantID == nil || *item.VariantID == v.ID) {
			return item, true
		}
	}
	return SaleItem{}, false
}

func (s *Sale) indexItems() {
	if len(s.Items) == 0 {
		return
	}
	s.itemIndex = make(map[uuid.UUID]SaleItem, len(s.Items))
	for _, item := range s.Items {
		id := item.ProductID
		if item.VariantID != nil {
			id = *item.VariantID
		}
		s.itemIndex[id] = item
	}
}

func (s Sale) offer(regular int64, item SaleItem) int64 {
	switch s.DiscountKind {
	case "percent":
		if s.Percent != nil && *s.Percent >= 1 && *s.Percent <= 90 {
			factor := 100 - int64(*s.Percent)
			return max(1, regular/100*factor+regular%100*factor/100)
		}
	case "fixed_price":
		if item.PriceMinor != nil && *item.PriceMinor >= 0 {
			return *item.PriceMinor
		}
	}
	return regular
}

type SalePrice struct {
	PriceMinor int64
	Sale       *Sale
}

// PriceAt prices an active variant at the supplied database time. A sale
// which gives no reduction leaves the variant's ordinary price and metadata.
func PriceAt(variant gen.ShopVariantRow, sales []Sale, now time.Time) SalePrice {
	price := SalePrice{PriceMinor: variant.PriceMinor}
	for i := range sales {
		sale := &sales[i]
		if sale.statusAt(now) != "active" {
			continue
		}
		item, match := sale.match(variant)
		if !match {
			continue
		}
		offer := sale.offer(variant.PriceMinor, item)
		if offer < price.PriceMinor || (offer == price.PriceMinor && price.Sale != nil && saleEarlier(sale, price.Sale)) {
			price = SalePrice{PriceMinor: offer, Sale: sale}
		}
	}
	return price
}

func saleEarlier(a, b *Sale) bool {
	if a.CreatedAt.Equal(b.CreatedAt) {
		return a.ID.String() < b.ID.String()
	}
	return a.CreatedAt.Before(b.CreatedAt)
}

func (s Sale) Badge() string {
	if s.BadgeText != "" {
		return s.BadgeText
	}
	if s.Percent != nil {
		return fmt.Sprintf("−%d %%", *s.Percent)
	}
	return "Sale"
}

type SalePricing struct {
	ServerNow time.Time
	Sales     []Sale
}

// Announcement returns the active countdown sale that ends first.
func (p SalePricing) Announcement() *Sale {
	var next *Sale
	for i := range p.Sales {
		sale := &p.Sales[i]
		if !sale.ShowCountdown || sale.statusAt(p.ServerNow) != "active" {
			continue
		}
		if next == nil || sale.EndsAt.Before(*next.EndsAt) ||
			(sale.EndsAt.Equal(*next.EndsAt) && saleEarlier(sale, next)) {
			next = sale
		}
	}
	return next
}

// NextPriceChangeAt returns the nearest future start or end of a published sale.
func (p SalePricing) NextPriceChangeAt() *time.Time {
	var next *time.Time
	for _, sale := range p.Sales {
		if sale.State != "published" {
			continue
		}
		for _, boundary := range []*time.Time{sale.StartsAt, sale.EndsAt} {
			if boundary != nil && boundary.After(p.ServerNow) && (next == nil || boundary.Before(*next)) {
				next = boundary
			}
		}
	}
	return next
}

// MaxAge returns whole seconds to the next published price boundary, capped
// at the storefront's default lifetime.
func (p SalePricing) MaxAge(elapsed time.Duration) int {
	age := 30 * time.Second
	if next := p.NextPriceChangeAt(); next != nil {
		age = min(age, max(0, next.Sub(p.ServerNow)-elapsed))
	}
	return int(age / time.Second)
}
