//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

func shopCartExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func newCheckoutShopItemsFixture(t *testing.T, pool *pgxpool.Pool) (*allpayFixture, uuid.UUID, *Server) {
	t.Helper()
	f := newAllPayFixture(t, t.Context(), pool, "cart-products")
	t.Cleanup(f.cleanup)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	return f, variant, allpayServer(t, pool, newStubAllPayServer(t, f))
}

func installCheckoutShopFixture(t *testing.T, pool *pgxpool.Pool, f *hostedOrgFixture) uuid.UUID {
	t.Helper()
	connectShopModuleForTest(t, pool, f.orgID)
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM outbox_events WHERE aggregate_id IN (SELECT id::text FROM shop_orders WHERE org_id = $1)`,
			`DELETE FROM shop_stock_moves WHERE org_id = $1`,
			`DELETE FROM shop_orders WHERE org_id = $1`,
			`DELETE FROM shop_sales WHERE org_id = $1`,
			`DELETE FROM event_shop_offers WHERE org_id = $1`,
			`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`,
			`DELETE FROM shop_products WHERE org_id = $1`,
			`DELETE FROM shop_settings WHERE org_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, f.orgID); err != nil {
				t.Errorf("shop cart cleanup: %v", err)
			}
		}
	})
	product, variant := uuid.New(), uuid.New()
	shopCartExec(t, pool, `INSERT INTO shop_settings (org_id, currency, enabled, age_gate_min_age)
		VALUES ($1, 'ILS', true, 18)`, f.orgID)
	shopCartExec(t, pool, `INSERT INTO shop_products (id, org_id, slug, title, status, kind)
		VALUES ($1, $2, 'event-product', 'Event product', 'active', 'physical')`, product, f.orgID)
	shopCartExec(t, pool, `INSERT INTO shop_variants (id, product_id, title, price_minor, stock, track_stock)
		VALUES ($1, $2, 'Default', 700, 4, true)`, variant, product)
	shopCartExec(t, pool, `INSERT INTO event_shop_offers (org_id, event_id, product_id)
		VALUES ($1, $2, $3)`, f.orgID, f.eventID, product)
	return variant
}

func checkoutShopItem(session, variant uuid.UUID, qty int) map[string]any {
	return map[string]any{"session_id": session, "variant_id": variant, "qty": qty}
}

type shopCartHTTPReply struct {
	LinesVersion  int64  `json:"lines_version"`
	TicketTotal   int64  `json:"ticket_total"`
	ShopTotal     int64  `json:"shop_total"`
	Total         int64  `json:"total"`
	AgeGateMinAge *int32 `json:"age_gate_min_age"`
	Stock         []struct {
		VariantID uuid.UUID `json:"variant_id"`
		Available int       `json:"available"`
	} `json:"stock"`
}

type shopItemsEditReply struct {
	quoteBody
	CheckoutToken string            `json:"checkout_token"`
	LinesVersion  *int64            `json:"lines_version"`
	Shop          shopCartHTTPReply `json:"shop"`
}

func callCheckoutShopItems(t *testing.T, srv *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.router.ServeHTTP(rec, req)
	return rec
}

func requireShopCartError(t *testing.T, status int, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	var errBody quoteErrBody
	if err := json.Unmarshal(body, &errBody); err != nil || status != wantStatus || errBody.Error.Code != wantCode {
		t.Fatalf("got %d %s, want %d %s", status, body, wantStatus, wantCode)
	}
}

func prepareCheckoutWithShopItems(t *testing.T, srv *Server, f *allpayFixture, variant uuid.UUID) (hostedStartResponse, shopCartHTTPReply) {
	t.Helper()
	body := f.gaCart(2, "", "")
	body["prepare"] = true
	body["capabilities"] = []string{"stripe_elements"}
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["age_confirmed"] = true
	w := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/feeds/"+f.feedToken+"/checkout/start", body)
	var started struct {
		hostedStartResponse
		Prepared bool              `json:"prepared"`
		Shop     shopCartHTTPReply `json:"shop"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil || w.Code != http.StatusCreated ||
		!started.Prepared || started.CheckoutToken == "" || started.Shop.ShopTotal != 700 {
		t.Fatalf("prepare = %d %s", w.Code, w.Body)
	}
	return started.hostedStartResponse, started.Shop
}

func TestCheckoutShopItemsQuoteStartAndPreparedBuyer(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	body := f.gaCart(2, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	status, raw := f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "shop.age_confirmation_required")
	var ageRefusal map[string]any
	if err := json.Unmarshal(raw, &ageRefusal); err != nil || errDetail(ageRefusal, "age_gate_min_age") != float64(18) {
		t.Fatalf("age confirmation details = %s", raw)
	}
	body["age_confirmed"] = true
	status, raw = f.quote(t, srv, body)
	var quoted struct {
		quoteBody
		Shop shopCartHTTPReply `json:"shop"`
	}
	if err := json.Unmarshal(raw, &quoted); err != nil || status != http.StatusOK ||
		quoted.Shop.ShopTotal != 700 || quoted.Shop.Total != quoted.Pricing.Total+700 ||
		len(quoted.Shop.Stock) != 1 || quoted.Shop.Stock[0].Available != 4 ||
		quoted.Shop.AgeGateMinAge == nil || *quoted.Shop.AgeGateMinAge != 18 {
		t.Fatalf("quote = %d %s", status, raw)
	}
	var orders int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM shop_orders WHERE org_id = $1`, f.orgID).Scan(&orders); err != nil || orders != 0 {
		t.Fatalf("quote wrote shop orders: %d, %v", orders, err)
	}

	shopCartExec(t, pool, `UPDATE sales_channels SET provider = 'stripe' WHERE id = $1`, f.channelID)
	status, raw = f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.shop_items_not_allowed")
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.shop_items_not_allowed")
	shopCartExec(t, pool, `UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, f.channelID)

	other := uuid.New()
	body["shop_items"] = []any{checkoutShopItem(other, variant, 1)}
	status, raw = f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")
	status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")

	started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
	if products.Total != quoted.Shop.Total || products.LinesVersion != 0 ||
		len(products.Stock) != 1 || products.Stock[0].Available != 3 {
		t.Fatalf("start products = %+v, quote = %+v", products, quoted.Shop)
	}
	buyer := map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	status, answer := attachBuyer(t, srv, started.CheckoutToken, buyer, map[string]any{"locale": "he"})
	if status != http.StatusOK {
		t.Fatalf("attach buyer = %d %v", status, answer)
	}
	var name, email, phone, locale string
	if err := pool.QueryRow(t.Context(), `SELECT buyer_name, buyer_email, buyer_phone, buyer_locale FROM shop_orders
		WHERE checkout_session_id = $1 AND pickup_session_id = $2`, uuid.MustParse(started.CheckoutSession.ID), f.sessionID).
		Scan(&name, &email, &phone, &locale); err != nil || name != "Cart Buyer" || email != f.buyerMail ||
		phone != f.buyerPhone || locale != "he" {
		t.Fatalf("linked buyer fields were not updated: %v", err)
	}

	shopCartExec(t, pool, `UPDATE ticket_tiers SET is_addon = true, admits = false WHERE id = $1`, f.tierID)
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["buyer"] = buyer
	status, raw = f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")
	status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")
}

func TestPreparedSharedCartConversionValue(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	shopCartExec(t, pool, `INSERT INTO org_conversion_settings
		(org_id, meta_pixel_id, meta_capi_token, ga4_measurement_id, ga4_api_secret)
		VALUES ($1, '1352226752766944', 'test-meta', 'G-TEST123', 'test-ga4')`, f.orgID)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM conversion_deliveries WHERE org_id = $1`, f.orgID); err != nil {
			t.Error(err)
		}
	})
	body := f.gaCart(2, "", "")
	body["prepare"] = true
	body["capabilities"] = []string{"stripe_elements"}
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["age_confirmed"] = true
	body["buyer_context"] = map[string]any{
		"tracking_consent": true, "tracking_consent_text_version": "v1",
		"fbp": "fb.1.1.2", "ga_client_id": "111.222",
	}
	w := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/feeds/"+f.feedToken+"/checkout/start", body)
	var started shopItemsEditReply
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil || w.Code != http.StatusCreated ||
		started.CheckoutToken == "" || started.Shop.ShopTotal != 700 {
		t.Fatalf("prepare = %d %s", w.Code, w.Body)
	}
	buyer := map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	if status, reply := attachBuyer(t, srv, started.CheckoutToken, buyer, nil); status != http.StatusOK {
		t.Fatalf("attach buyer = %d %v", status, reply)
	}
	for range 2 {
		w := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/checkout/"+started.CheckoutToken+"/payment-info", nil)
		if w.Code != http.StatusNoContent {
			t.Fatalf("payment-info = %d %s", w.Code, w.Body)
		}
	}
	want := float64(started.Shop.TicketTotal+700) / 100
	for _, provider := range []string{"meta", "ga4"} {
		for _, kind := range []string{"accept_terms", "add_payment_info"} {
			var count int
			var value float64
			var currency string
			err := pool.QueryRow(t.Context(), `
				SELECT count(*)::int, COALESCE(max((payload->>'value')::float8), 0), COALESCE(max(payload->>'currency'), '')
				FROM conversion_deliveries WHERE org_id = $1 AND provider = $2 AND kind = $3`, f.orgID, provider, kind).
				Scan(&count, &value, &currency)
			if err != nil || count != 1 || value != want || currency != "ILS" {
				t.Errorf("%s %s: got %d × %v %s (%v), want 1 × %v ILS", provider, kind, count, value, currency, err, want)
			}
		}
	}
}

func TestCheckoutShopItemsTourAndConflicts(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
	csID := uuid.MustParse(started.CheckoutSession.ID)
	second, secondTier, unbooked := uuid.New(), uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{second, unbooked} {
		shopCartExec(t, pool, `INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total,
			status, admission_mode, currency, currency_source)
			SELECT $1, event_id, venue_id, start_at + interval '1 day', end_at + interval '1 day', 100,
			'scheduled', 'general_admission', currency, currency_source FROM sessions WHERE id = $2`, id, f.sessionID)
	}
	shopCartExec(t, pool, `INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency)
		VALUES ($1, $2, 'Second date entry', 'fixed', 2500, 'ILS')`, secondTier, second)
	// The existing feed start request has one ticket session. Put one ticket
	// of the second date into the order to exercise the tour cart at the route.
	shopCartExec(t, pool, `UPDATE order_items SET tier_id = $1
		WHERE order_id = (SELECT id FROM orders WHERE checkout_session_id = $2) AND ordinal = 2`, secondTier, csID)

	path := "/v1/public/checkout/" + started.CheckoutToken + "/shop-items"
	put := func(version int64, items ...map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		data := map[string]any{"age_confirmed": true, "lines_version": version, "shop_items": items}
		w := callCheckoutShopItems(t, srv, http.MethodPut, path, data)
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("PUT Cache-Control = %q", got)
		}
		return w
	}
	refuse := func(version int64, status int, code string, items ...map[string]any) {
		t.Helper()
		w := put(version, items...)
		requireShopCartError(t, w.Code, w.Body.Bytes(), status, code)
	}
	firstItem, secondItem := checkoutShopItem(f.sessionID, variant, 2), checkoutShopItem(second, variant, 1)
	refuse(products.LinesVersion, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket",
		checkoutShopItem(unbooked, variant, 1))
	refuse(products.LinesVersion, http.StatusConflict, "shop.out_of_stock", firstItem, checkoutShopItem(second, variant, 3))

	ok := put(products.LinesVersion, firstItem, secondItem)
	var replacement shopItemsEditReply
	err := json.Unmarshal(ok.Body.Bytes(), &replacement)
	replaced := replacement.Shop
	if err != nil || ok.Code != http.StatusOK || replacement.LinesVersion == nil {
		t.Fatalf("PUT = %d %s", ok.Code, ok.Body)
	}
	replaced.LinesVersion = *replacement.LinesVersion
	if replaced.LinesVersion != products.LinesVersion+1 || replaced.ShopTotal != 2100 ||
		replaced.Total != products.TicketTotal+2100 || len(replaced.Stock) != 1 ||
		replaced.Stock[0].VariantID != variant || replaced.Stock[0].Available != 1 {
		t.Fatalf("PUT = %d %s", ok.Code, ok.Body)
	}
	rows, err := pool.Query(t.Context(), `SELECT pickup_session_id, total FROM shop_orders
		WHERE checkout_session_id = $1 AND origin = 'ticket_cart' AND status = 'pending_payment'`, csID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	totals := make(map[uuid.UUID]int64)
	for rows.Next() {
		var sessionID uuid.UUID
		var total int64
		if err := rows.Scan(&sessionID, &total); err != nil {
			t.Fatal(err)
		}
		totals[sessionID] = total
	}
	if err := rows.Err(); err != nil || len(totals) != 2 || totals[f.sessionID] != 1400 || totals[second] != 700 {
		t.Fatalf("orders by pickup session = %v, %v", totals, err)
	}
	refuse(products.LinesVersion, http.StatusConflict, "checkout.shop_items_changed", firstItem)

	// Simulate the recorded intent, then the separate spec 67 payment mark.
	intent := uuid.New()
	shopCartExec(t, pool, `INSERT INTO payment_intents (id, org_id, checkout_session_id, provider, amount, currency, state)
		VALUES ($1, $2, $3, 'allpay', $4, 'ILS', 'processing')`, intent, f.orgID, csID, replaced.Total)
	refuse(replaced.LinesVersion, http.StatusConflict, "checkout.payment_in_progress", firstItem)
	shopCartExec(t, pool, `UPDATE payment_intents SET state = 'failed' WHERE id = $1`, intent)

	removed := put(replaced.LinesVersion, []map[string]any{}...)
	var empty shopItemsEditReply
	if err := json.Unmarshal(removed.Body.Bytes(), &empty); err != nil || removed.Code != http.StatusOK ||
		empty.LinesVersion == nil || *empty.LinesVersion != replaced.LinesVersion+1 ||
		empty.Shop.ShopTotal != 0 || empty.Shop.Total != products.TicketTotal {
		t.Fatalf("remove products = %d %s", removed.Code, removed.Body)
	}
	shopCartExec(t, pool, `UPDATE reservations SET paying_until = now() + interval '5 minutes'
		WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1)`, csID)
	refuse(*empty.LinesVersion, http.StatusConflict, "checkout.payment_in_progress", firstItem)
}

func TestCheckoutShopItemsEditQuoteAndReplace(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
	query := map[string]any{"session_id": f.sessionID, "checkout_token": started.CheckoutToken}
	status, raw := f.quote(t, srv, query)
	var quoted shopItemsEditReply
	if err := json.Unmarshal(raw, &quoted); err != nil || status != http.StatusOK ||
		quoted.CheckoutToken != started.CheckoutToken || quoted.LinesVersion == nil || *quoted.LinesVersion != products.LinesVersion ||
		quoted.Pricing.Total != products.TicketTotal || quoted.Shop.Total != products.Total || len(quoted.Shop.Stock) != 1 {
		t.Fatalf("saved quote = %d %s", status, raw)
	}

	path := "/v1/public/checkout/" + started.CheckoutToken + "/shop-items"
	body := map[string]any{
		"shop_items":    []any{checkoutShopItem(f.sessionID, variant, 2)},
		"age_confirmed": true, "lines_version": *quoted.LinesVersion,
	}
	reply := callCheckoutShopItems(t, srv, http.MethodPut, path, body)
	var replaced shopItemsEditReply
	if err := json.Unmarshal(reply.Body.Bytes(), &replaced); err != nil || reply.Code != http.StatusOK ||
		replaced.LinesVersion == nil || *replaced.LinesVersion != *quoted.LinesVersion+1 || replaced.Pricing != quoted.Pricing ||
		replaced.Shop.ShopTotal != 1400 || replaced.Shop.Total != quoted.Pricing.Total+1400 ||
		len(replaced.Shop.Stock) != 1 || replaced.Shop.Stock[0].Available != 2 {
		t.Fatalf("replacement = %d %s", reply.Code, reply.Body)
	}
	reply = callCheckoutShopItems(t, srv, http.MethodPut, path, body)
	requireShopCartError(t, reply.Code, reply.Body.Bytes(), http.StatusConflict, "checkout.shop_items_changed")
	var conflict map[string]any
	if err := json.Unmarshal(reply.Body.Bytes(), &conflict); err != nil ||
		errDetail(conflict, "checkout_token") != started.CheckoutToken ||
		errDetail(conflict, "lines_version") != float64(*replaced.LinesVersion) {
		t.Fatalf("stale replacement = %s", reply.Body)
	}
}

func TestCheckoutShopItemsQuoteClickHold(t *testing.T) {
	pool := integrationPool(t)
	f := newSeatHoldFixture(t, t.Context(), pool, "products-hold")
	t.Cleanup(f.cleanup)
	pay := &allpayFixture{hostedOrgFixture: f.hostedOrgFixture, login: "shop-hold", apiKey: "test-shop-hold"}
	shopCartExec(t, pool, `UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, f.channelID)
	shopCartExec(t, pool, `UPDATE payment_provider_configs SET provider = 'allpay',
		secrets = jsonb_build_object('merchant_id', $2::text, 'secret_key', $3::text) WHERE id = $1`, f.configID, pay.login, pay.apiKey)
	shopCartExec(t, pool, `UPDATE sessions SET currency = 'ILS' WHERE id = $1`, f.sessionID)
	shopCartExec(t, pool, `UPDATE ticket_tiers SET currency = 'ILS' WHERE session_id = $1`, f.sessionID)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	srv := allpayServer(t, pool, newStubAllPayServer(t, pay))
	body := map[string]any{
		"session_id": f.sessionID, "seats": []string{"S-A-1", "S-A-2"},
		"shop_items": []any{checkoutShopItem(f.sessionID, variant, 1)}, "age_confirmed": true,
	}
	status, raw := f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusConflict, "reservation.seats_conflict")
	body["hold_token"] = "unknown"
	status, raw = f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusNotFound, "hold.not_found")
	body["hold_token"] = f.holdToken
	status, raw = f.quote(t, srv, body)
	var quote shopItemsEditReply
	if err := json.Unmarshal(raw, &quote); err != nil || status != http.StatusOK ||
		quote.Pricing.Quantity != 2 || quote.Shop.ShopTotal != 700 || quote.Shop.Total != quote.Pricing.Total+700 ||
		quote.CheckoutToken != "" || quote.LinesVersion != nil {
		t.Fatalf("hold quote = %d %s", status, raw)
	}
	body["seats"] = []string{"S-A-1", "S-A-3"}
	status, raw = f.quote(t, srv, body)
	requireShopCartError(t, status, raw, http.StatusConflict, "reservation.seats_conflict")
	delete(body, "seats")
	status, raw = f.quote(t, srv, body)
	if err := json.Unmarshal(raw, &quote); err != nil || status != http.StatusOK || quote.Pricing.Quantity != 2 {
		t.Fatalf("quote with hold token alone = %d %s", status, raw)
	}
	body["prepare"] = true
	body["capabilities"] = []string{"stripe_elements"}
	status, started, raw := postHoldStart(t, srv, f, body)
	if status != http.StatusCreated {
		t.Fatalf("start from hold = %d %s", status, raw)
	}
	status, refused, raw := postHoldStart(t, srv, f, body)
	requireShopCartError(t, status, raw, http.StatusConflict, "checkout.shop_items_changed")
	if errDetail(refused, "checkout_token") != started["checkout_token"] ||
		errDetail(refused, "lines_version") != float64(0) {
		t.Fatalf("start conflict = %s", raw)
	}
}

func TestCheckoutShopItemsLegacyTicketResponses(t *testing.T) {
	pool := integrationPool(t)
	f, _, srv := newCheckoutShopItemsFixture(t, pool)
	cart := f.gaCart(1, "", "")
	status, legacy := f.quote(t, srv, cart)
	cart["shop_items"] = []any{}
	withEmptyStatus, withEmpty := f.quote(t, srv, cart)
	if status != http.StatusOK || withEmptyStatus != status || !bytes.Equal(legacy, withEmpty) ||
		bytes.Contains(legacy, []byte(`"shop"`)) || bytes.Contains(legacy, []byte(`"checkout_token"`)) ||
		bytes.Contains(legacy, []byte(`"lines_version"`)) {
		t.Fatalf("ticket quote = %d %s, empty shop_items = %d %s", status, legacy, withEmptyStatus, withEmpty)
	}
	status, raw := f.startCheckout(t, srv, hostedTicketsBaseURL)
	var started hostedStartResponse
	if err := json.Unmarshal(raw, &started); err != nil || status != http.StatusCreated ||
		started.RedirectURL == "" || started.CheckoutToken == "" || bytes.Contains(raw, []byte(`"shop"`)) {
		t.Fatalf("ticket start = %d %s", status, raw)
	}
}

func TestCheckoutShopItemsStartWithProducts(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 2)}
	body["age_confirmed"] = true
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	quoteStatus, quoted := f.quote(t, srv, body)
	var quote struct {
		Shop shopCartHTTPReply `json:"shop"`
	}
	if err := json.Unmarshal(quoted, &quote); err != nil || quoteStatus != http.StatusOK || quote.Shop.ShopTotal != 1400 {
		t.Fatalf("quote = %d %s", quoteStatus, quoted)
	}
	body["expected_total"] = quote.Shop.TicketTotal
	status, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	requireShopCartError(t, status, raw, http.StatusConflict, "checkout.price_changed")
	body["expected_total"] = quote.Shop.Total
	status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	var started struct {
		hostedStartResponse
		Shop shopCartHTTPReply `json:"shop"`
	}
	if err := json.Unmarshal(raw, &started); err != nil || status != http.StatusCreated ||
		started.CheckoutToken == "" || started.Shop.Total != quote.Shop.Total ||
		started.Shop.TicketTotal != quote.Shop.TicketTotal || started.Shop.ShopTotal != 1400 ||
		len(started.Shop.Stock) != 1 || started.Shop.Stock[0].Available != 2 {
		t.Fatalf("start = %d %s", status, raw)
	}
}

func TestCheckoutShopItemsAfterQuote(t *testing.T) {
	for _, tc := range []struct {
		name, update, code string
		status             int
	}{
		{"cutoff", `UPDATE sessions SET start_at=now()+interval '3 hours', end_at=now()+interval '5 hours' WHERE event_id=$1`, "checkout.shop_items_closed", http.StatusUnprocessableEntity},
		{"sold out", `UPDATE shop_variants SET stock=0 WHERE product_id IN (SELECT product_id FROM event_shop_offers WHERE event_id=$1)`, "shop.out_of_stock", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := integrationPool(t)
			f, variant, srv := newCheckoutShopItemsFixture(t, pool)
			body := f.gaCart(1, "", "")
			body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
			body["age_confirmed"] = true
			status, raw := f.quote(t, srv, body)
			if status != http.StatusOK {
				t.Fatalf("quote = %d %s", status, raw)
			}
			shopCartExec(t, pool, tc.update, f.eventID)
			body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
			body["consent"] = map[string]any{"accepted": true}
			status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
			requireShopCartError(t, status, raw, tc.status, tc.code)
			var writes int
			err := pool.QueryRow(t.Context(), `SELECT
				(SELECT count(*) FROM payment_intents WHERE org_id=$1) +
				(SELECT count(*) FROM shop_orders WHERE org_id=$1) +
				(SELECT count(*) FROM reservations WHERE session_id=$2 AND state IN ('draft','active'))`, f.orgID, f.sessionID).Scan(&writes)
			if err != nil || writes != 0 {
				t.Fatalf("intents, shop orders and active holds = %d, err = %v", writes, err)
			}
		})
	}
}

func TestPayableTotalDirectAllPayStart(t *testing.T) {
	for _, mode := range []string{"discount and fee", "free ticket", "fully discounted ticket"} {
		t.Run(mode, func(t *testing.T) {
			pool := integrationPool(t)
			f, variant, _ := newCheckoutShopItemsFixture(t, pool)
			provider := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, provider)
			shopCartExec(t, pool, `UPDATE sales_channels SET fee_percent = 10 WHERE id = $1`, f.channelID)
			promo := ""
			switch mode {
			case "discount and fee", "fully discounted ticket":
				percent := 25
				if mode == "fully discounted ticket" {
					percent = 100
				}
				promo = "CART"
				shopCartExec(t, pool, `INSERT INTO promo_codes (org_id, code, discount_type, discount_value)
					VALUES ($1, $2, 'percent', $3)`, f.orgID, promo, percent)
			case "free ticket":
				shopCartExec(t, pool, `UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, f.tierID)
			}
			body := f.gaCart(1, promo, "")
			body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 2)}
			body["age_confirmed"] = true
			body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
			body["consent"] = map[string]any{"accepted": true}
			status, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
			var start hostedStartResponse
			if err := json.Unmarshal(raw, &start); err != nil || status != http.StatusCreated || start.RedirectURL == "" {
				t.Fatalf("checkout/start = %d %s", status, raw)
			}
			q := gen.New(pool)
			cs, err := q.GetCheckoutSessionByID(t.Context(), uuid.MustParse(start.CheckoutSession.ID))
			if err != nil {
				t.Fatal(err)
			}
			pi, err := q.GetPaymentIntentByProviderID(t.Context(), cs.ID.String())
			if err != nil {
				t.Fatal(err)
			}
			tickets, products, err := hcheckout.PayableTotal(t.Context(), pool, cs)
			if err != nil || pi.Amount != tickets+products || products != 1400 || pi.ShopAmount != products {
				t.Fatalf("tickets = %d, products = %d, intent = %+v, error = %v", tickets, products, pi, err)
			}
			wantNames := []string{"Event product × 2"}
			if mode == "discount and fee" {
				// 25% off 2500, then 10% of 1875 truncated to minor units.
				if cs.PlatformFee == nil || *cs.PlatformFee != 187 || cs.Discount == nil || *cs.Discount != 625 || tickets != 2062 {
					t.Fatalf("want discount 625, fee 187 and tickets 2062, got %+v", cs)
				}
				wantNames = append([]string{"Tickets", "Service fee"}, wantNames...)
			} else if tickets != 0 || cs.State == "completed" {
				t.Fatalf("free tickets with paid products: tickets = %d, state = %s", tickets, cs.State)
			}
			items := provider.last(t)["items"].([]any)
			if len(items) != len(wantNames) {
				t.Fatalf("AllPay items = %+v", items)
			}
			vat := items[0].(map[string]any)["vat"]
			var sum int64
			for i, item := range items {
				fields := item.(map[string]any)
				price, ok := allpay.MajorToMinor(fmt.Sprint(fields["price"]))
				if !ok || fields["name"] != wantNames[i] || fields["vat"] != vat || fmt.Sprint(fields["qty"]) != "1" {
					t.Fatalf("AllPay item %d = %+v, valid price = %v", i, fields, ok)
				}
				sum += price
			}
			if sum != pi.Amount {
				t.Fatalf("AllPay items total %d, intent is %d", sum, pi.Amount)
			}
			_, publicJSON := getEmbeddedStatusAt(t, srv, "/v1/public/checkout/"+start.CheckoutToken)
			var public struct {
				Total            int64   `json:"total"`
				PaymentExpiresAt *string `json:"payment_expires_at"`
			}
			if err := json.Unmarshal([]byte(publicJSON), &public); err != nil || public.Total != pi.Amount || public.PaymentExpiresAt == nil {
				t.Fatalf("public payment total or window is missing: %s", publicJSON)
			}
			provider.markPaid(t, cs.ID.String())
			webhook := f.webhook(t, cs.ID.String(), 1, pi.Amount, f.apiKey)
			if code, reply := postAllPayWebhook(t, srv, f.configWebhookPath(), webhook); code != http.StatusOK {
				t.Fatalf("webhook = %d %s", code, reply)
			}
			m := moneyFootprintOf(t, t.Context(), pool, cs.ID, cs.ID.String())
			if m.IntentState != "succeeded" || m.Checkout != "completed" || m.Order != "paid" || m.IssueJobs != 1 {
				t.Fatalf("ticket settlement = %+v", m)
			}
			var paid int
			err = pool.QueryRow(t.Context(), `SELECT count(*) FROM shop_orders o
				JOIN shop_order_items i ON i.order_id=o.id JOIN shop_variants v ON v.id=i.variant_id
				WHERE o.checkout_session_id=$1 AND o.payment_intent_id=$2 AND o.status='paid'
				AND o.total=1400 AND v.id=$3 AND v.stock=2`, cs.ID, pi.ID, variant).Scan(&paid)
			if err != nil || paid != 1 {
				t.Fatalf("paid shop orders with two units deducted = %d, err = %v", paid, err)
			}
		})
	}
}

func TestPayableTotalHostedFallbackAfterEmbedded(t *testing.T) {
	pool := integrationPool(t)
	f, _ := embeddedFixture(t, t.Context(), pool, "cart-fallback")
	t.Cleanup(f.cleanup)
	stripe := newStubStripe(t)
	srv := buildEmbeddedServer(t, pool, stripe.baseURL(), true)
	start := startOne(t, srv, f, []string{"stripe_elements"})
	csID := uuid.MustParse(start.CheckoutSess.ID)
	intent := intentsOf(t, t.Context(), pool, start.CheckoutSess.ID)[0]
	// AllPay has no embedded mode. Seed the linked total and original intent
	// on the embedded fixture to exercise the provider-neutral fallback.
	shopID := uuid.New()
	t.Cleanup(func() {
		if _, err := pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM shop_orders WHERE id = $1`, shopID); err != nil {
			t.Error(err)
		}
	})
	shopCartExec(t, pool, `INSERT INTO shop_orders
		(id, org_id, order_token, currency, subtotal, total, origin, checkout_session_id, pickup_session_id, delivery_kind)
		SELECT $1::uuid, org_id, replace($1::uuid::text, '-', '') || replace($1::uuid::text, '-', ''),
			currency, 700, 700, 'ticket_cart', id, $2, 'pickup'
		FROM checkout_sessions WHERE id = $3`, shopID, f.sessionID, csID)
	shopCartExec(t, pool, `INSERT INTO shop_order_items
		(order_id, product_title, qty, unit_price_minor, total_minor, ordinal)
		VALUES ($1, 'Event product', 1, 700, 700, 1)`, shopID)
	pagesBefore := len(stripe.sessions)
	code, answer := postHostedFallback(t, srv, start.CheckoutToken)
	if errBody, _ := answer["error"].(map[string]any); code != http.StatusConflict ||
		errBody["code"] != "checkout.hosted_fallback_unavailable" {
		t.Fatalf("fallback accepted ticket-only intent: %d %v", code, answer)
	}
	if session, _ := stripe.elementsSession(*intent.ProviderPaymentID); session.status == "expired" || len(stripe.expired()) != 0 {
		t.Fatal("fallback expired the embedded session before validating its amount")
	}
	if len(stripe.sessions) != pagesBefore || len(intentsOf(t, t.Context(), pool, start.CheckoutSess.ID)) != 1 {
		t.Fatal("fallback opened a second payment page for a mismatched amount")
	}
	shopCartExec(t, pool, `UPDATE payment_intents SET amount = amount + 700, shop_amount = 700 WHERE id = $1`, intent.ID)
	if code, answer := postHostedFallback(t, srv, start.CheckoutToken); code != http.StatusOK {
		t.Fatalf("fallback = %d %v", code, answer)
	}
	want := intent.Amount + 700
	forms := stripe.lastForm(t)
	if got := forms.Get("line_items[0][price_data][unit_amount]"); got != strconv.FormatInt(want, 10) {
		t.Fatalf("hosted amount = %q, want %d", got, want)
	}
	attempts := intentsOf(t, t.Context(), pool, start.CheckoutSess.ID)
	if len(attempts) != 2 || attempts[0].Amount != want || attempts[0].ShopAmount != 700 {
		t.Fatalf("fallback intents = %+v", attempts)
	}
}

func TestCheckoutShopItemsPreparedFreeTicketAndPaidProduct(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	shopCartExec(t, pool, `UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, f.tierID)
	started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
	if products.TicketTotal != 0 || products.Total != 700 {
		t.Fatalf("free tickets with a paid product = %+v", products)
	}

	buyer := map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	status, answer := attachBuyer(t, srv, started.CheckoutToken, buyer, nil)
	if status != http.StatusOK {
		t.Fatalf("attach buyer = %d %v", status, answer)
	}
	var ticketTotal, shopTotal int64
	var email string
	if err := pool.QueryRow(t.Context(), `
		SELECT cs.total, s.total, s.buyer_email
		FROM checkout_sessions cs JOIN shop_orders s ON s.checkout_session_id = cs.id
		WHERE cs.id = $1`, uuid.MustParse(started.CheckoutSession.ID)).
		Scan(&ticketTotal, &shopTotal, &email); err != nil || ticketTotal != 0 || shopTotal != 700 || email != f.buyerMail {
		t.Fatalf("ticket total = %d, shop total = %d, buyer = %q, err = %v", ticketTotal, shopTotal, email, err)
	}
}

func TestCheckoutShopItemsDirectStartResolvesBuyerBeforeSession(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	oldCheckoutID := supersedeStart(t, srv, f, "", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	failIntentsOf(t, ctx, pool, oldCheckoutID)
	var customerID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT customer_id FROM orders WHERE checkout_session_id = $1`, oldCheckoutID).
		Scan(&customerID); err != nil {
		t.Fatal(err)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(t.Context()) }()
	if _, err := blocker.Exec(ctx, `SELECT id FROM customers WHERE id = $1 FOR NO KEY UPDATE`, customerID); err != nil {
		t.Fatal(err)
	}

	cart := f.gaCart(1, "", "")
	cart["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	cart["age_confirmed"] = true
	cart["buyer"] = map[string]any{"email": f.buyerMail, "name": "Updated Buyer", "phone": f.buyerPhone}
	cart["consent"] = map[string]any{"accepted": true}
	cart["return_url"] = hostedTicketsBaseURL + "/embed"
	path := "/v1/public/feeds/" + f.feedToken + "/checkout/start"
	done := make(chan struct{})
	var reply *httptest.ResponseRecorder
	go func() {
		defer close(done)
		reply = callCheckoutShopItems(t, srv, http.MethodPost, path, cart)
	}()
	waitForDatabaseBlocker(t, ctx, pool, blocker.Conn().PgConn().PID(), done)
	// A ticket cancellation that owns the customer row must still be able
	// to acquire the session while the mixed start waits for the customer.
	if _, err := blocker.Exec(ctx, `SELECT id FROM sessions WHERE id = $1 FOR NO KEY UPDATE NOWAIT`, f.sessionID); err != nil {
		t.Fatalf("session is locked while start waits for the customer: %v", err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("checkout start did not finish: %v", ctx.Err())
	}
	var started hostedStartResponse
	if err := json.Unmarshal(reply.Body.Bytes(), &started); err != nil || reply.Code != http.StatusCreated {
		t.Fatalf("checkout start = %d %s", reply.Code, reply.Body)
	}
	var oldOrder, oldCheckout, oldHold string
	if err := pool.QueryRow(ctx, `
		SELECT o.status, cs.state, r.state FROM orders o
		JOIN checkout_sessions cs ON cs.id = o.checkout_session_id
		JOIN reservations r ON r.id = cs.reservation_id
		WHERE cs.id = $1`, oldCheckoutID).Scan(&oldOrder, &oldCheckout, &oldHold); err != nil ||
		oldOrder != "cancelled" || oldCheckout != "abandoned" || oldHold != "cancelled" {
		t.Fatalf("previous order = %q, checkout = %q, hold = %q, err = %v", oldOrder, oldCheckout, oldHold, err)
	}
	var orderCustomer, holdCustomer uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT o.customer_id, r.customer_id FROM orders o
		JOIN reservations r ON r.id = o.reservation_id
		WHERE o.checkout_session_id = $1`, uuid.MustParse(started.CheckoutSession.ID)).
		Scan(&orderCustomer, &holdCustomer); err != nil || orderCustomer != customerID || holdCustomer != customerID {
		t.Fatalf("new order customer = %s, hold customer = %s, want %s, err = %v", orderCustomer, holdCustomer, customerID, err)
	}
}

func TestCheckoutShopItemsDirectStartSerializesWithRecover(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{
		{name: "same promo and different buyers", code: "RECOVER10"},
		{name: "same buyer and previous checkout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := integrationPool(t)
			f, variant, srv := newCheckoutShopItemsFixture(t, pool)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			extra := map[string]any{}
			buyer := map[string]any{"email": f.buyerMail, "name": "Late Buyer", "phone": f.buyerPhone}
			if tc.code != "" {
				shopCartExec(t, pool, `INSERT INTO promo_codes (org_id, code, discount_type, discount_value)
					VALUES ($1, $2, 'percent', 10)`, f.orgID, tc.code)
				shopCartExec(t, pool, `UPDATE sales_channels SET collect_phone = false WHERE id = $1`, f.channelID)
				extra["promo_code"] = tc.code
				buyer = map[string]any{"email": "recover-" + f.buyerMail, "name": "Second Buyer"}
			}
			old := lateStartCheckout(t, srv, f, extra)
			oldID := uuid.MustParse(old.CheckoutSession.ID)
			failIntentsOf(t, ctx, pool, oldID)
			var oldHold uuid.UUID
			if err := pool.QueryRow(ctx, `UPDATE reservations SET expires_at = now() - interval '1 minute'
				WHERE id = (SELECT reservation_id FROM checkout_sessions WHERE id = $1) RETURNING id`, oldID).Scan(&oldHold); err != nil {
				t.Fatal(err)
			}
			// End the hold as the hold sweep would: recovery re-captures the
			// places only once they are free again (a hold that expired but
			// was not swept yet still owns them and answers seats_conflict).
			if _, err := hcheckout.ReleaseHold(ctx, pool, gen.New(pool), oldHold); err != nil {
				t.Fatalf("release hold: %v", err)
			}

			// Pause recovery on sessions. At this point it must already own
			// the promo lock (if any) and the old checkout row.
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(t.Context()) }()
			if _, err := blocker.Exec(ctx, `SELECT id FROM sessions WHERE id = $1 FOR NO KEY UPDATE`, f.sessionID); err != nil {
				t.Fatal(err)
			}
			post := func(path string, body any) (<-chan struct{}, *httptest.ResponseRecorder) {
				t.Helper()
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					srv.router.ServeHTTP(rec, req)
				}()
				return done, rec
			}
			recoverDone, recoverReply := post("/v1/public/checkout/"+old.CheckoutToken+"/recover", map[string]any{})
			blockerPID := blocker.Conn().PgConn().PID()
			waitForDatabaseBlocker(t, ctx, pool, blockerPID, recoverDone)
			var recoverPID uint32
			if err := pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity
				WHERE $1::integer = ANY(pg_blocking_pids(pid))`, int32(blockerPID)).Scan(&recoverPID); err != nil {
				t.Fatal(err)
			}

			cart := f.gaCart(1, tc.code, "")
			cart["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
			cart["age_confirmed"] = true
			cart["buyer"] = buyer
			cart["consent"] = map[string]any{"accepted": true}
			cart["return_url"] = hostedTicketsBaseURL + "/embed"
			startDone, startReply := post("/v1/public/feeds/"+f.feedToken+"/checkout/start", cart)
			// A session waiter can also queue behind another session waiter.
			// Inspect the statement to verify start is still before inventory.
			waitForDatabaseBlocker(t, ctx, pool, recoverPID, startDone)
			var waitingQuery string
			if err := pool.QueryRow(ctx, `SELECT query FROM pg_stat_activity
				WHERE $1::integer = ANY(pg_blocking_pids(pid))`, int32(recoverPID)).Scan(&waitingQuery); err != nil {
				t.Fatal(err)
			}
			wantLock := "LockLinkedShopCheckout"
			if tc.code != "" {
				wantLock = "pg_advisory_xact_lock"
			}
			if !strings.Contains(waitingQuery, wantLock) {
				t.Fatalf("start waits at %q, want %s before the session", waitingQuery, wantLock)
			}
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			for _, done := range []<-chan struct{}{recoverDone, startDone} {
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if recoverReply.Code != http.StatusOK || startReply.Code != http.StatusCreated {
				t.Fatalf("recover = %d %s, start = %d %s", recoverReply.Code, recoverReply.Body, startReply.Code, startReply.Body)
			}

			var newHold uuid.UUID
			var state, orderStatus string
			var keptPromo bool
			if err := pool.QueryRow(ctx, `SELECT cs.reservation_id, cs.state, o.status, cs.promo_code_id IS NOT NULL
				FROM checkout_sessions cs JOIN orders o ON o.checkout_session_id = cs.id
				WHERE cs.id = $1 AND o.reservation_id = cs.reservation_id`, oldID).
				Scan(&newHold, &state, &orderStatus, &keptPromo); err != nil {
				t.Fatal(err)
			}
			if newHold == oldHold {
				t.Fatal("recovery did not replace the expired hold")
			}
			if tc.code != "" {
				if state != "pricing_confirmed" || orderStatus != "pending_payment" || !keptPromo {
					t.Fatalf("recovered checkout = %s, order = %s, promo kept = %v", state, orderStatus, keptPromo)
				}
			} else if state != "abandoned" || orderStatus != "cancelled" {
				t.Fatalf("superseded checkout = %s, order = %s", state, orderStatus)
			}

			// No place is held twice: the ledger, the held places and the
			// live holds' place links all agree, and no place belongs to two
			// live holds. Another buyer keeps both holds (2 + 1); the same
			// buyer's new cart closed the recovered one (1).
			wantHeld := int64(1)
			if tc.code != "" {
				wantHeld = 3
			}
			var heldPlaces, linkedPlaces, doubleLinked int64
			if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'held'),
				(SELECT count(*) FROM reservation_seats rs JOIN reservations r ON r.id = rs.reservation_id
					WHERE r.session_id = $1 AND r.state IN ('draft', 'active')),
				(SELECT count(*) FROM (SELECT rs.session_seat_id FROM reservation_seats rs
					JOIN reservations r ON r.id = rs.reservation_id
					WHERE r.session_id = $1 AND r.state IN ('draft', 'active')
					GROUP BY rs.session_seat_id HAVING count(*) > 1) d)`, f.sessionID).
				Scan(&heldPlaces, &linkedPlaces, &doubleLinked); err != nil {
				t.Fatal(err)
			}
			if ledger := heldOf(t, ctx, pool, f.sessionID); ledger != wantHeld || heldPlaces != wantHeld ||
				linkedPlaces != wantHeld || doubleLinked != 0 {
				t.Fatalf("held: ledger %d, places %d, linked %d, double %d; want %d each and no double",
					ledger, heldPlaces, linkedPlaces, doubleLinked, wantHeld)
			}
		})
	}
}

func TestCheckoutShopItemsDirectStartRejectsFreeCart(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	shopCartExec(t, pool, `UPDATE ticket_tiers SET pricing_mode = 'free', price_amount = 0 WHERE id = $1`, f.tierID)
	shopCartExec(t, pool, `UPDATE shop_variants SET price_minor = 0 WHERE id = $1`, variant)
	body := f.gaCart(1, "", "")
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["age_confirmed"] = true
	status, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	requireShopCartError(t, status, raw, http.StatusUnprocessableEntity, "checkout.free_shop_cart_unavailable")
	var reservations, checkouts, orders, stockMoves int
	if err := pool.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM reservations WHERE session_id = $1),
		       (SELECT count(*) FROM checkout_sessions WHERE channel_id = $2),
		       (SELECT count(*) FROM shop_orders WHERE org_id = $3),
		       (SELECT count(*) FROM shop_stock_moves WHERE org_id = $3)`,
		f.sessionID, f.channelID, f.orgID).Scan(&reservations, &checkouts, &orders, &stockMoves); err != nil ||
		reservations != 0 || checkouts != 0 || orders != 0 || stockMoves != 0 {
		t.Fatalf("free cart left reservations=%d checkouts=%d shop orders=%d stock moves=%d: %v",
			reservations, checkouts, orders, stockMoves, err)
	}
	delete(body, "shop_items")
	status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	var started hostedStartResponse
	if err := json.Unmarshal(raw, &started); err != nil || status != http.StatusCreated {
		t.Fatalf("free tickets alone = %d %s", status, raw)
	}
	var state string
	if err := pool.QueryRow(t.Context(), `SELECT state FROM checkout_sessions WHERE id = $1`,
		uuid.MustParse(started.CheckoutSession.ID)).Scan(&state); err != nil || state != "completed" {
		t.Fatalf("free ticket checkout = %q, err = %v", state, err)
	}
}

func TestCheckoutShopItemsReplaceWhileAttachingBuyer(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
	csID := uuid.MustParse(started.CheckoutSession.ID)
	path := "/v1/public/checkout/" + started.CheckoutToken
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(t.Context()) }()

	// Pause buyer attach on the order row after it locks the checkout.
	if _, err := blocker.Exec(ctx, `SELECT id FROM orders WHERE checkout_session_id = $1 FOR UPDATE`, csID); err != nil {
		t.Fatal(err)
	}
	buyerDone := make(chan struct{})
	var buyerReply *httptest.ResponseRecorder
	go func() {
		defer close(buyerDone)
		buyerReply = callCheckoutShopItems(t, srv, http.MethodPost, path+"/buyer", map[string]any{
			"buyer":   map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone},
			"consent": map[string]any{"accepted": true},
		})
	}()
	blockerPID := blocker.Conn().PgConn().PID()
	waitForDatabaseBlocker(t, ctx, pool, blockerPID, buyerDone)
	var buyerPID uint32
	if err := pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity WHERE $1::integer = ANY(pg_blocking_pids(pid))`,
		int32(blockerPID)).Scan(&buyerPID); err != nil {
		t.Fatal(err)
	}

	putDone := make(chan struct{})
	var putReply *httptest.ResponseRecorder
	go func() {
		defer close(putDone)
		putReply = callCheckoutShopItems(t, srv, http.MethodPut, path+"/shop-items", map[string]any{
			"shop_items":    []any{checkoutShopItem(f.sessionID, variant, 2)},
			"age_confirmed": true, "lines_version": products.LinesVersion,
		})
	}()
	waitForDatabaseBlocker(t, ctx, pool, buyerPID, putDone)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range []chan struct{}{buyerDone, putDone} {
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("concurrent checkout requests did not finish: %v", ctx.Err())
		}
	}
	if buyerReply.Code != http.StatusOK || putReply.Code != http.StatusOK {
		t.Fatalf("buyer = %d %s, PUT = %d %s", buyerReply.Code, buyerReply.Body, putReply.Code, putReply.Body)
	}
	var email string
	var total int64
	if err := pool.QueryRow(ctx, `SELECT buyer_email, total FROM shop_orders WHERE checkout_session_id = $1`, csID).
		Scan(&email, &total); err != nil || email != f.buyerMail || total != 1400 {
		t.Fatalf("linked products after both requests = %q, %d, %v", email, total, err)
	}
}

func TestCheckoutShopItemsDirectStartPriceRaceReleasesTickets(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(t.Context()) }()
	if _, err := blocker.Exec(ctx, `UPDATE shop_variants SET price_minor = 800 WHERE id = $1`, variant); err != nil {
		t.Fatal(err)
	}

	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["age_confirmed"] = true
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	body["consent"] = map[string]any{"accepted": true}
	body["return_url"] = hostedTicketsBaseURL + "/embed"
	path := "/v1/public/feeds/" + f.feedToken + "/checkout/start"
	done := make(chan struct{})
	var reply *httptest.ResponseRecorder
	go func() {
		defer close(done)
		reply = callCheckoutShopItems(t, srv, http.MethodPost, path, body)
	}()
	// Quote read the old price. The final stock check waits for the update.
	waitForDatabaseBlocker(t, ctx, pool, blocker.Conn().PgConn().PID(), done)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("checkout start did not finish: %v", ctx.Err())
	}
	requireShopCartError(t, reply.Code, reply.Body.Bytes(), http.StatusConflict, "checkout.price_changed")
	var reservations, heldTickets int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM reservations WHERE session_id = $1),
		       (SELECT COALESCE(sum(capacity_held), 0) FROM inventory_ledger WHERE session_id = $1)`,
		f.sessionID).Scan(&reservations, &heldTickets); err != nil || reservations != 0 || heldTickets != 0 {
		t.Fatalf("after price conflict: reservations = %d, held tickets = %d, err = %v", reservations, heldTickets, err)
	}
	delete(body, "shop_items")
	retry := callCheckoutShopItems(t, srv, http.MethodPost, path, body)
	if retry.Code != http.StatusCreated {
		t.Fatalf("retry with tickets only = %d %s", retry.Code, retry.Body)
	}
}

// A recovered checkout with linked goods still owes tickets + goods, once:
// recover and the status show that sum, no second page or shop order is
// made, and the page opened at start is paid for that sum exactly.
func TestPayableTotalRecoverChargesTicketsAndGoodsOnce(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f, variant, _ := newCheckoutShopItemsFixture(t, pool)
	provider := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, provider)
	q := gen.New(pool)

	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 2)}
	body["age_confirmed"] = true
	body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	status, raw := f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
	var start hostedStartResponse
	if err := json.Unmarshal(raw, &start); err != nil || status != http.StatusCreated || start.RedirectURL == "" {
		t.Fatalf("checkout/start = %d %s", status, raw)
	}
	csID := uuid.MustParse(start.CheckoutSession.ID)
	cs, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatal(err)
	}
	tickets, goods, err := hcheckout.PayableTotal(ctx, pool, cs)
	if err != nil || tickets <= 0 || goods != 1400 {
		t.Fatalf("payable before recover: tickets %d, goods %d, err %v", tickets, goods, err)
	}
	want := tickets + goods

	// Recovery must return the same live hold and keep the original payment page.
	rec := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/checkout/"+start.CheckoutToken+"/recover", map[string]any{})
	var recovered struct {
		CheckoutSession struct {
			ReservationID string `json:"reservation_id"`
			Subtotal      int64  `json:"subtotal"`
			Total         int64  `json:"total"`
		} `json:"checkout_session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &recovered); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("recover = %d %s", rec.Code, rec.Body)
	}
	if recovered.CheckoutSession.Total != want || cs.Subtotal == nil ||
		recovered.CheckoutSession.Subtotal != *cs.Subtotal+goods ||
		recovered.CheckoutSession.ReservationID != cs.ReservationID.String() {
		t.Fatalf("recover answered %s; want total %d (tickets %d + goods %d) on the same hold", rec.Body, want, tickets, goods)
	}
	_, publicJSON := getEmbeddedStatusAt(t, srv, "/v1/public/checkout/"+start.CheckoutToken)
	var public struct {
		Status string `json:"status"`
		Total  int64  `json:"total"`
	}
	if err := json.Unmarshal([]byte(publicJSON), &public); err != nil || public.Total != want || public.Status != "pending" {
		t.Fatalf("status after recover = %s, want pending with total %d", publicJSON, want)
	}

	// The page opened at start is the only one and is paid for the sum.
	pi := payViaAllPay(t, srv, provider, f, q, csID)
	if pi.Amount != want || pi.ShopAmount != goods {
		t.Fatalf("intent amount %d (goods %d), want %d (goods %d)", pi.Amount, pi.ShopAmount, want, goods)
	}
	provider.mu.Lock()
	pages := len(provider.orders)
	provider.mu.Unlock()
	intents := intentsOf(t, ctx, pool, csID.String())
	if pages != 1 || len(intents) != 1 || intents[0].State != "succeeded" || intents[0].Amount != want {
		t.Fatalf("payment pages %d, intents %+v; want one page and one succeeded intent of %d", pages, intents, want)
	}
	var orderStatus string
	var shopOrders int
	var shopTotal int64
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT status FROM orders WHERE checkout_session_id = $1),
		(SELECT count(*) FROM shop_orders WHERE checkout_session_id = $1),
		(SELECT COALESCE(sum(total), 0)::bigint FROM shop_orders WHERE checkout_session_id = $1)`, csID).
		Scan(&orderStatus, &shopOrders, &shopTotal); err != nil || orderStatus != "paid" || shopOrders != 1 || shopTotal != goods {
		t.Fatalf("after payment: order %q, shop orders %d of %d total, err %v", orderStatus, shopOrders, shopTotal, err)
	}
}
