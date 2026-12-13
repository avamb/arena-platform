package main

// Fixture of the web twin test of the block "Shop at the event" (spec 71,
// apps/event-center/tests/smoke/live/event-shop-offers.spec.ts).
//
// Connects the shop module for the fixture organization from the first day of
// the previous month with no end, so the organization has the shop today, and
// gives the shop three products with one variant each: two active physical
// ones the spec can offer (a bottle and a bag) and one active digital one the
// picker must not list. The shop's currency is the fixture's (EUR) and its
// storefront stays closed, so the spec also sees the "not selling" line. The call
// is idempotent. Kept apart from main.go so the parallel tasks that extend the
// seed do not collide with it.

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

const (
	shopBottleID  = "fe0000e2-0000-7000-8000-0000000000f1"
	shopBagID     = "fe0000e2-0000-7000-8000-0000000000f2"
	shopDigitalID = "fe0000e2-0000-7000-8000-0000000000f3"
)

type shopFixtureProduct struct {
	id, slug, title, kind string
	priceMinor            int64
	stock                 int
	track                 bool
}

func shopFixtureProducts() []shopFixtureProduct {
	return []shopFixtureProduct{
		{shopBottleID, "e2e-bottle", "E2E Bottle", "physical", 1800, 50, true},
		{shopBagID, "e2e-bag", "E2E Bag", "physical", 900, 20, true},
		{shopDigitalID, "e2e-guide", "E2E Guide", "digital", 500, 0, false},
	}
}

func applyShopOffersFixture(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO org_module_periods (org_id, module, starts_on, reason)
		SELECT $1, 'shop', (date_trunc('month', now() AT TIME ZONE 'UTC') - interval '1 month')::date, 'e2e fixture'
		WHERE NOT EXISTS (SELECT 1 FROM org_module_periods WHERE org_id = $1 AND module = 'shop')`, orgID); err != nil {
		return fmt.Errorf("shop offers fixture module: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO shop_settings (org_id, currency) VALUES ($1, 'EUR') ON CONFLICT (org_id) DO NOTHING`, orgID); err != nil {
		return fmt.Errorf("shop offers fixture settings: %w", err)
	}
	for _, p := range shopFixtureProducts() {
		if _, err := tx.Exec(ctx, `
			INSERT INTO shop_products (id, org_id, slug, title, status, kind)
			VALUES ($1, $2, $3, $4, 'active', $5)
			ON CONFLICT (id) DO NOTHING`, p.id, orgID, p.slug, p.title, p.kind); err != nil {
			return fmt.Errorf("shop offers fixture product %s: %w", p.slug, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO shop_variants (product_id, price_minor, stock, track_stock)
			SELECT $1::uuid, $2, $3, $4
			WHERE NOT EXISTS (SELECT 1 FROM shop_variants WHERE product_id = $1::uuid)`, p.id, p.priceMinor, p.stock, p.track); err != nil {
			return fmt.Errorf("shop offers fixture variant %s: %w", p.slug, err)
		}
	}
	return nil
}
