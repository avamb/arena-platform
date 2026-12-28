//go:build integration

package conversions

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

// TestConversions_ShopOrders_LiveDB drives the shop order path on the real SQL:
// which paid orders queue one Meta delivery and which none, the send to a stub
// Graph server, the emptied context, and the purge that keeps shop rows.
func TestConversions_ShopOrders_LiveDB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	orgID, product, variant := uuid.New(), uuid.New(), uuid.New()
	nonce := orgID.String()[:8]
	defer func() {
		for _, sql := range []string{
			`DELETE FROM shop_orders WHERE org_id = $1`,
			`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`,
			`DELETE FROM shop_products WHERE org_id = $1`,
			`DELETE FROM organizations WHERE id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, orgID); err != nil {
				t.Logf("cleanup %q: %v", sql, err)
			}
		}
	}()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("fixture %q: %v", sql, err)
		}
	}
	exec(`INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`, orgID, "Shop Conv "+nonce, "shopconv-"+nonce)
	exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, 'Mug', 'active', 'physical')`, product, orgID, "mug-"+nonce)
	exec(`INSERT INTO shop_variants (id, product_id, title, price_minor) VALUES ($1, $2, 'Default Title', 2525)`, variant, product)

	const bc = `{"fbp":"fb.1.1.2","client_ip":"203.0.113.9","user_agent":"UA","page_url":"https://shop.test/checkout"}`
	order := func(source string, total int64, stored string, consent *bool) uuid.UUID {
		t.Helper()
		id := uuid.New()
		exec(`INSERT INTO shop_orders (id, org_id, order_token, status, buyer_name, buyer_email, buyer_phone, currency,
		                               subtotal, discount, shipping_fee, total, source, paid_at)
		      VALUES ($1, $2, $3, 'paid', 'Anna Levi', 'anna@example.test', '+972501234567', 'ILS', 5050, 5050 - LEAST($4::bigint, 5050), GREATEST($4 - 5050, 0), $4, $5, now())`,
			id, orgID, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), total, source)
		exec(`INSERT INTO shop_order_items (order_id, variant_id, product_title, qty, unit_price_minor, total_minor, ordinal)
		      VALUES ($1, $2, 'Mug', 2, 2525, 5050, 1)`, id, variant)
		if stored != "" {
			exec(`INSERT INTO shop_order_buyer_contexts (order_id, context, tracking_consent) VALUES ($1, $2::jsonb, $3)`, id, stored, consent)
		}
		return id
	}
	no, yes := false, true
	plain := order("web", 10050, bc, nil)
	granted := order("web", 10050, bc, &yes)
	refused := order("web", 10050, bc, &no)
	noContext := order("web", 10050, "", nil)
	emptied := order("web", 10050, `{}`, nil)
	free := order("web", 0, bc, nil)
	imported := order("shopify", 10050, bc, nil)
	all := []uuid.UUID{plain, granted, refused, noContext, emptied, free, imported}

	// The other origins need rows of other modules; the rule under test only
	// reads the column, so it runs over a temporary copy of the order without
	// the link check (pg_temp comes first in the search path).
	otherOrigins := func() {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE shop_orders ON COMMIT DROP AS SELECT * FROM public.shop_orders WHERE org_id = '`+orgID.String()+`'`); err != nil {
			t.Fatal(err)
		}
		for _, origin := range []string{"ticket_cart", "ticket_topup", "subscription"} {
			if _, err := tx.Exec(ctx, `UPDATE shop_orders SET origin = $2 WHERE id = $1`, plain, origin); err != nil {
				t.Fatalf("%s: %v", origin, err)
			}
			tag, err := tx.Exec(ctx, enqueueShopSQL, plain, false)
			if err != nil {
				t.Fatalf("%s: %v", origin, err)
			}
			if tag.RowsAffected() != 0 {
				t.Errorf("an order of origin %s was queued", origin)
			}
		}
		// The same row as a storefront order is queued: the copy is what was read.
		if _, err := tx.Exec(ctx, `UPDATE shop_orders SET origin = 'shop' WHERE id = $1`, plain); err != nil {
			t.Fatal(err)
		}
		if tag, err := tx.Exec(ctx, enqueueShopSQL, plain, false); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("control: %d rows, %v", tag.RowsAffected(), err)
		}
	}

	store := NewPGStore(pool)
	leg := NewDispatcher(store, slog.Default())
	paid := func(ids ...uuid.UUID) {
		for _, id := range ids {
			_ = leg.Dispatch(ctx, outbox.Event{EventType: EventShopOrderPaid, AggregateType: "shop_order", AggregateID: id.String()})
		}
	}
	queued := func() map[uuid.UUID]int {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT shop_order_id, count(*) FROM conversion_deliveries
			WHERE org_id = $1 AND provider = 'meta' AND kind = 'purchase' GROUP BY 1`, orgID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[uuid.UUID]int{}
		for rows.Next() {
			var id uuid.UUID
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				t.Fatal(err)
			}
			out[id] = n
		}
		return out
	}

	paid(all...)
	if q := queued(); len(q) != 0 {
		t.Fatalf("queued without Meta settings: %v", q)
	}
	exec(`INSERT INTO org_conversion_settings (org_id, meta_pixel_id, meta_capi_token, meta_test_event_code, ga4_measurement_id, ga4_api_secret)
	      VALUES ($1, '1352226752766944', 'meta-token-123', 'TEST1', 'G-ABCD1234', 'ga-secret-123')`, orgID)
	otherOrigins()
	paid(all...)
	paid(all...) // a repeated event queues nothing
	if q := queued(); len(q) != 3 || q[plain] != 1 || q[granted] != 1 || q[refused] != 1 {
		t.Fatalf("queued = %v, want one row for each of %s %s %s", q, plain, granted, refused)
	}
	var ga4 int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM conversion_deliveries WHERE org_id = $1 AND provider = 'ga4'`, orgID).Scan(&ga4); err != nil || ga4 != 0 {
		t.Fatalf("ga4 rows = %d, err %v", ga4, err)
	}

	var mu sync.Mutex
	sent := map[string]map[string]any{}
	graph := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		ev := body["data"].([]any)[0].(map[string]any)
		mu.Lock()
		defer mu.Unlock()
		if _, ok := body["test_event_code"]; ok {
			t.Errorf("test event code sent with %v", ev["event_id"])
		}
		sent[ev["event_id"].(string)] = ev
	}))
	defer graph.Close()
	senders := Senders{Meta: MetaSender{BaseURL: graph.URL}}
	for i := 0; i < 5; i++ {
		if _, err := RunOnce(ctx, store, senders, slog.Default(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	eventID := func(id uuid.UUID) string {
		var n string
		if err := pool.QueryRow(ctx, `SELECT 'order-' || number FROM shop_orders WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for id, contacts := range map[uuid.UUID]bool{plain: false, granted: true} {
		ev := sent[eventID(id)]
		if ev == nil {
			t.Fatalf("no Purchase with event id %s (sent %v)", eventID(id), sent)
		}
		cd := ev["custom_data"].(map[string]any)
		if cd["value"] != 100.5 || cd["currency"] != "ILS" || cd["content_ids"].([]any)[0] != "mug-"+nonce {
			t.Errorf("custom_data = %v", cd)
		}
		ud := ev["user_data"].(map[string]any)
		if _, ok := ud["em"]; ok != contacts {
			t.Errorf("contacts sent = %v, want %v", ok, contacts)
		}
		if ud["fbp"] != "fb.1.1.2" || ud["client_ip_address"] != "203.0.113.9" {
			t.Errorf("user_data = %v", ud)
		}
	}
	if sent[eventID(refused)] != nil {
		t.Error("the order of a buyer who refused tracking was sent")
	}
	state := func(id uuid.UUID) (status, reason, stored string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT d.status, COALESCE(d.last_error, ''), bc.context::text
			FROM conversion_deliveries d JOIN shop_order_buyer_contexts bc ON bc.order_id = d.shop_order_id
			WHERE d.shop_order_id = $1`, id).Scan(&status, &reason, &stored); err != nil {
			t.Fatal(err)
		}
		return
	}
	for id, want := range map[uuid.UUID][2]string{plain: {"sent", ""}, granted: {"sent", ""}, refused: {"skipped", "no_consent"}} {
		status, reason, stored := state(id)
		if status != want[0] || reason != want[1] || stored != "{}" {
			t.Errorf("%s: %s %q context %s, want %v and {}", id, status, reason, stored, want)
		}
	}

	// Old rows: the site-event purge keeps the shop's, the retention empties a
	// context whose order never sent anything.
	exec(`UPDATE conversion_deliveries SET updated_at = now() - interval '90 days' WHERE org_id = $1`, orgID)
	exec(`UPDATE shop_order_buyer_contexts SET created_at = now() - interval '31 days' WHERE order_id = $1`, imported)
	if _, err := RunOnce(ctx, store, senders, slog.Default(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if q := queued(); len(q) != 3 {
		t.Errorf("the purge deleted shop rows: %v left", q)
	}
	for id, want := range map[uuid.UUID]bool{imported: true, free: false} {
		var empty bool
		if err := pool.QueryRow(ctx, `SELECT context = '{}'::jsonb FROM shop_order_buyer_contexts WHERE order_id = $1`, id).Scan(&empty); err != nil || empty != want {
			t.Errorf("context of %s empty = %v (err %v), want %v", id, empty, err, want)
		}
	}
	paid(plain)
	if q := queued(); q[plain] != 1 {
		t.Errorf("a repeated event after the purge: %v", q)
	}

	// The three shapes: a row that mixes them is refused.
	for name, sql := range map[string]string{
		"shop with event":     `INSERT INTO conversion_deliveries (org_id, shop_order_id, provider, event_id) VALUES ($1, $2, 'ga4', 'e')`,
		"shop, not purchase":  `INSERT INTO conversion_deliveries (org_id, shop_order_id, provider, kind) VALUES ($1, $2, 'ga4', 'lead')`,
		"nothing (shop null)": `INSERT INTO conversion_deliveries (org_id, provider, kind) SELECT $1, 'ga4', 'lead' WHERE $2::uuid IS NOT NULL`,
	} {
		if _, err := pool.Exec(ctx, sql, orgID, free); err == nil || !strings.Contains(err.Error(), "conversion_deliveries_shape_chk") {
			t.Errorf("%s: err = %v, want the shape check", name, err)
		}
	}
}
