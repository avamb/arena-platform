//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// addFreeCartProduct offers a second product priced at zero on the fixture's
// event and returns its variant.
func addFreeCartProduct(t *testing.T, pool *pgxpool.Pool, orgID, eventID uuid.UUID) uuid.UUID {
	t.Helper()
	product, variant := uuid.New(), uuid.New()
	shopCartExec(t, pool, `INSERT INTO shop_products (id, org_id, slug, title, status, kind)
		VALUES ($1, $2, 'free-gift', 'Free gift', 'active', 'physical')`, product, orgID)
	shopCartExec(t, pool, `INSERT INTO shop_variants (id, product_id, title, price_minor, stock, track_stock)
		VALUES ($1, $2, 'Default', 0, 4, true)`, variant, product)
	shopCartExec(t, pool, `INSERT INTO event_shop_offers (org_id, event_id, product_id)
		VALUES ($1, $2, $3)`, orgID, eventID, product)
	return variant
}

// A cart with a free and a paid product: the provider page carries only the
// lines with an amount, and those lines add up to the payment amount.
func TestPayableTotalFreeAndPaidProductHaveNoZeroLine(t *testing.T) {
	pool := integrationPool(t)
	f, paid, _ := newCheckoutShopItemsFixture(t, pool)
	free := addFreeCartProduct(t, pool, f.orgID, f.eventID)
	provider := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, provider)

	body := f.gaCart(1, "", "")
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, paid, 2), checkoutShopItem(f.sessionID, free, 1)}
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
	var freeLines int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM shop_order_items i JOIN shop_orders o ON o.id = i.order_id
		WHERE o.checkout_session_id = $1 AND i.total_minor = 0`, cs.ID).Scan(&freeLines); err != nil || freeLines != 1 {
		t.Fatalf("the free product is not in the linked order: %d, %v", freeLines, err)
	}
	pi, err := q.GetPaymentIntentByProviderID(t.Context(), cs.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	tickets, products, err := hcheckout.PayableTotal(t.Context(), pool, cs)
	if err != nil || products != 1400 || pi.Amount != tickets+products || pi.ShopAmount != products {
		t.Fatalf("tickets = %d, products = %d, intent = %+v, error = %v", tickets, products, pi, err)
	}
	items := provider.last(t)["items"].([]any)
	var sum int64
	for i, item := range items {
		fields := item.(map[string]any)
		price, ok := allpay.MajorToMinor(fmt.Sprint(fields["price"]))
		if !ok || price <= 0 || strings.Contains(fmt.Sprint(fields["name"]), "Free gift") {
			t.Fatalf("provider line %d = %+v: a zero line reached the payment page", i, fields)
		}
		sum += price
	}
	if sum != pi.Amount {
		t.Fatalf("provider lines total %d, the payment is %d", sum, pi.Amount)
	}
}

// GET /v1/checkout/{id}/price-breakdown of a checkout with a linked product
// shows the product in the subtotal and the whole payable total.
func TestPriceBreakdownWithLinkedProduct(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	started, products := prepareCheckoutWithShopItems(t, srv, f, variant)
	csID := uuid.MustParse(started.CheckoutSession.ID)
	cs, err := gen.New(pool).GetCheckoutSessionByID(t.Context(), csID)
	if err != nil || cs.Subtotal == nil || cs.Total == nil {
		t.Fatalf("checkout = %+v, %v", cs, err)
	}

	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", csID.String())
	req := httptest.NewRequest(http.MethodGet, "/v1/checkout/"+csID.String()+"/price-breakdown", nil)
	req = req.WithContext(auth.WithSuperadminOrgAccess(context.WithValue(req.Context(), chi.RouteCtxKey, rctx)))
	rec := httptest.NewRecorder()
	srv.handlePriceBreakdown(rec, req)
	var reply struct {
		PriceBreakdown struct {
			Subtotal int64  `json:"subtotal"`
			Total    int64  `json:"total"`
			Currency string `json:"currency"`
		} `json:"price_breakdown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("price-breakdown = %d %s", rec.Code, rec.Body)
	}
	bd := reply.PriceBreakdown
	if bd.Subtotal != *cs.Subtotal+700 || bd.Total != *cs.Total+700 || bd.Total != products.Total {
		t.Fatalf("breakdown = %+v, ticket subtotal %d, ticket total %d, cart total %d",
			bd, *cs.Subtotal, *cs.Total, products.Total)
	}
}

// sharedCartFallbackSetup starts an embedded checkout and links a 700 product
// order to it, with the embedded payment already asking for that amount.
func sharedCartFallbackSetup(t *testing.T, pool *pgxpool.Pool, srv *Server, f *hostedOrgFixture) (embeddedStartResponse, gen.PaymentIntentRow) {
	t.Helper()
	start := startOne(t, srv, f, []string{"stripe_elements"})
	csID := uuid.MustParse(start.CheckoutSess.ID)
	intent := intentsOf(t, t.Context(), pool, start.CheckoutSess.ID)[0]
	shopID := uuid.New()
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM shop_orders WHERE id = $1`, shopID); err != nil {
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
	shopCartExec(t, pool, `UPDATE payment_intents SET amount = amount + 700, shop_amount = 700 WHERE id = $1`, intent.ID)
	intent.Amount += 700
	if c, ok := stubSessionCharges.Load(*intent.ProviderPaymentID); ok {
		stubSessionCharges.Store(*intent.ProviderPaymentID, stubCharge{amount: intent.Amount, currency: c.(stubCharge).currency})
	}
	return start, intent
}

// waitForLockWaiter waits until another backend of this database waits on a
// row lock in a statement that touches the given table.
func waitForLockWaiter(t *testing.T, pool *pgxpool.Pool, table string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock' AND query ILIKE '%' || $1 || '%'`, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no backend started waiting on %s", table)
}

// The hosted fallback takes the replaced payment row before the checkout, as
// the payment webhook does. A transaction that holds the payment row and then
// asks for the checkout (the webhook's order) must get it while the fallback
// waits, and both then finish.
func TestHostedFallbackLockOrderMatchesWebhook(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f, _ := embeddedFixture(t, ctx, pool, "cart-lock-order")
	t.Cleanup(f.cleanup)
	stripe := newStubStripe(t)
	srv := buildEmbeddedServer(t, pool, stripe.baseURL(), true)
	start, intent := sharedCartFallbackSetup(t, pool, srv, f)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM payment_intents WHERE id = $1 FOR UPDATE`, intent.ID); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		code int
		body map[string]any
	}
	done := make(chan answer, 1)
	go func() {
		code, body := postHostedFallback(t, srv, start.CheckoutToken)
		done <- answer{code, body}
	}()
	waitForLockWaiter(t, pool, "payment_intents")
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM checkout_sessions WHERE id = $1 FOR UPDATE`,
		uuid.MustParse(start.CheckoutSess.ID)); err != nil {
		t.Fatalf("the checkout was held by the fallback while it waited for the payment row: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.code != http.StatusOK {
			t.Fatalf("/hosted = %d %v", got.code, got.body)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("/hosted did not finish")
	}
	attempts := intentsOf(t, ctx, pool, start.CheckoutSess.ID)
	if len(attempts) != 2 || attempts[0].Amount != intent.Amount || attempts[0].ShopAmount != 700 {
		t.Fatalf("intents after the fallback = %+v", attempts)
	}
}

// The real race, repeated: the hosted fallback and the paid webhook of the
// embedded payment arrive together. Neither may fail on a deadlock.
func TestHostedFallbackRacesPaidWebhook(t *testing.T) {
	pool := integrationPool(t)
	const rounds = 8
	for i := 0; i < rounds; i++ {
		t.Run(fmt.Sprintf("round %d", i), func(t *testing.T) {
			ctx := t.Context()
			f, _ := embeddedFixture(t, ctx, pool, fmt.Sprintf("cart-race-%d", i))
			t.Cleanup(f.cleanup)
			stripe := newStubStripe(t)
			srv := buildEmbeddedServer(t, pool, stripe.baseURL(), true)
			start, intent := sharedCartFallbackSetup(t, pool, srv, f)
			event := sessionCompletedEvent(*intent.ProviderPaymentID, "pi_race_"+uuid.NewString()[:8], "paid")

			var wg sync.WaitGroup
			gate := make(chan struct{})
			var fallbackCode, webhookCode int
			var fallbackBody map[string]any
			var webhookBody []byte
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-gate
				fallbackCode, fallbackBody = postHostedFallback(t, srv, start.CheckoutToken)
			}()
			go func() {
				defer wg.Done()
				<-gate
				webhookCode, webhookBody = postSignedWebhook(t, srv, event, f.webhookSecret)
			}()
			close(gate)
			wg.Wait()

			if webhookCode >= 500 {
				t.Fatalf("webhook = %d %s", webhookCode, webhookBody)
			}
			if fallbackCode >= 500 {
				t.Fatalf("/hosted = %d %v", fallbackCode, fallbackBody)
			}
			if strings.Contains(string(webhookBody), "deadlock") || strings.Contains(fmt.Sprint(fallbackBody), "deadlock") {
				t.Fatalf("deadlock: webhook %s, /hosted %v", webhookBody, fallbackBody)
			}
			var succeeded int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM payment_intents
				WHERE checkout_session_id = $1 AND state = 'succeeded'`, uuid.MustParse(start.CheckoutSess.ID)).Scan(&succeeded); err != nil || succeeded != 1 {
				t.Fatalf("succeeded payments = %d, %v; webhook %d %s, /hosted %d %v",
					succeeded, err, webhookCode, webhookBody, fallbackCode, fallbackBody)
			}
		})
	}
}
