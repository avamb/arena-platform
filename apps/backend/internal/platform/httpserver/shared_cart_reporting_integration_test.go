//go:build integration

package httpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesnotify"
)

func TestSharedCartTicketRevenue(t *testing.T) {
	ctx := t.Context()
	e := newDashEnv(t, "CARTREPORT")
	f := e.f
	q := gen.New(f.pool)
	shopID, link := uuid.New(), uuid.New()
	var event uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT event_id FROM sessions WHERE id = $1`, f.session).Scan(&event); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO sales_links (id, org_id, code, target_kind, label)
		VALUES ($1, $2, translate(left($1::uuid::text,7),'01','gh'), 'org_page', 'Cart')`, link, e.org)
	t.Cleanup(func() {
		e.exec(t, `UPDATE orders SET sales_link_id = NULL WHERE id = $1`, f.order)
		e.exec(t, `DELETE FROM sales_links WHERE id = $1`, link)
		e.exec(t, `DELETE FROM refunds WHERE payment_intent_id = $1`, f.pay)
		e.exec(t, `DELETE FROM shop_orders WHERE id = $1`, shopID)
	})
	e.exec(t, `UPDATE orders SET sales_link_id = $2 WHERE id = $1`, f.order, link)
	e.exec(t, `UPDATE payment_intents SET amount = 5700, shop_amount = 700 WHERE id = $1`, f.pay)
	e.exec(t, `INSERT INTO shop_orders (id, org_id, order_token, status, currency, subtotal, total, payment_intent_id,
		paid_at, origin, checkout_session_id, pickup_session_id, delivery_kind, ticket_order_id)
		VALUES ($1,$2,$3,'paid','EUR',700,700,$4,now(),'ticket_cart',$5,$6,'pickup',$7)`,
		shopID, e.org, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), f.pay, f.cs, f.session, f.order)
	cart, err := salesnotify.NewPGStore(f.pool).TicketCart(ctx, e.org.String(), f.order.String())
	if err != nil || cart.Order.Total != 700 {
		t.Fatalf("notification products = %d, %v", cart.Order.Total, err)
	}
	e.exec(t, `INSERT INTO refunds (payment_intent_id, org_id, order_id, shop_order_id, amount, currency, state, origin)
		VALUES ($1,$2,NULL,$3,700,'EUR','succeeded','provider_dashboard'),
		       ($1,$2,$4,NULL,2500,'EUR','succeeded','provider_dashboard')`, f.pay, e.org, shopID, f.order)
	r, err := q.ListSessionSummaryRefunds(ctx, []uuid.UUID{f.session})
	if err != nil || len(r) != 1 || r[0].Amount != 2500 || r[0].Refunds != 1 {
		t.Fatalf("session refunds = %+v, %v", r, err)
	}
	report, err := q.AggregateRefundsForEvent(ctx, event)
	if err != nil || report.Quantity != 1 || report.NetAmount != 2500 {
		t.Fatalf("event refunds = %+v, %v", report, err)
	}
	sources, err := q.ListSessionSummarySources(ctx, f.session, e.org)
	if err != nil || len(sources) != 1 || sources[0].Amount != 2500 {
		t.Fatalf("sources = %+v, %v", sources, err)
	}
	links, err := q.SalesLinkOrdersAggregate(ctx, link, e.org)
	if err != nil || len(links) != 1 || links[0].RevenueMinor != 2500 {
		t.Fatalf("links = %+v, %v", links, err)
	}
	now := time.Now().UTC()
	rows, err := q.ListFunnelServerRows(ctx, gen.FunnelWindow{EventID: event, OrgID: e.org, Zone: "UTC",
		From: now.Add(-24 * time.Hour), To: now.Add(24 * time.Hour)})
	if err != nil || len(rows) != 1 || rows[0].Revenue != 2500 {
		t.Fatalf("funnel = %+v, %v", rows, err)
	}
}

func TestSharedCartStoredConversionTotals(t *testing.T) {
	pool := integrationPool(t)
	f, variant, srv := newCheckoutShopItemsFixture(t, pool)
	shopCartExec(t, pool, `INSERT INTO org_conversion_settings
		(org_id, meta_pixel_id, meta_capi_token, ga4_measurement_id, ga4_api_secret)
		VALUES ($1,'1352226752766944','test-meta','G-TEST','test-ga')`, f.orgID)
	defer func() {
		shopCartExec(t, pool, `DELETE FROM conversion_deliveries WHERE org_id = $1`, f.orgID)
		shopCartExec(t, pool, `DELETE FROM org_conversion_settings WHERE org_id = $1`, f.orgID)
		shopCartExec(t, pool, `DELETE FROM checkout_buyer_contexts WHERE checkout_session_id IN
			(SELECT id FROM checkout_sessions WHERE org_id = $1)`, f.orgID)
	}()
	body := f.gaCart(2, "", "")
	body["prepare"] = true
	body["capabilities"] = []string{"stripe_elements"}
	body["shop_items"] = []any{checkoutShopItem(f.sessionID, variant, 1)}
	body["age_confirmed"] = true
	body["buyer_context"] = map[string]any{"tracking_consent": true, "tracking_consent_text_version": "v1", "ga_client_id": "1.2", "fbp": "fb.1.1.2"}
	w := callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/feeds/"+f.feedToken+"/checkout/start", body)
	var started struct {
		hostedStartResponse
		Shop shopCartHTTPReply `json:"shop"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil || w.Code != http.StatusCreated || started.Shop.ShopTotal != 700 {
		t.Fatalf("prepare = %d %s", w.Code, w.Body)
	}
	buyer := map[string]any{"email": f.buyerMail, "name": "Cart Buyer", "phone": f.buyerPhone}
	if code, out := attachBuyer(t, srv, started.CheckoutToken, buyer, nil); code != http.StatusOK {
		t.Fatalf("buyer = %d %v", code, out)
	}
	w = callCheckoutShopItems(t, srv, http.MethodPost, "/v1/public/checkout/"+started.CheckoutToken+"/payment-info", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("payment info = %d", w.Code)
	}
	for _, provider := range []string{"meta", "ga4"} {
		for _, kind := range []string{"accept_terms", "add_payment_info"} {
			var amount int64
			err := pool.QueryRow(t.Context(), `SELECT ((payload->>'value')::numeric * 100)::bigint FROM conversion_deliveries
				WHERE org_id=$1 AND provider=$2 AND kind=$3`, f.orgID, provider, kind).Scan(&amount)
			if err != nil || amount != started.Shop.Total {
				t.Errorf("%s %s = %d, want %d, %v", provider, kind, amount, started.Shop.Total, err)
			}
		}
	}
}
