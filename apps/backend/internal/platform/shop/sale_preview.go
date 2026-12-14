package shop

import (
	"context"

	"github.com/google/uuid"
)

type SalePreviewLine struct {
	ProductID         uuid.UUID `json:"product_id"`
	VariantID         uuid.UUID `json:"variant_id"`
	RegularPriceMinor int64     `json:"regular_price_minor"`
	PriceMinor        int64     `json:"price_minor"`
	Warnings          []string  `json:"warnings"`
}

func (s *Service) PreviewSale(ctx context.Context, orgID, id uuid.UUID) ([]SalePreviewLine, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	sales, err := readSales(ctx, s.db, orgID, "s.id = $2 OR s.state = 'published'", id)
	if err != nil {
		return nil, err
	}
	var sale *Sale
	for i := range sales.Sales {
		if sales.Sales[i].ID == id {
			sale = &sales.Sales[i]
			break
		}
	}
	if sale == nil {
		return nil, ErrSaleNotFound
	}
	products, err := s.ListProducts(ctx, orgID, "")
	if err != nil {
		return nil, err
	}
	overlaps := make([]Sale, 0)
	for _, other := range sales.Sales {
		if other.ID != id && sale.StartsAt != nil && sale.EndsAt != nil &&
			other.StartsAt.Before(*sale.EndsAt) && sale.StartsAt.Before(*other.EndsAt) {
			overlaps = append(overlaps, other)
		}
	}
	lines := make([]SalePreviewLine, 0)
	for _, product := range products {
		if sale.Scope == "all" && product.Status != ProductActive {
			continue
		}
		for _, variant := range product.Variants {
			item, match := sale.match(variant)
			if !match {
				continue
			}
			offer := sale.offer(variant.PriceMinor, item)
			line := SalePreviewLine{
				ProductID: product.ID, VariantID: variant.ID, RegularPriceMinor: variant.PriceMinor,
				PriceMinor: min(offer, variant.PriceMinor), Warnings: []string{},
			}
			if product.Status != ProductActive {
				line.Warnings = append(line.Warnings, "product_inactive")
			}
			if sale.DiscountKind == "fixed_price" && offer >= variant.PriceMinor {
				line.Warnings = append(line.Warnings, "fixed_price_not_lower")
			}
			for _, other := range overlaps {
				if _, matches := other.match(variant); matches && product.Status == ProductActive {
					line.Warnings = append(line.Warnings, "overlap")
					break
				}
			}
			lines = append(lines, line)
		}
	}
	return lines, nil
}
