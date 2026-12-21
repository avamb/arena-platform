//go:build integration

package shop

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// TestAttributionIntegration_StoredWithTheOrder places storefront orders
// through PlaceOrder and reads shop_orders.attribution back: the cleaned
// labels are stored, an unknown key and ref are not, and a broken object
// still places the order with '{}'.
func TestAttributionIntegration_StoredWithTheOrder(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	q := gen.New(pool)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	org, err := q.InsertOrganization(ctx, "Attribution "+suffix, "attr-"+suffix, "IL", "en", 1200)
	if err != nil {
		t.Fatalf("InsertOrganization: %v", err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("fixture exec %.60q: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM worker_jobs WHERE payload->>'order_id' IN (SELECT id::text FROM shop_orders WHERE org_id = $1)`,
			`DELETE FROM outbox_events WHERE aggregate_type = 'shop_order' AND aggregate_id IN (SELECT id::text FROM shop_orders WHERE org_id = $1)`,
			`DELETE FROM shop_stock_moves WHERE org_id = $1`,
			`DELETE FROM shop_order_items WHERE order_id IN (SELECT id FROM shop_orders WHERE org_id = $1)`,
			`DELETE FROM shop_orders WHERE org_id = $1`,
			`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`,
			`DELETE FROM shop_products WHERE org_id = $1`,
			`DELETE FROM shop_settings WHERE org_id = $1`,
			`DELETE FROM org_module_periods WHERE org_id = $1`,
			`DELETE FROM customer_org_links WHERE org_id = $1`,
			`DELETE FROM organizations WHERE id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, org.ID); err != nil {
				t.Logf("cleanup %.50q: %v", sql, err)
			}
		}
	})
	exec(`INSERT INTO org_module_periods (org_id, module, starts_on, reason)
	      VALUES ($1, 'shop', (now() - interval '1 month')::date, 'attribution test fixture')`, org.ID)
	exec(`INSERT INTO shop_settings (org_id, currency, country_iso2, enabled) VALUES ($1, 'ILS', 'IL', true)`, org.ID)
	product := uuid.New()
	exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, 'Mug', 'active', 'physical')`,
		product, org.ID, "mug-"+suffix)
	var variant uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO shop_variants (product_id, title, price_minor, stock, track_stock)
		VALUES ($1, 'Default Title', 2500, 100, true) RETURNING id`, product).Scan(&variant); err != nil {
		t.Fatalf("insert variant: %v", err)
	}

	svc := New(pool, nil)
	now := time.Now().UTC()
	place := func(name string, raw string) map[string]any {
		t.Helper()
		in := CheckoutInput{
			OrgID: org.ID, Items: []CheckoutItem{{VariantID: variant, Qty: 1}},
			Buyer:   Buyer{Name: "Dana", Email: name + "-" + suffix + "@example.com"},
			Ship:    Address{Address1: "Herzl 1", City: "Haifa", Postal: "3100000", Country: "IL"},
			HoldFor: 30 * time.Minute, Now: now,
		}
		if raw != "" {
			in.Attribution = json.RawMessage(raw)
		}
		placed, err := svc.PlaceOrder(ctx, in)
		if err != nil {
			t.Fatalf("%s: PlaceOrder: %v", name, err)
		}
		stored, err := q.GetShopOrderAttribution(ctx, placed.Order.ID, org.ID)
		if err != nil {
			t.Fatalf("%s: read attribution: %v", name, err)
		}
		var m map[string]any
		if err := json.Unmarshal(stored, &m); err != nil {
			t.Fatalf("%s: stored attribution %s: %v", name, stored, err)
		}
		return m
	}

	full := place("full", `{"ref":"abc1234","utm_source":"facebook","utm_medium":"cpc","utm_campaign":"winter",
		"utm_content":"v1","utm_term":"wine","placement":"feed","campaign_id":"111","adset_id":"222","ad_id":"333",
		"surprise":"x","first":{"utm_source":"google","utm_campaign":"autumn","landed_at":"`+now.Add(-48*time.Hour).Format(time.RFC3339)+`"}}`)
	want := map[string]string{"utm_source": "facebook", "utm_medium": "cpc", "utm_campaign": "winter", "utm_content": "v1",
		"utm_term": "wine", "placement": "feed", "campaign_id": "111", "adset_id": "222", "ad_id": "333"}
	for k, v := range want {
		if full[k] != v {
			t.Errorf("full: %s = %v, want %q (stored %v)", k, full[k], v, full)
		}
	}
	if _, ok := full["landed_at"]; !ok {
		t.Errorf("full: landed_at missing: %v", full)
	}
	for _, k := range []string{"ref", "surprise"} {
		if _, ok := full[k]; ok {
			t.Errorf("full: key %q must not be stored: %v", k, full)
		}
	}
	first, ok := full["first"].(map[string]any)
	if !ok || first["utm_source"] != "google" || first["utm_campaign"] != "autumn" {
		t.Errorf("full: first touch = %v", full["first"])
	}

	for name, raw := range map[string]string{
		"none":     "",
		"null":     `null`,
		"string":   `"utm_source=facebook"`,
		"number":   `42`,
		"array":    `[1,2,3]`,
		"badtypes": `{"utm_source":{"x":1},"utm_campaign":7,"landed_at":true}`,
		"badchars": `{"utm_source":"<script>"}`,
		"tooold":   `{"utm_source":"facebook","landed_at":"2020-01-01T00:00:00Z"}`,
		"refonly":  `{"ref":"abc1234"}`,
	} {
		if m := place(name, raw); len(m) != 0 {
			t.Errorf("%s: stored %v, want {}", name, m)
		}
	}
}
