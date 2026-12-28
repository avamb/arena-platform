//go:build integration

package httpserver

// shop_funnel_integration_test.go: the sales funnel of the merchandise shop
// through the real router (only Stripe is stubbed):
//
//	POST /v1/public/shop/{org_slug}/funnel           the storefront's beacon
//	GET  /v1/organizations/{org_id}/shop/funnel      the organizer's read
//
//	DATABASE_URL=... go test -tags integration -p 1 ./apps/backend/internal/platform/httpserver/ -run TestShopFunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hsalesfunnel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hshop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
)

const shopFunnelIP = "203.0.113.77"

func (f *shopFixture) funnelBeacon(slug, body, ip, ua string) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/public/shop/"+slug+"/funnel", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", ua)
	req.RemoteAddr = ip + ":4000"
	rec := httptest.NewRecorder()
	f.srv.router.ServeHTTP(rec, req)
	if rec.Header().Get("Cache-Control") != "no-store" {
		f.t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	return rec.Code, rec.Body.String()
}

// counted sends a beacon to shop A from a browser and wants 204.
func (f *shopFixture) counted(body, ip string) {
	f.t.Helper()
	if code, raw := f.funnelBeacon(f.orgASlug, body, ip, funnelBrowserUA); code != http.StatusNoContent || raw != "" {
		f.t.Fatalf("beacon %s = %d %s; want an empty 204", body, code, raw)
	}
}

// funnelCounters maps "step|product or -|source|campaign" to "hits/suspect".
func (f *shopFixture) funnelCounters() map[string]string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT d.step || '|' || COALESCE(p.slug, '-') || '|' || d.utm_source || '|' || d.utm_campaign,
		d.hits::text || '/' || d.suspect_hits::text
		FROM shop_funnel_daily d LEFT JOIN shop_products p ON p.id = d.product_id WHERE d.org_id = $1`, f.orgA)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			f.t.Fatal(err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *shopFixture) wantCounters(what string, want map[string]string) {
	f.t.Helper()
	if got := f.funnelCounters(); fmt.Sprint(got) != fmt.Sprint(want) {
		f.t.Errorf("%s: counters\n got %v\nwant %v", what, got, want)
	}
}

// funnelProduct adds an active product and returns its id, slug and variant.
func (f *shopFixture) funnelProduct(slug, status string) (product, variant uuid.UUID) {
	f.t.Helper()
	product, variant = uuid.New(), uuid.New()
	f.exec(`INSERT INTO shop_products (id, org_id, slug, title, status) VALUES ($1, $2, $3, $4, $5)`,
		product, f.orgA, slug, "Title "+slug, status)
	f.exec(`INSERT INTO shop_variants (id, product_id, price_minor, stock) VALUES ($1, $2, 1000, 10)`, variant, product)
	return product, variant
}

func (f *shopFixture) readShopFunnel(query string) hsalesfunnel.ShopResponse {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, f.orgPath(f.orgA, "/funnel"+query), nil)
	req.Header.Set("Authorization", "Bearer "+f.ownerA)
	rec := httptest.NewRecorder()
	f.srv.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		f.t.Fatalf("GET shop funnel%s = %d %s", query, rec.Code, rec.Body)
	}
	var out hsalesfunnel.ShopResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// shopCounts prints the counts of the steps, "-" for null.
func shopCounts(steps []hsalesfunnel.Step) string {
	var out []string
	for _, s := range steps {
		if s.Count == nil {
			out = append(out, "-")
			continue
		}
		out = append(out, fmt.Sprint(*s.Count))
	}
	return strings.Join(out, " ")
}

func shopSourceOf(t *testing.T, r hsalesfunnel.ShopResponse, source, campaign string) hsalesfunnel.ShopSource {
	t.Helper()
	for _, s := range r.Sources {
		if s.UTMSource == source && s.UTMCampaign == campaign {
			return s
		}
	}
	t.Fatalf("no source %s|%s in %+v", source, campaign, r.Sources)
	return hsalesfunnel.ShopSource{}
}

func TestShopFunnel_BeaconCountsVisitorsAndProducts(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(1000, 10)
	f.exec(`UPDATE shop_settings SET timezone = 'UTC' WHERE org_id = $1`, f.orgA)
	f.funnelProduct("red", "active")
	f.funnelProduct("blue", "active")
	f.funnelProduct("hidden", "draft")

	f.counted(`{"step":"shop_view","utm_source":"ig","utm_campaign":"spring","future_field":{"a":1}}`, shopFunnelIP)
	f.counted(`{"step":"shop_view","utm_source":"ig","utm_campaign":"spring"}`, shopFunnelIP) // the same visitor again
	f.counted(`{"step":"product_view","product_slug":"red"}`, shopFunnelIP)
	f.counted(`{"step":"product_view","product_slug":"RED"}`, shopFunnelIP)
	f.counted(`{"step":"product_view","product_slug":"blue"}`, shopFunnelIP) // another product, the same person
	f.counted(`{"step":"add_to_cart"}`, shopFunnelIP)                        // no product named: the step only
	f.counted(`{"step":"add_to_cart","product_slug":"red"}`, shopFunnelIP)   // the step is counted already
	f.counted(`{"step":"checkout_open","product_slug":"red"}`, shopFunnelIP)
	f.counted(`{"step":"shop_view","utm_source":"ig","utm_campaign":"spring"}`, "203.0.113.78") // another visitor
	if code, raw := f.funnelBeacon(f.orgASlug, `{"step":"product_view","product_slug":"red"}`, shopFunnelIP, funnelBotUA); code != http.StatusNoContent {
		t.Fatalf("bot beacon = %d %s", code, raw)
	}
	want := map[string]string{
		"shop_view|-|ig|spring": "2/0",
		"product_view|-||":      "1/1",
		"product_view|red||":    "1/1",
		"product_view|blue||":   "1/0",
		"add_to_cart|-||":       "1/0",
		"add_to_cart|red||":     "1/0",
		"checkout_open|-||":     "1/0",
	}
	f.wantCounters("counted", want)

	// Not counted, and the answer does not tell.
	for _, body := range []string{
		`{"step":"product_view"}`,
		`{"step":"product_view","product_slug":"nope"}`,
		`{"step":"product_view","product_slug":"hidden"}`,
		`{"step":"product_view","product_slug":"a\u0000b"}`,
		`{"step":"paid"}`, `{"step":"view"}`, `{}`,
	} {
		f.counted(body, "203.0.113.90")
	}
	if code, _ := f.funnelBeacon("no-such-shop", `{"step":"shop_view"}`, "203.0.113.90", funnelBrowserUA); code != http.StatusNoContent {
		t.Errorf("unknown shop = %d; want 204", code)
	}
	for _, body := range []string{`{nope`, `[]`, ``, `{"step":7}`, `{"step":"shop_view","x":"` + strings.Repeat("a", 3000) + `"}`} {
		if code, raw := f.funnelBeacon(f.orgASlug, body, "203.0.113.90", funnelBrowserUA); code != http.StatusBadRequest || !strings.Contains(raw, "shop_funnel.invalid_body") {
			t.Errorf("body %.40q = %d %s; want 400 shop_funnel.invalid_body", body, code, raw)
		}
	}
	// A closed storefront and an ended module.
	f.exec(`UPDATE shop_settings SET enabled = false WHERE org_id = $1`, f.orgA)
	f.counted(`{"step":"shop_view"}`, "203.0.113.90")
	f.exec(`UPDATE shop_settings SET enabled = true WHERE org_id = $1`, f.orgA)
	f.exec(`UPDATE org_module_periods SET ends_on = current_date - 5 WHERE org_id = $1`, f.orgA)
	f.counted(`{"step":"shop_view"}`, "203.0.113.90")
	f.exec(`UPDATE org_module_periods SET ends_on = NULL WHERE org_id = $1`, f.orgA)
	f.wantCounters("after the uncounted beacons", want)

	// The refused beacons did not use up the visitor's count.
	f.counted(`{"step":"shop_view"}`, "203.0.113.90")
	want["shop_view|-||"] = "1/0"
	f.wantCounters("open again", want)

	// Nothing about a person is stored: the whole row is these columns.
	var columns string
	if err := f.pool.QueryRow(context.Background(), `SELECT string_agg(column_name, ',' ORDER BY ordinal_position)
		FROM information_schema.columns WHERE table_name = 'shop_funnel_daily'`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns != "org_id,product_id,product_key,day,step,utm_source,utm_campaign,hits,suspect_hits" {
		t.Errorf("columns = %s", columns)
	}
	// The day is the shop's own.
	var ok bool
	if err := f.pool.QueryRow(context.Background(), `SELECT bool_and(d.day = (now() AT TIME ZONE s.timezone)::date)
		FROM shop_funnel_daily d JOIN shop_settings s ON s.org_id = d.org_id WHERE d.org_id = $1`, f.orgA).Scan(&ok); err != nil || !ok {
		t.Errorf("the day is the shop's = %v (%v)", ok, err)
	}
}

func TestShopFunnel_UTMPairCapFoldsBothRows(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(1000, 10)
	f.exec(`UPDATE shop_settings SET timezone = 'UTC' WHERE org_id = $1`, f.orgA)
	f.funnelProduct("red", "active")
	f.exec(`INSERT INTO shop_funnel_daily (org_id, day, step, utm_source, utm_campaign, hits)
		SELECT $1, (now() AT TIME ZONE (SELECT timezone FROM shop_settings WHERE org_id = $1))::date, 'shop_view', 's' || n, 'c', 1
		FROM generate_series(1, 200) n`, f.orgA)
	f.counted(`{"step":"product_view","product_slug":"red","utm_source":"brand-new","utm_campaign":"x"}`, shopFunnelIP)
	f.counted(`{"step":"product_view","product_slug":"red","utm_source":"s7","utm_campaign":"c"}`, shopFunnelIP)
	got := f.funnelCounters()
	for k, want := range map[string]string{
		"product_view|-||": "1/0", "product_view|red||": "1/0", "product_view|-|s7|c": "1/0", "product_view|red|s7|c": "1/0",
		"product_view|-|brand-new|x": "",
	} {
		if got[k] != want {
			t.Errorf("%s = %q; want %q", k, got[k], want)
		}
	}
}

// failingExecDB reads like the pool and refuses writes while down is set.
type failingExecDB struct {
	*pgxpool.Pool
	down bool
}

func (d *failingExecDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if d.down {
		return pgconn.CommandTag{}, errors.New("down")
	}
	return d.Pool.Exec(ctx, sql, args...)
}

func TestShopFunnel_FailedWriteIsNotRemembered(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(1000, 10)
	f.funnelProduct("red", "active")
	db := &failingExecDB{Pool: f.pool, down: true}
	var dedupe salesfunnel.Deduper
	h := hshop.New(hshop.Options{Service: f.srv.shopService(), FunnelQueries: gen.New(db), FunnelDedupe: &dedupe})
	r := chi.NewRouter()
	r.Post("/s/{org_slug}/funnel", h.HandlePublicFunnel)
	send := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/s/"+f.orgASlug+"/funnel", strings.NewReader(`{"step":"product_view","product_slug":"red"}`)))
		return rec
	}
	if rec := send(); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "shop_funnel.unavailable") {
		t.Fatalf("failed write = %d %s; want 503", rec.Code, rec.Body)
	}
	db.down = false
	if rec := send(); rec.Code != http.StatusNoContent {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body)
	}
	// No User-Agent: a probable bot, in both rows.
	f.wantCounters("after the retry", map[string]string{"product_view|-||": "0/1", "product_view|red||": "0/1"})
}

// shopFunnelOrder is one row of shop_orders written directly. The foreign keys
// are off for the insert, so an order sold with tickets or by a subscription
// can name rows that do not exist.
type shopFunnelOrder struct {
	origin, source, status, email, attribution string
	total, refunded                            int64
	page                                       bool // has a payment page
	created                                    time.Time
	variants                                   []uuid.UUID
}

func (f *shopFixture) funnelOrder(o shopFunnelOrder) {
	f.t.Helper()
	ctx := context.Background()
	if o.origin == "" {
		o.origin = "shop"
	}
	if o.source == "" {
		o.source = "web"
	}
	if o.attribution == "" {
		o.attribution = "{}"
	}
	if o.created.IsZero() {
		o.created = time.Now()
	}
	some := func(yes bool) *uuid.UUID {
		if !yes {
			return nil
		}
		id := uuid.New()
		return &id
	}
	delivery := "shipping"
	if strings.HasPrefix(o.origin, "ticket_") {
		delivery = "pickup"
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		f.t.Fatal(err)
	}
	id := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO shop_orders (id, org_id, order_token, status, buyer_email, currency, subtotal, total, refunded_minor,
			source, origin, delivery_kind, checkout_session_id, ticket_order_id, pickup_session_id, subscription_cycle_id,
			payment_intent_id, attribution, created_at)
		VALUES ($1, $2, $3, $4, $5, 'ILS', $6, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::jsonb, $17)`,
		id, f.orgA, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), o.status, o.email, o.total, o.refunded,
		o.source, o.origin, delivery, some(o.origin == "ticket_cart"), some(o.origin == "ticket_topup"), some(delivery == "pickup"),
		some(o.origin == "subscription"), some(o.page), o.attribution, o.created); err != nil {
		f.t.Fatalf("funnel order %+v: %v", o, err)
	}
	for i, v := range o.variants {
		if _, err := tx.Exec(ctx, `INSERT INTO shop_order_items (order_id, variant_id, product_title, qty, unit_price_minor, total_minor, ordinal)
			VALUES ($1, $2, 'x', 2, 0, 0, $3)`, id, v, i); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
}

func TestShopFunnel_ReadCountsStorefrontOrdersOnly(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(1000, 10)
	red, redV := f.funnelProduct("red", "active")
	_, blueV := f.funnelProduct("blue", "active")
	redV2 := uuid.New()
	f.exec(`INSERT INTO shop_variants (id, product_id, price_minor, stock) VALUES ($1, $2, 1000, 10)`, redV2, red)

	ticketFunnel := func() string {
		code, body, _ := f.do(http.MethodGet, "/v1/organizations/"+f.orgA.String()+"/funnel", f.ownerA, "")
		if code != http.StatusOK {
			t.Fatalf("ticket funnel = %d %v", code, body)
		}
		return fmt.Sprint(body)
	}
	before := ticketFunnel()

	const camp = `{"utm_source":"facebook","utm_campaign":"111"}`
	touch := func(firstAge time.Duration) string {
		now := time.Now().UTC()
		return fmt.Sprintf(`{"utm_source":"facebook","utm_medium":"fbclid","landed_at":%q,"first":{"utm_source":"ig","utm_campaign":"first","landed_at":%q}}`,
			now.Format(time.RFC3339), now.Add(-firstAge).Format(time.RFC3339))
	}
	// One buyer: an expired attempt, then two paid orders, one partly refunded.
	f.funnelOrder(shopFunnelOrder{status: "expired", email: "Ann@example.test", total: 5000, page: true, attribution: camp, variants: []uuid.UUID{blueV}})
	f.funnelOrder(shopFunnelOrder{status: "partially_refunded", email: "ann@example.test ", total: 5000, refunded: 1500, page: true, attribution: camp, variants: []uuid.UUID{redV, redV2}})
	f.funnelOrder(shopFunnelOrder{status: "shipped", email: "ann@example.test", total: 700, page: true, variants: []uuid.UUID{redV, blueV}})
	// A page that could not be opened: cancelled without a payment.
	f.funnelOrder(shopFunnelOrder{status: "cancelled", email: "bob@example.test", total: 9999, variants: []uuid.UUID{blueV}})
	// A free order is paid without a payment page, a refunded one earned nothing.
	f.funnelOrder(shopFunnelOrder{status: "paid", email: "cat@example.test", attribution: touch(89 * 24 * time.Hour)})
	f.funnelOrder(shopFunnelOrder{status: "refunded", email: "dan@example.test", total: 300, refunded: 300, page: true, attribution: touch(91 * 24 * time.Hour)})
	// Two orders that name nobody are two buyers.
	f.funnelOrder(shopFunnelOrder{status: "pending_payment", total: 1, page: true})
	f.funnelOrder(shopFunnelOrder{status: "manual_review", total: 1, page: true})
	// Not the storefront's.
	for _, o := range []shopFunnelOrder{{source: "shopify"}, {origin: "subscription"}, {origin: "ticket_cart"}, {origin: "ticket_topup"}} {
		o.status, o.email, o.total, o.page, o.attribution, o.variants = "paid", "eve@example.test", 111111, true, camp, []uuid.UUID{redV}
		f.funnelOrder(o)
	}

	// A deleted product keeps its name in the list.
	f.exec(`UPDATE shop_products SET deleted_at = now() WHERE id = $1`, red)

	// Before any beacon: the orders are there, the browser steps are unknown.
	r := f.readShopFunnel("")
	if got := shopCounts(r.Steps); got != "- - - - 6 5 3" {
		t.Errorf("steps without beacons = %s; want - - - - 6 5 3", got)
	}
	if r.BrowserSince != nil || r.TrafficSummary != nil || r.Steps[4].ShareOfPrevious != nil {
		t.Errorf("browser_since %v traffic %v share %v; want nulls", r.BrowserSince, r.TrafficSummary, r.Steps[4].ShareOfPrevious)
	}
	if r.PaidOrders != 4 || len(r.Revenue) != 1 || r.Revenue[0] != (hsalesfunnel.Money{Currency: "ILS", AmountMinor: 3500 + 700}) {
		t.Errorf("paid orders %d revenue %v; want 4 and 4200 ILS", r.PaidOrders, r.Revenue)
	}
	for _, c := range []struct {
		source, campaign, steps string
		orders                  int64
	}{
		{"facebook", "111", "- - - - 1 1 1", 1},
		{"ig", "first", "- - - - 1 1 1", 1}, // the first touch is recent enough
		{"facebook", "", "- - - - 1 1 1", 1},
		{"", "", "- - - - 4 3 1", 1},
	} {
		s := shopSourceOf(t, r, c.source, c.campaign)
		if shopCounts(s.Steps) != c.steps || s.PaidOrders != c.orders {
			t.Errorf("source %s|%s = %s, %d orders; want %s, %d", c.source, c.campaign, shopCounts(s.Steps), s.PaidOrders, c.steps, c.orders)
		}
	}
	if len(r.Products) != 2 || r.Products[0].Slug != "red" || r.Products[0].Title != "Title red" || r.Products[0].Paid != 2 ||
		r.Products[1].Paid != 1 || r.Products[0].ProductView != nil || r.Products[0].AddToCart != nil {
		t.Errorf("products = %+v; want red 2, blue 1, no browser counts", r.Products)
	}

	// Beacons today: the default window started before them.
	f.counted(`{"step":"shop_view","utm_source":"facebook","utm_campaign":"111"}`, shopFunnelIP)
	f.counted(`{"step":"product_view","product_slug":"blue"}`, shopFunnelIP)
	f.counted(`{"step":"checkout_open"}`, shopFunnelIP)
	r = f.readShopFunnel("")
	if got := shopCounts(r.Steps); got != "1 1 0 1 6 5 3" {
		t.Errorf("steps = %s; want 1 1 0 1 6 5 3 (the product's own row is not a step)", got)
	}
	if r.BrowserSince == nil || *r.BrowserSince != r.To || r.Steps[4].ShareOfPrevious != nil || r.Steps[1].ShareOfPrevious == nil {
		t.Errorf("partial window: since %v, shares %v %v", r.BrowserSince, r.Steps[1].ShareOfPrevious, r.Steps[4].ShareOfPrevious)
	}
	if r.TrafficSummary == nil || r.TrafficSummary.AdViews != 1 {
		t.Errorf("traffic = %+v", r.TrafficSummary)
	}
	if len(r.Products) != 2 || r.Products[0].Slug != "blue" || *r.Products[0].ProductView != 1 || *r.Products[0].AddToCart != 0 {
		t.Errorf("products = %+v; want blue first with one view", r.Products)
	}
	// Today alone is fully counted: the order step has its share again.
	if r = f.readShopFunnel("?from=" + r.To); r.Steps[4].ShareOfPrevious != nil || r.Steps[0].Count == nil {
		t.Errorf("the launch day: order share = %v; want null, the counters started during it", r.Steps[4].ShareOfPrevious)
	}

	if after := ticketFunnel(); after != before {
		t.Errorf("the ticket funnel changed:\nbefore %s\nafter  %s", before, after)
	}
}

func TestShopFunnel_DaysAreTheShopsAndHistoryIsNull(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(1000, 10)
	f.exec(`UPDATE shop_settings SET timezone = 'Pacific/Kiritimati' WHERE org_id = $1`, f.orgA) // UTC+14
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// 10 March on the shop's clock runs from 9 March 10:00 UTC for a day.
	for i, created := range []string{"2026-03-09T09:59:59Z", "2026-03-09T10:00:00Z", "2026-03-10T09:59:59Z", "2026-03-10T10:00:00Z"} {
		f.funnelOrder(shopFunnelOrder{status: "paid", email: fmt.Sprintf("b%d@example.test", i), total: 100, page: true, created: at(created)})
	}
	f.counted(`{"step":"shop_view"}`, shopFunnelIP)
	r := f.readShopFunnel("?from=2026-03-10&to=2026-03-10")
	if r.Timezone != "Pacific/Kiritimati" || shopCounts(r.Steps) != "- - - - 2 2 2" || r.PaidOrders != 2 {
		t.Errorf("window before the launch = %s %s, %d orders; want the two orders of that day and null browser steps", r.Timezone, shopCounts(r.Steps), r.PaidOrders)
	}
	if r.BrowserSince == nil || r.TrafficSummary != nil {
		t.Errorf("since %v traffic %v; want a day and null", r.BrowserSince, r.TrafficSummary)
	}
	// The same buyer on two days of the shop is two, on one day one.
	f.funnelOrder(shopFunnelOrder{status: "paid", email: "b0@example.test", total: 100, page: true, created: at("2026-03-09T12:00:00Z")})
	f.funnelOrder(shopFunnelOrder{status: "paid", email: "b1@example.test", total: 100, page: true, created: at("2026-03-09T12:00:00Z")})
	if r = f.readShopFunnel("?from=2026-03-09&to=2026-03-11"); shopCounts(r.Steps) != "- - - - 5 5 5" || r.PaidOrders != 6 {
		t.Errorf("three days = %s, %d orders; want 5 buyers and 6 orders", shopCounts(r.Steps), r.PaidOrders)
	}
	for query, want := range map[string]string{
		"?from=yesterday":                "funnel.invalid_date",
		"?from=2026-03-02&to=2026-03-01": "funnel.invalid_range",
		"?from=2024-01-01&to=2026-03-01": "funnel.range_too_long",
	} {
		if code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgA, "/funnel"+query), f.ownerA, ""); code != http.StatusBadRequest || shopErrCode(body) != want {
			t.Errorf("%s = %d %v; want 400 %s", query, code, body, want)
		}
	}
	// A shop that never saved a zone uses its country's, as its sales do.
	f.exec(`UPDATE shop_settings SET timezone = NULL, country_iso2 = 'IL' WHERE org_id = $1`, f.orgA)
	if r = f.readShopFunnel(""); r.Timezone != "Asia/Jerusalem" {
		t.Errorf("zone of a shop without one = %s; want Asia/Jerusalem", r.Timezone)
	}
}

// The real checkout: payment_open needs a payment page that was opened.
func TestShopFunnel_RealCheckout(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 50)
	f.stripe.refundMu.Lock()
	f.stripe.failHostedCreates = 1
	f.stripe.refundMu.Unlock()
	if code, body := f.checkout(variant, 1); code != http.StatusServiceUnavailable {
		t.Fatalf("checkout with a broken provider = %d %v; want 503", code, body)
	}
	if got := shopCounts(f.readShopFunnel("").Steps); got != "- - - - 1 0 0" {
		t.Errorf("after a failed page = %s; want - - - - 1 0 0", got)
	}
	code, body := f.checkout(variant, 1)
	if code != http.StatusCreated {
		t.Fatalf("checkout = %d %v", code, body)
	}
	if got := shopCounts(f.readShopFunnel("").Steps); got != "- - - - 2 1 0" {
		t.Errorf("after the page opened = %s; want - - - - 2 1 0", got)
	}
	f.pay(body["order_token"].(string))
	r := f.readShopFunnel("")
	if got := shopCounts(r.Steps); got != "- - - - 2 1 1" || r.PaidOrders != 1 || r.Revenue[0].AmountMinor != 4500+5000 {
		t.Errorf("after the payment = %s, %d orders, %v", got, r.PaidOrders, r.Revenue)
	}
	if len(r.Products) != 1 || r.Products[0].Paid != 1 {
		t.Errorf("products = %+v", r.Products)
	}
}

func TestShopFunnel_Access(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(1000, 10)
	ctx := context.Background()
	get := func(org uuid.UUID, token string) (int, string) {
		code, body, _ := f.do(http.MethodGet, f.orgPath(org, "/funnel"), token, "")
		return code, shopErrCode(body)
	}
	for name, token := range map[string]string{"the owner of another organization": f.ownerB, "a key of another organization": f.keyB} {
		if code, _ := get(f.orgA, token); code != http.StatusForbidden && code != http.StatusNotFound {
			t.Errorf("%s = %d; want a refusal", name, code)
		}
		if code, _ := get(f.orgB, token); code != http.StatusOK {
			t.Errorf("%s in its own organization = %d; want 200", name, code)
		}
	}
	if code, _ := get(f.orgA, ""); code != http.StatusUnauthorized {
		t.Errorf("no sign-in = %d; want 401", code)
	}
	// A member whose role has no shop.read, and a key without the scope.
	u, err := f.q.InsertUser(ctx, "shop-agent-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	f.users = append(f.users, u.ID)
	if _, err := f.q.InsertMembership(ctx, u.ID, f.orgA, "agent"); err != nil {
		t.Fatal(err)
	}
	agent, _, err := auth.IssueJWT("integration-test-secret-32-bytes!!", u.ID, nil, nil, "arena-api", "arena-api", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := apikeys.Issue(ctx, apikeys.NewStoreFromQueries(f.q), apikeys.IssueInput{
		OrgID: f.orgA, Name: "funnel-" + uuid.NewString()[:6], Scopes: []string{"report.read"}, CreatedBy: u.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"a member without shop.read": agent, "a key without shop.read": key} {
		if code, _ := get(f.orgA, token); code != http.StatusForbidden {
			t.Errorf("%s = %d; want 403", name, code)
		}
	}
	// Without the module there is no shop, even with a paid order.
	f.funnelOrder(shopFunnelOrder{status: "paid", email: "a@example.test", total: 100, page: true})
	f.exec(`UPDATE org_module_periods SET ends_on = current_date - 5 WHERE org_id = $1`, f.orgA)
	if code, errCode := get(f.orgA, f.ownerA); code != http.StatusNotFound || errCode != "shop.module_not_enabled" {
		t.Errorf("module off = %d %s; want 404 shop.module_not_enabled", code, errCode)
	}
}
