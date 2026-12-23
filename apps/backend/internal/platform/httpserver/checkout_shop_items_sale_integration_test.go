//go:build integration

package httpserver

// Products of the shared tickets+shop cart during a shop sale (spec 71): the
// feed, the quote, checkout/start, the payment and the products edit all
// charge the sale price, and the order line records the sale.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

// insertCartSale publishes an active sale on the cart fixture's product:
// 15 percent off, or a fixed price of 500 for the variant (regular 700).
func insertCartSale(t *testing.T, pool *pgxpool.Pool, org, variant uuid.UUID, kind string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if kind == "percent" {
		shopCartExec(t, pool, `INSERT INTO shop_sales (id, org_id, title, state, discount_kind, percent, scope, starts_at, ends_at)
			VALUES ($1, $2, 'Cart sale', 'published', 'percent', 15, 'all', now() - interval '1 hour', now() + interval '1 hour')`, id, org)
		return id
	}
	shopCartExec(t, pool, `INSERT INTO shop_sales (id, org_id, title, state, discount_kind, scope, starts_at, ends_at)
		VALUES ($1, $2, 'Cart sale', 'published', 'fixed_price', 'selected', now() - interval '1 hour', now() + interval '1 hour')`, id, org)
	shopCartExec(t, pool, `INSERT INTO shop_sale_items (sale_id, product_id, variant_id, price_minor)
		SELECT $1, product_id, id, 500 FROM shop_variants WHERE id = $2`, id, variant)
	return id
}

// feedCartPrice is the product price the public event page shows.
func feedCartPrice(t *testing.T, srv *Server, f *allpayFixture, variant uuid.UUID) int64 {
	t.Helper()
	w := callCheckoutShopItems(t, srv, http.MethodGet, "/v1/public/feeds/"+f.feedToken+"/events/"+f.eventID.String(), nil)
	var body struct {
		Event struct {
			ShopOffers struct {
				Items []struct {
					Variants []struct {
						ID         uuid.UUID `json:"id"`
						PriceMinor int64     `json:"price_minor"`
					} `json:"variants"`
				} `json:"items"`
			} `json:"shop_offers"`
		} `json:"event"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
		t.Fatalf("feed event = %d %s", w.Code, w.Body)
	}
	for _, item := range body.Event.ShopOffers.Items {
		for _, v := range item.Variants {
			if v.ID == variant {
				return v.PriceMinor
			}
		}
	}
	t.Fatalf("the feed does not offer the product: %s", w.Body)
	return 0
}

// requireCartLine checks the checkout's only pending shop order and its line.
// A nil sale means the regular price without a sale snapshot.
func requireCartLine(t *testing.T, pool *pgxpool.Pool, csID uuid.UUID, qty int32, unit int64, sale *uuid.UUID) {
	t.Helper()
	q := gen.New(pool)
	cs, err := q.GetCheckoutSessionByID(t.Context(), csID)
	if err != nil {
		t.Fatal(err)
	}
	orders, err := q.ListLinkedShopOrders(t.Context(), csID, cs.OrgID)
	if err != nil || len(orders) != 1 || orders[0].Total != unit*int64(qty) {
		t.Fatalf("shop orders = %+v, %v; want one with total %d", orders, err, unit*int64(qty))
	}
	lines, err := q.ListShopOrderItems(t.Context(), []uuid.UUID{orders[0].ID})
	if err != nil || len(lines) != 1 || lines[0].Qty != qty || lines[0].UnitPriceMinor != unit || lines[0].TotalMinor != orders[0].Total {
		t.Fatalf("shop order lines = %+v, %v; want %d at %d", lines, err, qty, unit)
	}
	line := lines[0]
	if sale == nil {
		if line.SaleID != nil || line.ListPriceMinor != nil {
			t.Fatalf("a regular-price line names a sale: %+v", line)
		}
		return
	}
	if line.SaleID == nil || *line.SaleID != *sale || line.ListPriceMinor == nil || *line.ListPriceMinor != 700 {
		t.Fatalf("sale snapshot = %+v, want sale %s and list price 700", line, *sale)
	}
}

func TestCheckoutShopItemsSaleFeedQuoteStartPay(t *testing.T) {
	const ended = `UPDATE shop_sales SET ends_at = now() - interval '1 second' WHERE id = $1`
	const stopped = `UPDATE shop_sales SET state = 'stopped', stopped_at = now() WHERE id = $1`
	for _, tc := range []struct {
		name, kind, after string
		unit              int64
	}{
		{"percent", "percent", "", 595},
		{"fixed price", "fixed_price", "", 500},
		{"ended", "percent", ended, 700},
		{"stopped", "fixed_price", stopped, 700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := integrationPool(t)
			f, variant, _ := newCheckoutShopItemsFixture(t, pool)
			provider := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, provider)
			saleID := insertCartSale(t, pool, f.orgID, variant, tc.kind)
			sale := &saleID
			if tc.after != "" {
				shopCartExec(t, pool, tc.after, saleID)
				sale = nil
			}
			shown := feedCartPrice(t, srv, f, variant)
			if shown != tc.unit {
				t.Fatalf("feed price = %d, want %d", shown, tc.unit)
			}

			body := f.gaCart(1, "", "")
			tickets := f.mustQuote(t, srv, body).Pricing.Total
			body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 2)}
			body["age_confirmed"] = true
			status, raw := f.quote(t, srv, body)
			var quoted struct {
				Shop shopCartHTTPReply `json:"shop"`
			}
			want := tickets + 2*shown
			if err := json.Unmarshal(raw, &quoted); err != nil || status != http.StatusOK ||
				quoted.Shop.ShopTotal != 2*shown || quoted.Shop.Total != want {
				t.Fatalf("quote = %d %s, want total %d", status, raw, want)
			}

			body["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
			if sale != nil {
				body["expected_total"] = tickets + 2*700
				status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
				requireShopCartError(t, status, raw, http.StatusConflict, "checkout.price_changed")
			}
			body["expected_total"] = want // from the feed price alone
			status, raw = f.postJSON(t, srv, f.feedToken, "/checkout/start", body)
			var started struct {
				hostedStartResponse
				Shop shopCartHTTPReply `json:"shop"`
			}
			if err := json.Unmarshal(raw, &started); err != nil || status != http.StatusCreated ||
				started.RedirectURL == "" || started.Shop.ShopTotal != 2*shown || started.Shop.Total != want {
				t.Fatalf("start = %d %s, want total %d", status, raw, want)
			}
			csID := uuid.MustParse(started.CheckoutSession.ID)
			requireCartLine(t, pool, csID, 2, tc.unit, sale)

			// A sale that ends while the buyer pays does not move the price.
			if sale != nil {
				shopCartExec(t, pool, ended, saleID)
			}
			rec := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/checkout/"+started.CheckoutToken+"/recover", map[string]any{})
			var recovered struct {
				CheckoutSession struct {
					Total int64 `json:"total"`
				} `json:"checkout_session"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &recovered); err != nil || rec.Code != http.StatusOK || recovered.CheckoutSession.Total != want {
				t.Fatalf("recover = %d %s, want total %d", rec.Code, rec.Body, want)
			}
			pi := payViaAllPay(t, srv, provider, f, gen.New(pool), csID)
			if pi.Amount != want || pi.ShopAmount != 2*shown {
				t.Fatalf("payment = %d (products %d), want %d (products %d)", pi.Amount, pi.ShopAmount, want, 2*shown)
			}
			var paid string
			if err := pool.QueryRow(t.Context(), `SELECT status FROM shop_orders WHERE checkout_session_id = $1`, csID).Scan(&paid); err != nil || paid != "paid" {
				t.Fatalf("shop order after payment = %q, %v", paid, err)
			}
			requireCartLine(t, pool, csID, 2, tc.unit, sale)
		})
	}
}

func TestCheckoutShopItemsSaleEdit(t *testing.T) {
	for _, tc := range []struct {
		kind string
		unit int64
	}{{"percent", 595}, {"fixed_price", 500}} {
		t.Run(tc.kind, func(t *testing.T) {
			pool := integrationPool(t)
			f, variant, srv := newCheckoutShopItemsFixture(t, pool)
			// Prepared at the regular price; the sale starts afterwards.
			started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
			csID := uuid.MustParse(started.CheckoutSession.ID)
			requireCartLine(t, pool, csID, 1, 700, nil)
			saleID := insertCartSale(t, pool, f.orgID, variant, tc.kind)

			version := products.LinesVersion
			edit := func(qty int, unit int64, sale *uuid.UUID) {
				t.Helper()
				w := callCheckoutShopItems(t, srv, http.MethodPut, "/v1/public/checkout/"+started.CheckoutToken+"/shop-items", map[string]any{
					"shop_items":    []any{checkoutShopItem(f.sessionID, variant, qty)},
					"age_confirmed": true, "lines_version": version,
				})
				var reply shopItemsEditReply
				if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != http.StatusOK || reply.LinesVersion == nil ||
					reply.Shop.ShopTotal != unit*int64(qty) || reply.Shop.Total != products.TicketTotal+unit*int64(qty) {
					t.Fatalf("PUT shop-items = %d %s, want %d at %d", w.Code, w.Body, qty, unit)
				}
				version = *reply.LinesVersion
				requireCartLine(t, pool, csID, int32(qty), unit, sale)
			}
			edit(2, tc.unit, &saleID)

			// The saved cart keeps the price of its last edit.
			shopCartExec(t, pool, `UPDATE shop_sales SET state = 'stopped', stopped_at = now() WHERE id = $1`, saleID)
			status, raw := f.quote(t, srv, map[string]any{"session_id": f.sessionID, "checkout_token": started.CheckoutToken})
			var saved shopItemsEditReply
			if err := json.Unmarshal(raw, &saved); err != nil || status != http.StatusOK || saved.Shop.ShopTotal != 2*tc.unit {
				t.Fatalf("saved quote = %d %s, want products %d", status, raw, 2*tc.unit)
			}
			edit(2, 700, nil)
		})
	}
}

// Products added to a paid ticket order cost the sale price of the catalog,
// and the order line records the sale.
func TestMyTicketsTopUpSale(t *testing.T) {
	for _, tc := range []struct {
		kind string
		unit int64
	}{{"percent", 595}, {"fixed_price", 500}} {
		t.Run(tc.kind, func(t *testing.T) {
			pool := integrationPool(t)
			ctx := t.Context()
			f, variant, _ := newCheckoutShopItemsFixture(t, pool)
			provider := newStubAllPayServer(t, f)
			srv := allpayServer(t, pool, provider)
			q := gen.New(pool)

			// A paid ticket order with issued tickets.
			code, raw := f.startCheckout(t, srv, hostedTicketsBaseURL+"/my-tickets")
			var start hostedStartResponse
			if err := json.Unmarshal(raw, &start); err != nil || code != http.StatusCreated {
				t.Fatalf("ticket checkout = %d %s", code, raw)
			}
			csID := uuid.MustParse(start.CheckoutSession.ID)
			payViaAllPay(t, srv, provider, f, q, csID)
			cs, err := q.GetCheckoutSessionByID(ctx, csID)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, sql := range []string{
					`UPDATE order_items SET ticket_id = NULL WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)`,
					`DELETE FROM barcodes WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)`,
					`DELETE FROM tickets WHERE checkout_session_id = $1`,
				} {
					if _, err := pool.Exec(context.Background(), sql, csID); err != nil {
						t.Error(err)
					}
				}
			})
			if _, err := srv.ticketsHandler().IssueTicketsForCheckout(ctx, cs); err != nil {
				t.Fatal(err)
			}
			order, err := q.GetOrderByCheckoutSession(ctx, csID)
			if err != nil {
				t.Fatal(err)
			}
			token, err := mytickets.NewToken()
			if err != nil {
				t.Fatal(err)
			}
			shopCartExec(t, pool, `INSERT INTO my_tickets_sessions (org_id, email_normalized, token_hash, expires_at)
				VALUES ($1, $2, $3, now() + interval '1 hour')`, f.orgID, f.buyerMail, mytickets.HashToken(token))
			call := func(method string, body any) *httptest.ResponseRecorder {
				t.Helper()
				payload, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(method, "/v1/public/my-tickets/orders/"+order.ID.String()+"/shop-topup", bytes.NewReader(payload))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.router.ServeHTTP(rec, req)
				return rec
			}

			saleID := insertCartSale(t, pool, f.orgID, variant, tc.kind)
			w := call(http.MethodGet, nil)
			var catalog struct {
				Offers []struct {
					VariantID  uuid.UUID `json:"variant_id"`
					PriceMinor int64     `json:"price_minor"`
				} `json:"offers"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil || w.Code != http.StatusOK || len(catalog.Offers) != 1 ||
				catalog.Offers[0].VariantID != variant || catalog.Offers[0].PriceMinor != tc.unit {
				t.Fatalf("catalog = %d %s, want the product at %d", w.Code, w.Body, tc.unit)
			}
			want := 2 * catalog.Offers[0].PriceMinor
			body := map[string]any{
				"items":         []any{map[string]any{"variant_id": variant, "qty": 2}},
				"age_confirmed": true, "expected_subtotal_minor": 2 * 700, "return_url": hostedTicketsBaseURL + "/my-tickets",
			}
			w = call(http.MethodPost, body)
			requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusConflict, "shop.price_changed")
			body["expected_subtotal_minor"] = want
			w = call(http.MethodPost, body)
			var created struct {
				Token string `json:"order_token"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusCreated || created.Token == "" {
				t.Fatalf("top-up = %d %s", w.Code, w.Body)
			}
			products, err := q.GetShopOrderByToken(ctx, created.Token)
			if err != nil || products.Origin != "ticket_topup" || products.Total != want || products.PaymentIntentID == nil {
				t.Fatalf("top-up order: origin %q, total %d, err %v; want total %d", products.Origin, products.Total, err, want)
			}
			pi, err := q.GetPaymentIntentByID(ctx, *products.PaymentIntentID)
			if err != nil || pi.Amount != want {
				t.Fatalf("top-up payment = %d, %v; want %d", pi.Amount, err, want)
			}
			lines, err := q.ListShopOrderItems(ctx, []uuid.UUID{products.ID})
			if err != nil || len(lines) != 1 || lines[0].Qty != 2 || lines[0].UnitPriceMinor != tc.unit || lines[0].TotalMinor != want ||
				lines[0].SaleID == nil || *lines[0].SaleID != saleID || lines[0].ListPriceMinor == nil || *lines[0].ListPriceMinor != 700 {
				t.Fatalf("top-up lines = %+v, %v; want unit %d, sale %s, list price 700", lines, err, tc.unit, saleID)
			}
		})
	}
}

// A sale stopped between the pricing and the confirmation of a checkout from
// held seats refuses the old total, keeps the seats held and writes nothing.
func TestCheckoutShopItemsSaleStoppedDuringHoldStart(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newSeatHoldFixture(t, ctx, pool, "sale-hold")
	t.Cleanup(f.cleanup)
	pay := &allpayFixture{hostedOrgFixture: f.hostedOrgFixture, login: "sale-hold", apiKey: "test-sale-hold"}
	shopCartExec(t, pool, `UPDATE sales_channels SET provider = 'allpay' WHERE id = $1`, f.channelID)
	shopCartExec(t, pool, `UPDATE payment_provider_configs SET provider = 'allpay',
		secrets = jsonb_build_object('merchant_id', $2::text, 'secret_key', $3::text) WHERE id = $1`, f.configID, pay.login, pay.apiKey)
	shopCartExec(t, pool, `UPDATE sessions SET currency = 'ILS' WHERE id = $1`, f.sessionID)
	shopCartExec(t, pool, `UPDATE ticket_tiers SET currency = 'ILS' WHERE session_id = $1`, f.sessionID)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	saleID := insertCartSale(t, pool, f.orgID, variant, "percent")
	srv := allpayServer(t, pool, newStubAllPayServer(t, pay))

	cart := map[string]any{
		"session_id": f.sessionID, "hold_token": f.holdToken,
		"shop_items": []any{checkoutShopItem(f.sessionID, variant, 2)}, "age_confirmed": true,
	}
	quote := func(unit int64) int64 {
		t.Helper()
		status, raw := f.quote(t, srv, cart)
		var reply shopItemsEditReply
		if err := json.Unmarshal(raw, &reply); err != nil || status != http.StatusOK || reply.Shop.ShopTotal != 2*unit {
			t.Fatalf("quote = %d %s, want products at %d", status, raw, unit)
		}
		return reply.Shop.Total
	}
	type holdState struct {
		State       string
		Expires     string
		SeatsHeld   int
		Checkouts   int
		ShopOrders  int
		PaymentRows int
	}
	readHold := func() holdState {
		t.Helper()
		var s holdState
		if err := pool.QueryRow(ctx, `SELECT r.state, r.expires_at::text,
			(SELECT count(*) FROM session_seats WHERE reservation_id = r.id AND status = 'held'),
			(SELECT count(*) FROM checkout_sessions WHERE reservation_id = r.id),
			(SELECT count(*) FROM shop_orders WHERE org_id = r.org_id),
			(SELECT count(*) FROM payment_intents WHERE org_id = r.org_id)
			FROM reservations r WHERE r.id = $1`, f.reservationID).
			Scan(&s.State, &s.Expires, &s.SeatsHeld, &s.Checkouts, &s.ShopOrders, &s.PaymentRows); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := readHold()
	if before.SeatsHeld != 2 || before.Checkouts+before.ShopOrders+before.PaymentRows != 0 {
		t.Fatalf("hold before start = %+v", before)
	}

	hooked := 0
	srv.holdPricedHook = func(uuid.UUID) {
		hooked++
		shopCartExec(t, pool, `UPDATE shop_sales SET state = 'stopped', stopped_at = now() WHERE id = $1`, saleID)
	}
	saleTotal := quote(595)
	cart["expected_total"] = saleTotal
	cart["buyer"] = map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	status, _, raw := postHoldStart(t, srv, f, cart)
	requireShopCartError(t, status, raw, http.StatusConflict, "checkout.price_changed")
	if hooked != 1 {
		t.Fatalf("the sale was stopped %d times; the start was not refused at the confirmation", hooked)
	}
	if after := readHold(); after != before {
		t.Fatalf("hold after the refusal = %+v, want it unchanged %+v", after, before)
	}

	srv.holdPricedHook = nil
	regular := quote(700)
	if regular != saleTotal+2*(700-595) {
		t.Fatalf("regular total = %d, sale total = %d", regular, saleTotal)
	}
	cart["expected_total"] = regular
	status, _, raw = postHoldStart(t, srv, f, cart)
	var started struct {
		hostedStartResponse
		Shop shopCartHTTPReply `json:"shop"`
	}
	if err := json.Unmarshal(raw, &started); err != nil || status != http.StatusCreated || started.RedirectURL == "" || started.Shop.Total != regular {
		t.Fatalf("retry = %d %s, want total %d", status, raw, regular)
	}
	csID := uuid.MustParse(started.CheckoutSession.ID)
	requireCartLine(t, pool, csID, 2, 700, nil)
	pi, err := gen.New(pool).GetPaymentIntentByProviderID(ctx, csID.String())
	if err != nil || pi.Amount != regular || pi.ShopAmount != 1400 {
		t.Fatalf("payment = %d (products %d), %v; want %d (products 1400)", pi.Amount, pi.ShopAmount, err, regular)
	}
	if after := readHold(); after.SeatsHeld != 2 || after.Checkouts != 1 {
		t.Fatalf("hold after the retry = %+v", after)
	}
}
