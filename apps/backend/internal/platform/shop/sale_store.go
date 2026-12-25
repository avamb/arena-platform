package shop

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Keep the clock and the complete set of rules in one statement snapshot.
// The lateral left join also returns the clock for a shop with zero sales.
const saleSelect = `
SELECT now(), s.data
FROM (SELECT 1) clock
LEFT JOIN LATERAL (
    SELECT to_jsonb(s) || jsonb_build_object('items', COALESCE((
        SELECT jsonb_agg(jsonb_build_object('product_id', i.product_id, 'variant_id', i.variant_id,
                                            'price_minor', i.price_minor)
                         ORDER BY i.product_id, i.variant_id)
        FROM shop_sale_items i
        WHERE i.sale_id = s.id
    ), '[]'::jsonb)) AS data, s.created_at, s.id
    FROM shop_sales s
    WHERE s.org_id = $1 AND (`

func readSales(ctx context.Context, db gen.DBTX, orgID uuid.UUID, filter string, args ...any) (SalePricing, error) {
	rows, err := db.Query(ctx, saleSelect+filter+`)
) s ON true
ORDER BY s.created_at DESC, s.id`, append([]any{orgID}, args...)...)
	if err != nil {
		return SalePricing{}, err
	}
	defer rows.Close()
	p := SalePricing{Sales: []Sale{}}
	for rows.Next() {
		var sale *Sale
		if err := rows.Scan(&p.ServerNow, &sale); err != nil {
			return SalePricing{}, err
		}
		if sale != nil {
			sale.Status = sale.statusAt(p.ServerNow)
			sale.indexItems()
			p.Sales = append(p.Sales, *sale)
		}
	}
	return p, rows.Err()
}

func readSale(ctx context.Context, db gen.DBTX, orgID, id uuid.UUID) (Sale, time.Time, error) {
	p, err := readSales(ctx, db, orgID, "s.id = $2", id)
	if err != nil {
		return Sale{}, time.Time{}, err
	}
	if len(p.Sales) == 0 {
		return Sale{}, time.Time{}, ErrSaleNotFound
	}
	return p.Sales[0], p.ServerNow, nil
}

func salePricing(ctx context.Context, db gen.DBTX, orgID uuid.UUID, includeUpcoming bool) (SalePricing, error) {
	return readSales(ctx, db, orgID,
		"s.state = 'published' AND s.ends_at > now() AND ($2 OR s.starts_at <= now())", includeUpcoming)
}

// ActiveSalePricing reads the sales in effect and the database clock for
// PriceAt. Inside a transaction, pass that transaction as db.
func ActiveSalePricing(ctx context.Context, db gen.DBTX, orgID uuid.UUID) (SalePricing, error) {
	return salePricing(ctx, db, orgID, false)
}

func (s *Service) SalePricing(ctx context.Context, orgID uuid.UUID) (SalePricing, error) {
	if err := s.ready(); err != nil {
		return SalePricing{}, err
	}
	return salePricing(ctx, s.db, orgID, true)
}

func (s *Service) GetSale(ctx context.Context, orgID, id uuid.UUID) (Sale, error) {
	if err := s.ready(); err != nil {
		return Sale{}, err
	}
	sale, _, err := readSale(ctx, s.db, orgID, id)
	return sale, err
}

func (s *Service) ListSales(ctx context.Context, orgID uuid.UUID, status string) (SalePricing, error) {
	if err := s.ready(); err != nil {
		return SalePricing{}, err
	}
	switch status {
	case "", "draft", "upcoming", "active", "ended", "stopped":
	default:
		return SalePricing{}, saleInvalid("status", "Use draft, upcoming, active, ended or stopped.")
	}
	return readSales(ctx, s.db, orgID, `
        ($2 = '' OR $2 = CASE
            WHEN s.state <> 'published' THEN s.state
            WHEN now() < s.starts_at THEN 'upcoming'
            WHEN now() < s.ends_at THEN 'active'
            ELSE 'ended' END)`, status)
}

// A public page reads its selection and the other currently applicable sale
// rules together. The sale page uses the same prices as the storefront.
func (s *Service) PublicSale(ctx context.Context, orgID uuid.UUID, slug string) (Sale, SalePricing, error) {
	if err := s.ready(); err != nil {
		return Sale{}, SalePricing{}, err
	}
	slug, ok := NormalizeSlug(slug)
	if !ok {
		return Sale{}, SalePricing{}, ErrSaleNotFound
	}
	p, err := readSales(ctx, s.db, orgID, `
        (s.page_slug = $2 AND s.state IN ('published', 'stopped'))
        OR (s.state = 'published' AND s.ends_at > now())`, slug)
	if err != nil {
		return Sale{}, SalePricing{}, err
	}
	for _, sale := range p.Sales {
		if sale.PageSlug != nil && *sale.PageSlug == slug {
			return sale, p, nil
		}
	}
	return Sale{}, SalePricing{}, ErrSaleNotFound
}

func (s Sale) PageVariants(variants []gen.ShopVariantRow) []gen.ShopVariantRow {
	selected := make([]gen.ShopVariantRow, 0, len(variants))
	for _, v := range variants {
		if _, ok := s.match(v); ok {
			selected = append(selected, v)
		}
	}
	return selected
}

func checkSaleTargets(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, in SaleInput, publish, requireDiscountConfirmation bool) error {
	if in.PageImageMediaID != nil {
		ok, err := gen.New(tx).ShopMediaUsable(ctx, *in.PageImageMediaID, orgID)
		if err != nil {
			return err
		}
		if !ok {
			return saleInvalid("page_image_media_id", "Select a shop image from this organization.")
		}
	}
	if requireDiscountConfirmation && in.Percent != nil && *in.Percent > 50 {
		return errSaleDeepDiscount
	}
	if len(in.Items) == 0 {
		return nil
	}
	var missing, inactive, badPrice, deepDiscount bool
	err := tx.QueryRow(ctx, `
        SELECT bool_or(p.id IS NULL OR (i.variant_id IS NOT NULL AND v.id IS NULL)),
               bool_or(p.status IS DISTINCT FROM 'active'),
               COALESCE(bool_or(i.price_minor >= v.price_minor), false),
               COALESCE(bool_or(i.price_minor < v.price_minor - i.price_minor), false)
        FROM jsonb_to_recordset($2::jsonb) i(product_id uuid, variant_id uuid, price_minor bigint)
        LEFT JOIN shop_products p ON p.org_id = $1 AND p.id = i.product_id AND p.deleted_at IS NULL
        LEFT JOIN shop_variants v ON v.product_id = p.id AND v.id = i.variant_id AND v.deleted_at IS NULL`,
		orgID, in.Items).Scan(&missing, &inactive, &badPrice, &deepDiscount)
	if err != nil {
		return err
	}
	switch {
	case missing:
		return saleInvalid("items", "Select existing products and variants from this organization.")
	case publish && inactive:
		return saleInvalid("items", "Activate the selected products before publishing.")
	case publish && badPrice:
		return saleInvalid("items", "Set each sale price below the regular price.")
	case requireDiscountConfirmation && deepDiscount:
		return errSaleDeepDiscount
	}
	return nil
}

const insertSaleSQL = `
INSERT INTO shop_sales (org_id, title, discount_kind, percent, scope, starts_at, ends_at, show_countdown,
                       badge_text, page_slug, page_title, page_body, page_image_media_id, created_by)
SELECT $1, title, discount_kind, percent, scope, starts_at, ends_at, show_countdown,
       badge_text, page_slug, page_title, page_body, page_image_media_id, $2
FROM jsonb_populate_record(NULL::shop_sales, $3)
RETURNING id`

const updateSaleSQL = `
UPDATE shop_sales s
SET (title, state, discount_kind, percent, scope, starts_at, ends_at, show_countdown,
     badge_text, page_slug, page_title, page_body, page_image_media_id, stopped_at) =
    (n.title, n.state, n.discount_kind, n.percent, n.scope, n.starts_at, n.ends_at, n.show_countdown,
     n.badge_text, n.page_slug, n.page_title, n.page_body, n.page_image_media_id, n.stopped_at),
    version = s.version + 1, updated_at = now()
FROM jsonb_populate_record(NULL::shop_sales, $3) n
WHERE s.org_id = $1 AND s.id = $2`

func replaceSaleItems(ctx context.Context, tx pgx.Tx, sale Sale) error {
	if _, err := tx.Exec(ctx, "DELETE FROM shop_sale_items WHERE sale_id = $1", sale.ID); err != nil {
		return err
	}
	if len(sale.Items) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
        INSERT INTO shop_sale_items (sale_id, product_id, variant_id, price_minor)
        SELECT $1, i.product_id, i.variant_id, i.price_minor
        FROM jsonb_to_recordset($2::jsonb) i(product_id uuid, variant_id uuid, price_minor bigint)`,
		sale.ID, sale.Items)
	return err
}
