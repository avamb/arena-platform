//go:build integration

package httpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func shopSaleNow(t *testing.T, f *shopFixture) time.Time {
	t.Helper()
	var now time.Time
	if err := f.pool.QueryRow(context.Background(), "SELECT now()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now.UTC()
}

func createShopSale(t *testing.T, f *shopFixture, start, end time.Time, slug, fields string) string {
	t.Helper()
	path := f.orgPath(f.orgA, "/sales")
	body := fmt.Sprintf(`{"title":"Special offer","page_slug":%q,"starts_at":%q,"ends_at":%q,%s}`,
		slug, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), fields)
	code, out, _ := f.do(http.MethodPost, path, f.ownerA, body)
	if code != http.StatusCreated || out["status"] != "draft" || out["show_countdown"] != true {
		t.Fatalf("create sale = %d %v", code, out)
	}
	return out["id"].(string)
}

func publishShopSale(t *testing.T, f *shopFixture, id string) {
	t.Helper()
	code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/sales/"+id+"/publish"), f.ownerA, `{"version":1}`)
	if code != http.StatusOK || out["state"] != "published" || out["version"] != float64(2) {
		t.Fatalf("publish sale = %d %v", code, out)
	}
}

func TestShopSalesCheckoutKeepsTheWinningPrice(t *testing.T) {
	ctx := context.Background()
	f := newShopFixture(t)
	product, variant := f.openShop(8990, 20)
	now := shopSaleNow(t, f)
	pctID := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "percentage", `"discount_kind":"percent","percent":15,"scope":"all"`)
	fixedID := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "special-price", fmt.Sprintf(
		`"discount_kind":"fixed_price","scope":"selected","items":[{"product_id":%q,"variant_id":%q,"price_minor":7000}]`, product, variant))
	publishShopSale(t, f, pctID)
	publishShopSale(t, f, fixedID)

	code, preview, _ := f.do(http.MethodGet, f.orgPath(f.orgA, "/sales/"+fixedID+"/preview"), f.ownerA, "")
	if code != http.StatusOK {
		t.Fatalf("preview = %d %v", code, preview)
	}
	previewLine := preview["items"].([]any)[0].(map[string]any)
	warnings := previewLine["warnings"].([]any)
	if previewLine["price_minor"] != float64(7000) || len(warnings) != 1 || warnings[0] != "overlap" {
		t.Fatalf("overlapping sale preview = %v", previewLine)
	}

	publicPath := "/v1/public/shop/" + f.orgASlug
	code, out, _ := f.do(http.MethodGet, publicPath, "", "")
	if code != http.StatusOK || out["server_now"] == nil {
		t.Fatalf("catalog = %d %v", code, out)
	}
	productJSON := out["products"].([]any)[0].(map[string]any)
	variantJSON := productJSON["variants"].([]any)[0].(map[string]any)
	if productJSON["price_min_minor"] != float64(7000) || variantJSON["price_minor"] != float64(7000) ||
		variantJSON["compare_at_minor"] != float64(8990) || variantJSON["sale"].(map[string]any)["sale_id"] != fixedID {
		t.Fatalf("catalog product = %v", productJSON)
	}

	checkout := func(expected int) (int, map[string]any, string) {
		t.Helper()
		email, phone := randomShopContact()
		code, out, _ := f.do(http.MethodPost, publicPath+"/checkout", "", fmt.Sprintf(`{
			"items":[{"variant_id":%q,"qty":2}],"expected_subtotal_minor":%d,
			"buyer":{"name":"Buyer","email":%q,"phone":%q},
			"ship":{"address1":"Main 1","city":"Haifa","postal":"3100000","country":"IL"},
			"return_url":%q}`, variant, expected, email, phone, shopTestBase+"/checkout"))
		return code, out, email
	}
	code, out, email := checkout(17980)
	if code != http.StatusConflict || shopErrCode(out) != "shop.price_changed" {
		t.Fatalf("checkout at an old price = %d %v", code, out)
	}
	details := out["error"].(map[string]any)["details"].(map[string]any)
	line := details["items"].([]any)[0].(map[string]any)
	if details["subtotal_minor"] != float64(14000) || line["variant_id"] != variant ||
		line["price_minor"] != float64(7000) || line["regular_price_minor"] != float64(8990) {
		t.Fatalf("updated prices = %v", details)
	}
	var orders, holds int
	err := f.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM shop_orders WHERE org_id = $1 AND buyer_email = $2),
		(SELECT count(*) FROM shop_stock_moves WHERE org_id = $1 AND variant_id = $3 AND reason = 'reserve')`,
		f.orgA, email, uuid.MustParse(variant)).Scan(&orders, &holds)
	if err != nil || orders != 0 || holds != 0 {
		t.Fatalf("mismatch left orders=%d holds=%d (%v)", orders, holds, err)
	}

	code, out, _ = checkout(14000)
	if code != http.StatusCreated || out["subtotal"] != float64(14000) || out["total"] != float64(19000) {
		t.Fatalf("checkout at the winning price = %d %v", code, out)
	}
	token := out["order_token"].(string)
	order, err := f.q.GetShopOrderByToken(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := f.q.ListShopOrderItems(ctx, []uuid.UUID{order.ID})
	if err != nil || len(lines) != 1 || lines[0].UnitPriceMinor != 7000 ||
		lines[0].ListPriceMinor == nil || *lines[0].ListPriceMinor != 8990 ||
		lines[0].SaleID == nil || lines[0].SaleID.String() != fixedID {
		t.Fatalf("stored lines = %+v (%v)", lines, err)
	}
	// Advance both pricing boundaries and the stock hold without sleeping.
	f.exec(`UPDATE shop_sales SET ends_at = now() - interval '1 second' WHERE org_id = $1`, f.orgA)
	f.exec(`UPDATE shop_orders SET expires_at = now() - interval '1 second' WHERE id = $1`, order.ID)
	if code, out, _ := checkout(14000); code != http.StatusConflict || shopErrCode(out) != "shop.price_changed" {
		t.Fatalf("price change after sale ended = %d %v", code, out)
	}
	f.pay(token)
	paid, err := f.q.GetShopOrderByToken(ctx, token)
	if err != nil || paid.Status != "paid" || paid.Total != 19000 {
		t.Fatalf("late paid order = %s total %d (%v)", paid.Status, paid.Total, err)
	}
	pi, err := f.q.GetPaymentIntentByID(ctx, *paid.PaymentIntentID)
	if err != nil || pi.Amount != 19000 {
		t.Fatalf("payment = %d (%v)", pi.Amount, err)
	}
	// Shipped: the delivery fee stays with the shop.
	if code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+order.ID.String()+"/ship"), f.ownerA, `{}`); code != http.StatusOK {
		t.Fatalf("ship = %d %v", code, out)
	}
	refundPath := f.orgPath(f.orgA, "/orders/"+order.ID.String()+"/refund")
	code, out, _ = f.do(http.MethodPost, refundPath, f.ownerA, `{"amount_minor":14001}`)
	if code != http.StatusUnprocessableEntity || shopErrCode(out) != "shop.invalid_refund_amount" {
		t.Fatalf("refund including delivery = %d %v", code, out)
	}
	code, out, _ = f.do(http.MethodPost, refundPath, f.ownerA, `{"amount_minor":1000}`)
	if code != http.StatusOK || out["order"].(map[string]any)["status"] != "partially_refunded" {
		t.Fatalf("partial refund = %d %v", code, out)
	}
	code, out, _ = f.do(http.MethodPost, refundPath, f.ownerA, "")
	if code != http.StatusOK || out["order"].(map[string]any)["refunded_minor"] != float64(14000) ||
		out["order"].(map[string]any)["status"] != "refunded" {
		t.Fatalf("refund remaining products = %d %v; want 14000 and refunded", code, out)
	}
}

// Owner decision 2026-12-13: a refund keeps the delivery fee back only when
// the order was shipped, for every order (a sale line or not); an order never
// shipped refunds everything paid, delivery included.
func TestShopRefundKeepsDeliveryOnlyAfterShipping(t *testing.T) {
	ctx := context.Background()
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 10)
	refund := func(o uuid.UUID, body string) (int, map[string]any) {
		t.Helper()
		code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.String()+"/refund"), f.ownerA, body)
		return code, out
	}

	t.Run("shipped without a sale line is capped and becomes refunded", func(t *testing.T) {
		o := f.paidOrder(variant, 1) // 4500 + 5000 delivery
		if code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.ID.String()+"/ship"), f.ownerA, `{}`); code != http.StatusOK {
			t.Fatalf("ship = %d %v", code, out)
		}
		flat := fmt.Sprintf(`{"payment_intent_id":%q,"amount":4501,"currency":"ILS"}`, o.PaymentIntentID.String())
		if code, out, _ := f.do(http.MethodPost, "/v1/refunds", f.ownerA, flat); code != http.StatusConflict || shopErrCode(out) != "refund.amount_exceeds_refundable" {
			t.Fatalf("flat refund over the goods of a shipped order = %d %v", code, out)
		}
		code, out := refund(o.ID, `{"amount_minor":4501}`)
		if code != http.StatusUnprocessableEntity || shopErrCode(out) != "shop.invalid_refund_amount" {
			t.Fatalf("refund over the goods of a shipped order = %d %v", code, out)
		}
		code, out = refund(o.ID, "")
		ord, _ := out["order"].(map[string]any)
		if code != http.StatusOK || ord["refunded_minor"] != float64(4500) || ord["status"] != "refunded" {
			t.Fatalf("refund of a shipped order = %d %v; want 4500 and refunded", code, out)
		}
	})

	t.Run("delivery refunded before shipping never leaves a negative remainder", func(t *testing.T) {
		o := f.paidOrder(variant, 1)
		code, out := refund(o.ID, `{"amount_minor":5000}`)
		if code != http.StatusOK || out["order"].(map[string]any)["status"] != "partially_refunded" {
			t.Fatalf("delivery-sized refund before shipping = %d %v", code, out)
		}
		f.exec(`UPDATE shop_orders SET shipped_at = now() WHERE id = $1`, o.ID)
		code, out = refund(o.ID, "")
		if code != http.StatusConflict || shopErrCode(out) != "shop.nothing_to_refund" {
			t.Fatalf("refund after shipping = %d %v; want 409 shop.nothing_to_refund", code, out)
		}
	})

	now := shopSaleNow(t, f)
	saleID := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "refund-rule", `"discount_kind":"percent","percent":20,"scope":"all"`)
	publishShopSale(t, f, saleID)
	hasSale := func(o uuid.UUID) {
		t.Helper()
		lines, err := f.q.ListShopOrderItems(ctx, []uuid.UUID{o})
		if err != nil || len(lines) != 1 || lines[0].SaleID == nil {
			t.Fatalf("order lines = %+v (%v); want one sale line", lines, err)
		}
	}

	t.Run("not shipped with a sale line refunds the whole total", func(t *testing.T) {
		o := f.paidOrder(variant, 1) // 3600 + 5000 delivery
		hasSale(o.ID)
		if o.Total != 8600 {
			t.Fatalf("order total = %d; want 8600", o.Total)
		}
		code, out := refund(o.ID, `{"amount_minor":8601}`)
		if code != http.StatusUnprocessableEntity || shopErrCode(out) != "shop.invalid_refund_amount" {
			t.Fatalf("refund over the total = %d %v", code, out)
		}
		code, out = refund(o.ID, `{"amount_minor":3600}`)
		if code != http.StatusOK || out["order"].(map[string]any)["status"] != "partially_refunded" {
			t.Fatalf("goods-only refund of an unshipped order = %d %v; want partially_refunded", code, out)
		}
		code, out = refund(o.ID, "")
		ord, _ := out["order"].(map[string]any)
		if code != http.StatusOK || ord["refunded_minor"] != float64(8600) || ord["status"] != "refunded" {
			t.Fatalf("rest of an unshipped order = %d %v; want 8600 and refunded", code, out)
		}
	})

	t.Run("shipped with a sale line is capped and becomes refunded", func(t *testing.T) {
		o := f.paidOrder(variant, 1)
		hasSale(o.ID)
		if code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+o.ID.String()+"/ship"), f.ownerA, `{}`); code != http.StatusOK {
			t.Fatalf("ship = %d %v", code, out)
		}
		code, out := refund(o.ID, "")
		ord, _ := out["order"].(map[string]any)
		if code != http.StatusOK || ord["refunded_minor"] != float64(3600) || ord["status"] != "refunded" {
			t.Fatalf("refund of a shipped sale order = %d %v; want 3600 and refunded", code, out)
		}
	})

	t.Run("paid with no stock returns the delivery too", func(t *testing.T) {
		_, scarce := f.openShop(4500, 1)
		late := f.lateParked(scarce)
		hasSale(late.ID)
		code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/orders/"+late.ID.String()+"/resolve"), f.ownerA, `{"action":"refund_and_cancel"}`)
		if code != http.StatusOK {
			t.Fatalf("resolve refund_and_cancel = %d %v", code, body)
		}
		r, _ := body["refund"].(map[string]any)
		if r == nil || r["amount"] != float64(late.Total) || late.Total != 8600 {
			t.Fatalf("refund = %v (order total %d); want the whole 8600 with delivery", r, late.Total)
		}
		if st := body["order"].(map[string]any)["status"]; st != "refunded" {
			t.Fatalf("order after the refund = %v; want refunded", st)
		}
	})
}

func TestShopRefundBlocksFulfilmentUntilSettled(t *testing.T) {
	f := newShopFixture(t)
	f.stripe.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"re_pending_%s","status":"pending"}`, uuid.NewString()[:8])
	}
	_, variant := f.openShop(4500, 1)
	o := f.lateParked(variant)
	path := f.orgPath(f.orgA, "/orders/"+o.ID.String())
	code, out, _ := f.do(http.MethodPost, path+"/resolve", f.ownerA, `{"action":"refund_and_cancel"}`)
	if code != http.StatusOK {
		t.Fatalf("start refund = %d %v", code, out)
	}
	r := out["refund"].(map[string]any)
	if r["state"] != "provider_pending" || r["amount"] != float64(o.Total) {
		t.Fatalf("refund = %v; want pending for the full order total", r)
	}
	refundID := uuid.MustParse(r["id"].(string))
	f.exec(`UPDATE shop_variants SET stock = stock + 1 WHERE id = $1`, variant)
	stock := f.variant(variant).Stock
	for _, state := range []string{"provider_pending", "approved"} {
		f.exec(`UPDATE refunds SET state = $1 WHERE id = $2`, state, refundID)
		for _, call := range []struct{ endpoint, body string }{
			{"/resolve", `{"action":"fulfil"}`},
			{"/fulfillment", `{"step":"handed_over"}`},
			{"/ship", `{}`},
		} {
			code, out, _ := f.do(http.MethodPost, path+call.endpoint, f.ownerA, call.body)
			if code != http.StatusConflict || shopErrCode(out) != "shop.refund_in_progress" {
				t.Fatalf("%s with %s refund = %d %v; want 409 shop.refund_in_progress", call.endpoint, state, code, out)
			}
		}
	}
	row, err := f.q.GetShopOrder(context.Background(), o.ID, f.orgA)
	if err != nil || row.ShippedAt != nil || row.Status != shop.StatusManualReview || f.variant(variant).Stock != stock {
		t.Fatalf("order after refusal = %+v (%v), stock = %d; want review, no shipment and stock %d", row, err, f.variant(variant).Stock, stock)
	}
}

func TestShopSalePublicPageLifecycle(t *testing.T) {
	f := newShopModuleEnv(t)
	product, _ := f.openShop(2500, 5)
	now := shopSaleNow(t, f.shopFixture)
	id := createShopSale(t, f.shopFixture, now.Add(time.Hour), now.Add(2*time.Hour), "holiday", `"discount_kind":"percent","percent":20,"scope":"all"`)
	orgPath := f.orgPath(f.orgA, "/sales/"+id)
	publicPath := "/v1/public/shop/" + f.orgASlug + "/sales/holiday"
	if code, out, _ := f.do(http.MethodGet, publicPath, "", ""); code != http.StatusNotFound {
		t.Fatalf("draft public page = %d %v", code, out)
	}
	publishShopSale(t, f.shopFixture, id)
	catalogPath := "/v1/public/shop/" + f.orgASlug
	for _, path := range []string{catalogPath, publicPath} {
		code, out, _ := f.do(http.MethodGet, path, "", "")
		boundary, ok := out["next_price_change_at"].(string)
		parsed, err := time.Parse(time.RFC3339Nano, boundary)
		if code != http.StatusOK || !ok || err != nil || !parsed.Equal(now.Add(time.Hour)) {
			t.Fatalf("%s: boundary = %q, HTTP %d; want %v", path, boundary, code, now.Add(time.Hour))
		}
	}
	checkPage := func(status string, wantPrice float64, wantProducts int) {
		t.Helper()
		code, page, _ := f.do(http.MethodGet, publicPath, "", "")
		if code != http.StatusOK || page["status"] != status || page["server_now"] == nil {
			t.Fatalf("public page = %d %v; want %s", code, page, status)
		}
		// The sale was created with the internal title "Special offer" and no page_title:
		// the public page must not show it.
		if page["title"] != "" || strings.Contains(fmt.Sprint(page), "Special offer") {
			t.Fatalf("public page leaks the internal sale title: %v", page)
		}
		products := page["products"].([]any)
		if len(products) != wantProducts || (len(products) > 0 && products[0].(map[string]any)["price_min_minor"] != wantPrice) {
			t.Fatalf("public page products = %v; want %d at price %v", products, wantProducts, wantPrice)
		}
	}
	checkPage("upcoming", 2500, 1)
	f.exec(`UPDATE shop_sales SET starts_at = now() - interval '1 hour' WHERE id = $1`, uuid.MustParse(id))
	checkPage("active", 2000, 1)
	f.exec(`UPDATE shop_products SET deleted_at = now() WHERE id = $1`, uuid.MustParse(product))
	checkPage("active", 0, 0)
	f.exec(`UPDATE shop_sales SET ends_at = now() - interval '1 second' WHERE id = $1`, uuid.MustParse(id))
	checkPage("ended", 0, 0)
	newEnd := shopSaleNow(t, f.shopFixture).Add(time.Hour).Format(time.RFC3339Nano)
	code, out, _ := f.do(http.MethodPatch, orgPath, f.ownerA, fmt.Sprintf(`{"version":2,"ends_at":%q}`, newEnd))
	if code != http.StatusOK || out["status"] != "active" {
		t.Fatalf("extend ended sale = %d %v", code, out)
	}
	code, out, _ = f.do(http.MethodPost, orgPath+"/stop", f.ownerA, "")
	if code != http.StatusOK || out["status"] != "stopped" {
		t.Fatalf("stop sale = %d %v", code, out)
	}
	checkPage("ended", 0, 0)
	code, out, _ = f.do(http.MethodPost, orgPath+"/duplicate", f.ownerA, "")
	if code != http.StatusCreated || out["status"] != "draft" || out["starts_at"] != nil || out["ends_at"] != nil || out["page_slug"] != nil {
		t.Fatalf("duplicate sale = %d %v", code, out)
	}
	for _, route := range []struct{ method, suffix, body string }{
		{http.MethodGet, "", ""},
		{http.MethodGet, "/preview", ""},
		{http.MethodPatch, "", `{"version":1,"title":"Other shop"}`},
		{http.MethodDelete, "", ""},
		{http.MethodPost, "/duplicate", ""},
		{http.MethodPost, "/publish", `{"version":1}`},
		{http.MethodPost, "/stop", ""},
	} {
		code, out, _ := f.do(route.method, f.orgPath(f.orgB, "/sales/"+id+route.suffix), f.ownerB, route.body)
		if code != http.StatusNotFound || shopErrCode(out) != "shop.sale_not_found" {
			t.Errorf("%s %s foreign sale in the caller's shop = %d %v", route.method, route.suffix, code, out)
		}
	}
	var auditCount int
	err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events
		WHERE resource_type = 'shop_sale' AND resource_id = $1
		  AND action IN ('shop.sale.create','shop.sale.publish','shop.sale.update','shop.sale.stop')`, id).Scan(&auditCount)
	if err != nil || auditCount != 4 {
		t.Fatalf("sale audit count = %d (%v); want 4", auditCount, err)
	}
	f.setShopPeriod(f.orgA, dayStr(time.Now().AddDate(0, 0, -1)))
	f.expectGate(http.StatusNotFound, http.MethodGet, orgPath, f.ownerA, "", "")
	if code, out, _ := f.do(http.MethodGet, publicPath, "", ""); code != http.StatusNotFound || shopErrCode(out) != "shop.not_found" {
		t.Fatalf("public sale with module off = %d %v", code, out)
	}
}

func TestShopSalePublishAndEditShareAVersion(t *testing.T) {
	f := newShopFixture(t)
	f.openShop(2000, 2)
	now := shopSaleNow(t, f)
	id := createShopSale(t, f, now.Add(time.Hour), now.Add(2*time.Hour), "next", `"discount_kind":"percent","percent":10,"scope":"all"`)
	path := f.orgPath(f.orgA, "/sales/"+id)
	type result struct {
		code int
		out  map[string]any
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	go func() {
		<-start
		code, out, _ := f.do(http.MethodPost, path+"/publish", f.ownerA, `{"version":1}`)
		results <- result{code, out}
	}()
	go func() {
		<-start
		code, out, _ := f.do(http.MethodPatch, path, f.ownerA, `{"version":1,"percent":20}`)
		results <- result{code, out}
	}()
	close(start)
	succeeded, conflicted := 0, 0
	for range 2 {
		got := <-results
		switch {
		case got.code == http.StatusOK && got.out["version"] == float64(2):
			succeeded++
		case got.code == http.StatusConflict && shopErrCode(got.out) == "shop.version_conflict":
			conflicted++
		default:
			t.Errorf("concurrent change = %d %v", got.code, got.out)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("successes %d, conflicts %d; want one of each", succeeded, conflicted)
	}
}

func TestShopSalePriceIsUsedBeforeFriendDiscount(t *testing.T) {
	f := newShopFixture(t)
	referralShopCleanup(f)
	_, variant := f.openShop(4500, 20)
	path := f.orgPath(f.orgA, "/referral-program")
	if code, out, _ := f.do(http.MethodPut, path, f.ownerA, `{"friend_discount_pct":10,"cashback_pct":5,"accept_terms":true}`); code != http.StatusCreated {
		t.Fatalf("create referral programme = %d %v", code, out)
	}
	email, phone := randomShopContact()
	code, order := f.buy(variant, 1, email, phone, "")
	if code != http.StatusCreated {
		t.Fatalf("referrer checkout = %d %v", code, order)
	}
	token := order["order_token"].(string)
	f.pay(token)
	code, out, _ := f.do(http.MethodGet, "/v1/public/shop/checkout/"+token+"/referral", "", "")
	if code != http.StatusOK {
		t.Fatalf("friend code = %d %v", code, out)
	}
	now := shopSaleNow(t, f)
	id := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "discount", `"discount_kind":"percent","percent":20,"scope":"all"`)
	publishShopSale(t, f, id)
	email, phone = randomShopContact()
	code, order = f.buy(variant, 1, email, phone, out["code"].(string))
	if code != http.StatusCreated || order["subtotal"] != float64(3600) ||
		order["discount"] != float64(360) || order["total"] != float64(8240) {
		t.Fatalf("friend checkout during sale = %d %v", code, order)
	}
}

func TestShopSaleActiveChangesRequireConfirmation(t *testing.T) {
	f := newShopFixture(t)
	product, _ := f.openShop(2000, 5)
	now := shopSaleNow(t, f)
	for _, tt := range []struct {
		name  string
		patch string
	}{
		{"extend end", fmt.Sprintf(`"ends_at":%q`, now.Add(2*time.Hour).Format(time.RFC3339Nano))},
		{"expand scope", `"scope":"all","items":[]`},
		{"raise percentage", `"percent":21`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), uuid.NewString(),
				fmt.Sprintf(`"discount_kind":"percent","percent":20,"scope":"selected","items":[{"product_id":%q}]`, product))
			publishShopSale(t, f, id)
			path := f.orgPath(f.orgA, "/sales/"+id)
			code, body, _ := f.do(http.MethodPatch, path, f.ownerA, `{"version":2,`+tt.patch+`}`)
			if code != http.StatusConflict || shopErrCode(body) != "shop.sale_confirmation_required" {
				t.Fatalf("unconfirmed update = %d %v", code, body)
			}
			code, body, _ = f.do(http.MethodPatch, path, f.ownerA, `{"version":2,"confirm":true,`+tt.patch+`}`)
			if code != http.StatusOK || body["version"] != float64(3) {
				t.Fatalf("confirmed update = %d %v", code, body)
			}
		})
	}
}

func TestShopSaleActiveFixedPriceChanges(t *testing.T) {
	f := newShopFixture(t)
	product, variant := f.openShop(2000, 5)
	now := shopSaleNow(t, f)
	id := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "fixed", fmt.Sprintf(
		`"discount_kind":"fixed_price","scope":"selected","items":[{"product_id":%q,"variant_id":%q,"price_minor":1500}]`, product, variant))
	publishShopSale(t, f, id)
	path := f.orgPath(f.orgA, "/sales/"+id)
	patch := func(version, price int, confirm bool) (int, map[string]any) {
		t.Helper()
		code, body, _ := f.do(http.MethodPatch, path, f.ownerA, fmt.Sprintf(
			`{"version":%d,"confirm":%t,"items":[{"product_id":%q,"variant_id":%q,"price_minor":%d}]}`,
			version, confirm, product, variant, price))
		return code, body
	}
	if code, body := patch(2, 1600, false); code != http.StatusOK || body["version"] != float64(3) {
		t.Fatalf("raised price = %d %v", code, body)
	}
	if code, body := patch(3, 1400, false); code != http.StatusConflict || shopErrCode(body) != "shop.sale_confirmation_required" {
		t.Fatalf("unconfirmed lower price = %d %v", code, body)
	}
	if code, body := patch(3, 1400, true); code != http.StatusOK || body["version"] != float64(4) {
		t.Fatalf("confirmed lower price = %d %v", code, body)
	}
}

func TestShopSaleDeepDiscountRequiresConfirmation(t *testing.T) {
	f := newShopFixture(t)
	product, variant := f.openShop(2000, 5)
	now := shopSaleNow(t, f)
	for _, tt := range []struct {
		name   string
		fields string
		deep   bool
	}{
		{"percent above 50", `"discount_kind":"percent","percent":51,"scope":"all"`, true},
		{"percent exactly 50", `"discount_kind":"percent","percent":50,"scope":"all"`, false},
		{"fixed above 50", fmt.Sprintf(`"discount_kind":"fixed_price","scope":"selected","items":[{"product_id":%q,"variant_id":%q,"price_minor":999}]`, product, variant), true},
		{"fixed exactly 50", fmt.Sprintf(`"discount_kind":"fixed_price","scope":"selected","items":[{"product_id":%q,"variant_id":%q,"price_minor":1000}]`, product, variant), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), uuid.NewString(), tt.fields)
			if !tt.deep {
				publishShopSale(t, f, id)
				return
			}
			path := f.orgPath(f.orgA, "/sales/"+id+"/publish")
			code, body, _ := f.do(http.MethodPost, path, f.ownerA, `{"version":1,"confirm":false}`)
			if code != http.StatusConflict || shopErrCode(body) != "shop.sale_confirmation_required" {
				t.Fatalf("unconfirmed publication = %d %v", code, body)
			}
			code, body, _ = f.do(http.MethodPost, path, f.ownerA, `{"version":1,"confirm":true}`)
			if code != http.StatusOK || body["state"] != "published" || body["version"] != float64(2) {
				t.Fatalf("confirmed publication = %d %v", code, body)
			}
		})
	}
}
