//go:build integration

package httpserver

// shop_offers_integration_test.go — the goods an event sells with its tickets
// (spec 71 section 5) through the real router and a live database:
// GET|PUT /v1/organizations/{org_id}/events/{event_id}/shop-offers (order,
// defaults, version guard, which products may be offered, currency, who may
// call it, another organization's event) and the shop_offers block of the
// public feed's event detail (when it is shown, which sessions an item lists,
// the stock cap).
//
// Run against a FRESH migrated and seeded database (AGENTS.md CI-Integration
// recipe):
//
//	go test -tags integration -p 1 -run ShopOffer ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/apikeys"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
)

type shopOffersEnv struct {
	*shopFixture
	venue, event uuid.UUID
	soon, later  uuid.UUID // sessions starting in 3 hours and in 3 days
	tokenID      uuid.UUID
	feedToken    string
	product      string // active physical product of A, stock 40
	variant      string
}

// newShopOffersEnv builds on the shop fixture: organization A's shop is open
// (ILS, one product of stock 40), and A has a published event with two ILS
// sessions on sale, published to a feed token of A's channel.
func newShopOffersEnv(t *testing.T) *shopOffersEnv {
	t.Helper()
	e := &shopOffersEnv{shopFixture: newShopFixture(t)}
	e.product, e.variant = e.openShop(2500, 40)
	e.venue, e.event, e.soon, e.later, e.tokenID = uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	suffix := uuid.NewString()[:8]
	e.feedToken = "shop-offers-" + suffix
	t.Cleanup(e.cleanupEvent)
	e.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, $3, 'Asia/Jerusalem')`, e.venue, e.orgA, "Offers Hall "+suffix)
	e.exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, $3, 'published', 'public')`, e.event, e.orgA, "Offers Show "+suffix)
	for _, s := range []struct {
		id    uuid.UUID
		start time.Duration
	}{{e.soon, 3 * time.Hour}, {e.later, 72 * time.Hour}} {
		e.addSession(s.id, time.Now().UTC().Add(s.start).Truncate(time.Minute), "ILS")
	}
	e.exec(`INSERT INTO agent_feed_tokens (id, token, sales_channel_id, label, is_active) VALUES ($1, $2, $3, 'offers', true)`, e.tokenID, e.feedToken, e.channelA)
	e.exec(`INSERT INTO event_publications (event_id, feed_token_id) VALUES ($1, $2)`, e.event, e.tokenID)
	return e
}

func (e *shopOffersEnv) addSession(id uuid.UUID, start time.Time, currency string) {
	e.t.Helper()
	e.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	        VALUES ($1, $2, $3, $4, $4::timestamptz + interval '2 hours', 50, 'scheduled', $5, 'override')`, id, e.event, e.venue, start, currency)
	e.exec(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency, capacity, is_open)
	        VALUES ($1, 'Standing', 'fixed', 9000, $2, 50, true)`, id, currency)
	e.exec(`INSERT INTO inventory_ledger (session_id, tier_id, capacity_total) VALUES ($1, NULL, 50)`, id)
}

func (e *shopOffersEnv) cleanupEvent() {
	c := context.Background()
	sessions := `(SELECT id FROM sessions WHERE event_id = $1)`
	for _, st := range []string{
		`DELETE FROM event_shop_offers WHERE event_id = $1`,
		`DELETE FROM event_publications WHERE event_id = $1`,
		`DELETE FROM inventory_ledger WHERE session_id IN ` + sessions,
		`DELETE FROM ticket_tiers WHERE session_id IN ` + sessions,
		`DELETE FROM sessions WHERE event_id = $1`,
		`DELETE FROM audit_events WHERE resource_id = $1::text`,
		`DELETE FROM events WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(c, st, e.event); err != nil {
			fmt.Printf("shop offers cleanup %q: %v\n", st, err)
		}
	}
	_, _ = e.pool.Exec(c, `DELETE FROM agent_feed_tokens WHERE id = $1`, e.tokenID)
	_, _ = e.pool.Exec(c, `DELETE FROM venues WHERE id = $1`, e.venue)
}

func (e *shopOffersEnv) offersPath(org, event uuid.UUID) string {
	return "/v1/organizations/" + org.String() + "/events/" + event.String() + "/shop-offers"
}

// putOffers sends a PUT with If-Match (ifMatch "" sends none).
func (e *shopOffersEnv) putOffers(token, ifMatch, body string) (int, map[string]any) {
	e.t.Helper()
	return e.putOffersAt(e.offersPath(e.orgA, e.event), token, ifMatch, body)
}

func (e *shopOffersEnv) putOffersAt(path, token, ifMatch, body string) (int, map[string]any) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	rec := httptest.NewRecorder()
	e.srv.router.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *shopOffersEnv) getOffers(token string) (int, map[string]any, http.Header) {
	e.t.Helper()
	return e.do(http.MethodGet, e.offersPath(e.orgA, e.event), token, "")
}

func (e *shopOffersEnv) version() string {
	e.t.Helper()
	code, body, _ := e.getOffers(e.ownerA)
	if code != http.StatusOK {
		e.t.Fatalf("GET offers = %d %v", code, body)
	}
	return body["version"].(string)
}

// replace PUTs the list with the current version and expects 200.
func (e *shopOffersEnv) replace(offers string) map[string]any {
	e.t.Helper()
	code, body := e.putOffers(e.ownerA, `"`+e.version()+`"`, `{"offers":`+offers+`}`)
	if code != http.StatusOK {
		e.t.Fatalf("PUT offers %s = %d %v", offers, code, body)
	}
	return body
}

// insertProduct writes a product of org directly (kind, status) with one
// variant of stock 5 and returns its id.
func (e *shopOffersEnv) insertProduct(org uuid.UUID, kind, status string) uuid.UUID {
	e.t.Helper()
	id := uuid.New()
	e.exec(`INSERT INTO shop_settings (org_id) VALUES ($1) ON CONFLICT DO NOTHING`, org)
	e.exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, 'Direct', $4, $5)`,
		id, org, "direct-"+uuid.NewString()[:8], status, kind)
	e.exec(`INSERT INTO shop_variants (product_id, title, price_minor, stock, track_stock) VALUES ($1, 'Default Title', 1000, 5, $2)`,
		id, kind != "digital")
	return id
}

func (e *shopOffersEnv) offersSnapshot() string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(product_id||':'||position||':'||max_per_order||':'||cutoff_minutes||':'||updated_at, ',' ORDER BY position), '')
		FROM event_shop_offers WHERE event_id = $1`, e.event).Scan(&s); err != nil {
		e.t.Fatalf("offers snapshot: %v", err)
	}
	return s
}

func offersOf(body map[string]any) []map[string]any {
	raw, _ := body["offers"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, o := range raw {
		out = append(out, o.(map[string]any))
	}
	return out
}

func errDetail(body map[string]any, key string) any {
	e, _ := body["error"].(map[string]any)
	d, _ := e["details"].(map[string]any)
	return d[key]
}

func TestShopOffers_GetPutHappyPathAndOrder(t *testing.T) {
	e := newShopOffersEnv(t)

	code, body, h := e.getOffers(e.ownerA)
	if code != http.StatusOK || body["version"] != "0.0" || body["currency"] != "ILS" || len(offersOf(body)) != 0 {
		t.Fatalf("empty GET = %d %v", code, body)
	}
	if h.Get("ETag") != `"0.0"` {
		t.Errorf("ETag %q", h.Get("ETag"))
	}

	// A second product through the API, then the list in the order sent.
	code, p2, _ := e.do(http.MethodPost, e.orgPath(e.orgA, "/products"), e.ownerA,
		`{"title":"Cheese","status":"active","variants":[{"title":"Small","price_minor":1200,"stock":3},{"title":"Big","price_minor":2000,"stock":0}]}`)
	if code != http.StatusCreated {
		t.Fatalf("POST product = %d %v", code, p2)
	}
	second := p2["id"].(string)
	body = e.replace(fmt.Sprintf(`[{"product_id":%q,"max_per_order":3,"cutoff_minutes":60},{"product_id":%q}]`, second, e.product))
	offers := offersOf(body)
	if len(offers) != 2 || offers[0]["product_id"] != second || offers[1]["product_id"] != e.product {
		t.Fatalf("order: %v", body)
	}
	if offers[0]["position"] != float64(0) || offers[0]["max_per_order"] != float64(3) || offers[0]["cutoff_minutes"] != float64(60) {
		t.Errorf("first offer: %v", offers[0])
	}
	if offers[1]["position"] != float64(1) || offers[1]["max_per_order"] != float64(6) || offers[1]["cutoff_minutes"] != float64(1440) {
		t.Errorf("defaults: %v", offers[1])
	}
	for _, o := range offers {
		if o["sellable"] != true || o["unsellable_reason"] != nil {
			t.Errorf("offer should sell: %v", o)
		}
	}
	prod := offers[0]["product"].(map[string]any)
	if prod["title"] != "Cheese" || prod["status"] != "active" || prod["kind"] != "physical" {
		t.Errorf("product: %v", prod)
	}
	vs := offers[0]["variants"].([]any)
	if len(vs) != 2 || vs[0].(map[string]any)["available"] != float64(3) || vs[1].(map[string]any)["available"] != float64(0) ||
		vs[0].(map[string]any)["price_minor"] != float64(1200) {
		t.Errorf("variants: %v", vs)
	}
	v := body["version"].(string)
	if v == "0.0" || v == "" {
		t.Errorf("version after a write: %q", v)
	}
	if again := e.version(); again != v {
		t.Errorf("GET version %q, PUT answered %q", again, v)
	}
	var audits int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE action = 'v1.shop.event_offers.replace' AND resource_id = $1`,
		e.event.String()).Scan(&audits)
	if audits != 1 {
		t.Errorf("audit rows %d, want 1", audits)
	}

	// The body's version works like If-Match, and [] clears the list.
	code, body = e.putOffers(e.ownerA, "", fmt.Sprintf(`{"offers":[],"version":%q}`, v))
	if code != http.StatusOK || len(offersOf(body)) != 0 || body["version"] != "0.0" {
		t.Fatalf("clear with body version = %d %v", code, body)
	}
}

func TestShopOffers_VersionGuard(t *testing.T) {
	e := newShopOffersEnv(t)
	list := fmt.Sprintf(`{"offers":[{"product_id":%q}]}`, e.product)
	code, body := e.putOffers(e.ownerA, "", list)
	if code != http.StatusPreconditionRequired || shopErrCode(body) != "event_shop.version_required" {
		t.Fatalf("no If-Match = %d %v", code, body)
	}
	e.replace(fmt.Sprintf(`[{"product_id":%q}]`, e.product))
	before := e.offersSnapshot()
	code, body = e.putOffers(e.ownerA, `"0.0"`, `{"offers":[]}`)
	if code != http.StatusConflict || shopErrCode(body) != "event_shop.changed" || errDetail(body, "version") != e.version() {
		t.Fatalf("stale If-Match = %d %v", code, body)
	}
	if e.offersSnapshot() != before {
		t.Error("a stale write changed the offers")
	}
}

func TestShopOffers_ProductsAndCurrencyRefused(t *testing.T) {
	e := newShopOffersEnv(t)
	digital := e.insertProduct(e.orgA, "digital", "active")
	archived := e.insertProduct(e.orgA, "physical", "archived")
	draft := e.insertProduct(e.orgA, "physical", "draft")
	foreign := e.insertProduct(e.orgB, "physical", "active")
	for name, id := range map[string]uuid.UUID{"digital": digital, "archived": archived, "draft": draft, "foreign": foreign, "unknown": uuid.New()} {
		code, body := e.putOffers(e.ownerA, `"0.0"`, fmt.Sprintf(`{"offers":[{"product_id":%q},{"product_id":%q}]}`, e.product, id))
		if code != http.StatusUnprocessableEntity || shopErrCode(body) != "event_shop.product_not_allowed" || errDetail(body, "product_id") != id.String() {
			t.Errorf("%s product = %d %v", name, code, body)
		}
	}
	code, body := e.putOffers(e.ownerA, `"0.0"`, fmt.Sprintf(`{"offers":[{"product_id":%q},{"product_id":%q}]}`, e.product, e.product))
	if code != http.StatusUnprocessableEntity || shopErrCode(body) != "event_shop.duplicate_product" {
		t.Errorf("duplicate = %d %v", code, body)
	}
	code, body = e.putOffers(e.ownerA, `"0.0"`, fmt.Sprintf(`{"offers":[{"product_id":%q,"max_per_order":100}]}`, e.product))
	if code != http.StatusUnprocessableEntity || shopErrCode(body) != "event_shop.invalid_max_per_order" {
		t.Errorf("max_per_order 100 = %d %v", code, body)
	}

	// A session in another currency refuses a non-empty list; a cancelled one does not count.
	eur := uuid.New()
	e.addSession(eur, time.Now().UTC().Add(96*time.Hour).Truncate(time.Minute), "EUR")
	code, body = e.putOffers(e.ownerA, `"0.0"`, fmt.Sprintf(`{"offers":[{"product_id":%q}]}`, e.product))
	if code != http.StatusUnprocessableEntity || shopErrCode(body) != "event_shop.currency_mismatch" {
		t.Fatalf("currency mismatch = %d %v", code, body)
	}
	if e.offersSnapshot() != "" {
		t.Error("a refused write changed the offers")
	}
	code, body, _ = e.getOffers(e.ownerA)
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	e.exec(`UPDATE sessions SET status = 'cancelled' WHERE id = $1`, eur)
	e.replace(fmt.Sprintf(`[{"product_id":%q}]`, e.product))
}

func TestShopOffers_PermissionsAndIsolation(t *testing.T) {
	e := newShopOffersEnv(t)
	e.replace(fmt.Sprintf(`[{"product_id":%q}]`, e.product))
	before := e.offersSnapshot()
	ctx := context.Background()

	// An agent of A and API keys of A that miss one of the two permissions.
	agent, err := e.q.InsertUser(ctx, "offers-agent-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	e.users = append(e.users, agent.ID)
	if _, err := e.q.InsertMembership(ctx, agent.ID, e.orgA, "agent"); err != nil {
		t.Fatal(err)
	}
	agentTok, _, err := auth.IssueJWT(e.srv.cfg.JWTSecretStub, agent.ID, nil, nil, "arena-api", "arena-api", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(scopes ...string) string {
		_, raw, err := apikeys.Issue(ctx, apikeys.NewStoreFromQueries(e.q), apikeys.IssueInput{
			OrgID: e.orgA, Name: "offers-" + uuid.NewString()[:6], Scopes: scopes, CreatedBy: agent.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, tok := range map[string]string{
		"agent":             agentTok,
		"key without shop":  issue("event.update"),
		"key without event": issue("shop.read", "shop.manage"),
	} {
		if code, body, _ := e.getOffers(tok); code != http.StatusForbidden {
			t.Errorf("%s GET = %d %v, want 403", name, code, body)
		}
		if code, body := e.putOffers(tok, `"`+e.version()+`"`, `{"offers":[]}`); code != http.StatusForbidden {
			t.Errorf("%s PUT = %d %v, want 403", name, code, body)
		}
	}
	if code, body, _ := e.getOffers(issue("event.update", "shop.read")); code != http.StatusOK {
		t.Errorf("key with both GET = %d %v", code, body)
	}

	// Organization B with A's event under its own path: 404, nothing moves.
	for _, tok := range []string{e.ownerB, e.keyB} {
		path := e.offersPath(e.orgB, e.event)
		if code, body, _ := e.do(http.MethodGet, path, tok, ""); code != http.StatusNotFound && code != http.StatusForbidden {
			t.Errorf("B GET A's event = %d %v", code, body)
		}
		code, body := e.putOffersAt(path, tok, `"`+e.version()+`"`, `{"offers":[]}`)
		if code != http.StatusNotFound && code != http.StatusForbidden {
			t.Errorf("B PUT A's event = %d %v", code, body)
		}
	}
	if code, body, _ := e.do(http.MethodGet, e.offersPath(e.orgB, e.event), e.ownerB, ""); code != http.StatusNotFound || shopErrCode(body) != "event.not_found" {
		t.Errorf("B owner GET A's event = %d %v, want 404 event.not_found", code, body)
	}
	if code, body := e.putOffersAt(e.offersPath(e.orgB, e.event), e.ownerB, `"`+e.version()+`"`, `{"offers":[]}`); code != http.StatusNotFound || shopErrCode(body) != "event.not_found" {
		t.Errorf("B owner PUT A's event = %d %v, want 404 event.not_found", code, body)
	}
	// ...and under A's path B is not a member.
	if code, body, _ := e.do(http.MethodGet, e.offersPath(e.orgA, e.event), e.ownerB, ""); code != http.StatusForbidden {
		t.Errorf("B owner GET under A's path = %d %v, want 403", code, body)
	}
	if after := e.offersSnapshot(); after != before {
		t.Errorf("A's offers moved:\n before %s\n after  %s", before, after)
	}
}

func TestShopOffers_UnsellableReasons(t *testing.T) {
	e := newShopOffersEnv(t)
	e.replace(fmt.Sprintf(`[{"product_id":%q}]`, e.product))
	reason := func() any {
		t.Helper()
		code, body, _ := e.getOffers(e.ownerA)
		if code != http.StatusOK {
			t.Fatalf("GET = %d %v", code, body)
		}
		return offersOf(body)[0]["unsellable_reason"]
	}
	e.exec(`UPDATE shop_variants SET stock = 0 WHERE id = $1`, e.variant)
	if r := reason(); r != "out_of_stock" {
		t.Errorf("no stock: %v", r)
	}
	e.exec(`UPDATE shop_products SET status = 'archived' WHERE id = $1`, e.product)
	if r := reason(); r != "product_archived" {
		t.Errorf("archived: %v", r)
	}
	e.exec(`UPDATE shop_settings SET enabled = false WHERE org_id = $1`, e.orgA)
	if r := reason(); r != "shop_disabled" {
		t.Errorf("shop closed: %v", r)
	}
	e.exec(`DELETE FROM org_module_periods WHERE org_id = $1`, e.orgA)
	if r := reason(); r != "module_closed" {
		t.Errorf("module closed: %v", r)
	}
	code, body := e.putOffers(e.ownerA, `"`+e.version()+`"`, `{"offers":[]}`)
	if code != http.StatusNotFound || shopErrCode(body) != "shop.module_not_enabled" {
		t.Errorf("PUT without the module = %d %v", code, body)
	}
}

// ─── the public feed ────────────────────────────────────────────────────────

func (e *shopOffersEnv) feedBlock() map[string]any {
	e.t.Helper()
	code, body, _ := e.do(http.MethodGet, "/v1/public/feeds/"+e.feedToken+"/events/"+e.event.String(), "", "")
	if code != http.StatusOK {
		e.t.Fatalf("feed event = %d %v", code, body)
	}
	ev := body["event"].(map[string]any)
	if _, present := ev["shop_offers"]; !present {
		e.t.Fatalf("feed event has no shop_offers key: %v", ev)
	}
	block, _ := ev["shop_offers"].(map[string]any)
	return block
}

func TestShopOffers_PublicFeedBlock(t *testing.T) {
	e := newShopOffersEnv(t)
	if b := e.feedBlock(); b != nil {
		t.Fatalf("no offers yet, block %v", b)
	}
	e.replace(fmt.Sprintf(`[{"product_id":%q,"max_per_order":4}]`, e.product))
	e.exec(`UPDATE sales_channels SET provider = 'stripe' WHERE id = $1`, e.channelA)
	if b := e.feedBlock(); b != nil {
		t.Fatalf("stripe channel offers products: %v", b)
	}
	e.exec(`UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, e.channelA)

	b := e.feedBlock()
	if b == nil {
		t.Fatal("block missing with an open shop and stock")
	}
	if b["currency"] != "ILS" || b["age_gate_min_age"] != nil {
		t.Errorf("block head: %v", b)
	}
	items := b["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items %v", items)
	}
	it := items[0].(map[string]any)
	if it["product_id"] != e.product || it["max_per_order"] != float64(4) {
		t.Errorf("item %v", it)
	}
	vs := it["variants"].([]any)
	if len(vs) != 1 || vs[0].(map[string]any)["available"] != float64(10) || vs[0].(map[string]any)["id"] != e.variant {
		t.Errorf("stock 40 must show 10: %v", vs)
	}
	// The session in 3 hours is past the 24-hour cutoff; only the later one is listed.
	ss := it["sessions"].([]any)
	if len(ss) != 1 || ss[0].(map[string]any)["session_id"] != e.later.String() {
		t.Errorf("sessions %v", ss)
	}
	var start time.Time
	_ = e.pool.QueryRow(context.Background(), `SELECT start_at FROM sessions WHERE id = $1`, e.later).Scan(&start)
	if ss[0].(map[string]any)["order_until"] != start.Add(-24*time.Hour).UTC().Format(time.RFC3339) {
		t.Errorf("order_until %v, start %v", ss[0], start)
	}

	e.exec(`UPDATE shop_variants SET stock = 3 WHERE id = $1`, e.variant)
	if vs := e.feedBlock()["items"].([]any)[0].(map[string]any)["variants"].([]any); vs[0].(map[string]any)["available"] != float64(3) {
		t.Errorf("stock 3 shows %v", vs)
	}

	// A cutoff of 30 days passes both sessions: no item, no block.
	e.replace(fmt.Sprintf(`[{"product_id":%q,"cutoff_minutes":43200}]`, e.product))
	if b := e.feedBlock(); b != nil {
		t.Errorf("cutoff passed, block %v", b)
	}
	e.replace(fmt.Sprintf(`[{"product_id":%q,"cutoff_minutes":0}]`, e.product))
	if b := e.feedBlock(); b == nil || len(b["items"].([]any)[0].(map[string]any)["sessions"].([]any)) != 2 {
		t.Errorf("cutoff 0 lists both sessions: %v", b)
	}

	e.exec(`UPDATE shop_variants SET stock = 0 WHERE id = $1`, e.variant)
	if b := e.feedBlock(); b != nil {
		t.Errorf("out of stock, block %v", b)
	}
	e.exec(`UPDATE shop_variants SET stock = 5 WHERE id = $1`, e.variant)

	e.exec(`UPDATE sales_channels SET payment_mode = 'merchant_of_record' WHERE id = $1`, e.channelA)
	if b := e.feedBlock(); b != nil {
		t.Errorf("merchant-of-record channel, block %v", b)
	}
	e.exec(`UPDATE sales_channels SET payment_mode = 'direct_merchant' WHERE id = $1`, e.channelA)

	e.exec(`UPDATE shop_settings SET enabled = false WHERE org_id = $1`, e.orgA)
	if b := e.feedBlock(); b != nil {
		t.Errorf("shop disabled, block %v", b)
	}
	e.exec(`UPDATE shop_settings SET enabled = true, age_gate_min_age = 18 WHERE org_id = $1`, e.orgA)
	if b := e.feedBlock(); b == nil || b["age_gate_min_age"] != float64(18) {
		t.Errorf("age gate: %v", b)
	}

	e.exec(`DELETE FROM org_module_periods WHERE org_id = $1`, e.orgA)
	if b := e.feedBlock(); b != nil {
		t.Errorf("module closed, block %v", b)
	}
}

func TestShopOffersUseStorefrontSalePrice(t *testing.T) {
	e := newShopOffersEnv(t)
	e.replace(fmt.Sprintf(`[{"product_id":%q}]`, e.product))
	// The feed offers goods only on a channel that can sell a combined cart.
	e.exec(`UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, e.channelA)
	now := shopSaleNow(t, e.shopFixture)
	percent := createShopSale(t, e.shopFixture, now.Add(-time.Hour), now.Add(time.Hour), "offers-percent",
		`"discount_kind":"percent","percent":15,"scope":"all"`)
	fixed := createShopSale(t, e.shopFixture, now.Add(-time.Hour), now.Add(time.Hour), "offers-fixed",
		fmt.Sprintf(`"discount_kind":"fixed_price","scope":"selected","items":[{"product_id":%q,"variant_id":%q,"price_minor":2000}]`, e.product, e.variant))
	publishShopSale(t, e.shopFixture, percent)
	publishShopSale(t, e.shopFixture, fixed)

	code, catalog, _ := e.do(http.MethodGet, "/v1/public/shop/"+e.orgASlug, "", "")
	if code != http.StatusOK {
		t.Fatalf("catalog: %d %v", code, catalog)
	}
	price := func(item map[string]any) any {
		t.Helper()
		return item["variants"].([]any)[0].(map[string]any)["price_minor"]
	}
	want := price(catalog["products"].([]any)[0].(map[string]any))
	if want != float64(2000) {
		t.Fatalf("storefront price = %v, want 2000", want)
	}
	t.Run("event feed", func(t *testing.T) {
		block := e.feedBlock()
		if got := price(block["items"].([]any)[0].(map[string]any)); got != want {
			t.Errorf("feed price = %v, storefront price = %v", got, want)
		}
	})
	t.Run("organizer read", func(t *testing.T) {
		code, offers, _ := e.getOffers(e.ownerA)
		if code != http.StatusOK {
			t.Fatalf("offers: %d %v", code, offers)
		}
		if got := price(offersOf(offers)[0]); got != want {
			t.Errorf("organizer price = %v, storefront price = %v", got, want)
		}
	})
}
