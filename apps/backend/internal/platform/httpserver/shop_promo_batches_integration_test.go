//go:build integration

package httpserver

// shop_promo_batches_integration_test.go — one-time promo codes for goods
// (shop/promo_batch.go, migration 0251) through the real router, a live
// database and the Stripe stub: the batch routes and their rights, the CSV,
// the storefront flag, a buyer's discount (percent of the goods, never the
// delivery), one code per paid order, the reservation released by an expired
// order, a refund that does not give the code back, deactivation, the
// validity window, the wrong-code limit and concurrent checkouts racing for
// one code.
//
// Run against a FRESH migrated database (AGENTS.md CI-Integration recipe):
//
//	go test -tags integration -run TestShopPromoBatch ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func shopPromoCleanup(f *shopFixture) {
	f.t.Cleanup(func() {
		c := context.Background()
		orgs := []uuid.UUID{f.orgA, f.orgB}
		for _, st := range []string{
			`DELETE FROM audit_events WHERE resource_type = 'shop_promo_batch'
			   AND metadata->>'org_id' IN (SELECT id::text FROM organizations WHERE id = ANY($1))`,
			`DELETE FROM shop_promo_code_orders WHERE org_id = ANY($1)`,
			`DELETE FROM shop_promo_codes WHERE org_id = ANY($1)`,
			`DELETE FROM shop_promo_batches WHERE org_id = ANY($1)`,
		} {
			if _, err := f.pool.Exec(c, st, orgs); err != nil {
				fmt.Printf("shop promo cleanup %q: %v\n", st, err)
			}
		}
	})
}

func (f *shopFixture) promoCodesActive() bool {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, "/v1/public/shop/"+f.orgASlug, "", "")
	if code != http.StatusOK {
		f.t.Fatalf("public catalog = %d %v", code, body)
	}
	return body["settings"].(map[string]any)["promo_codes_active"] == true
}

func (f *shopFixture) createPromoBatch(body string) map[string]any {
	f.t.Helper()
	code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/promo-batches"), f.ownerA, body)
	if code != http.StatusCreated {
		f.t.Fatalf("POST promo batch = %d %v", code, out)
	}
	return out
}

func (f *shopFixture) batchCodes(batchID string) []string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT code FROM shop_promo_codes WHERE batch_id = $1 ORDER BY code`, batchID)
	if err != nil {
		f.t.Fatalf("read codes: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			f.t.Fatalf("scan code: %v", err)
		}
		out = append(out, c)
	}
	return out
}

func (f *shopFixture) promoBatch(batchID string) map[string]any {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgA, "/promo-batches"), f.ownerA, "")
	if code != http.StatusOK {
		f.t.Fatalf("GET promo batches = %d %v", code, body)
	}
	for _, it := range body["items"].([]any) {
		if b := it.(map[string]any); b["id"] == batchID {
			return b
		}
	}
	f.t.Fatalf("batch %s not in the list %v", batchID, body)
	return nil
}

func wantPromoCounts(t *testing.T, b map[string]any, used, reserved, unused float64) {
	t.Helper()
	if b["used_count"] != used || b["reserved_count"] != reserved || b["unused_count"] != unused {
		t.Fatalf("batch counts used/reserved/unused = %v/%v/%v; want %v/%v/%v",
			b["used_count"], b["reserved_count"], b["unused_count"], used, reserved, unused)
	}
}

func TestShopPromoBatch_CreateRedeemOnceAndExport(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	ctx := context.Background()
	_, variant := f.openShop(4500, 50)

	if f.promoCodesActive() {
		t.Fatal("promo_codes_active is true before any batch exists")
	}

	// --- creation: validation and rights ----------------------------------
	batches := f.orgPath(f.orgA, "/promo-batches")
	for _, bad := range []string{
		`{"name":"x","discount_pct":15,"count":0}`,
		`{"name":"x","discount_pct":15,"count":5001}`,
		`{"name":"x","discount_pct":0,"count":5}`,
		`{"name":"x","discount_pct":101,"count":5}`,
		`{"name":"  ","discount_pct":15,"count":5}`,
		`{"name":"x","discount_pct":15,"count":5,"valid_until":"2001-01-01T00:00:00Z"}`,
	} {
		if code, body, _ := f.do(http.MethodPost, batches, f.ownerA, bad); code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop.promo_batch_invalid" {
			t.Fatalf("POST %s = %d %v; want 422 shop.promo_batch_invalid", bad, code, body)
		}
	}
	if code, body, _ := f.do(http.MethodPost, batches, f.ownerB, `{"name":"x","discount_pct":15,"count":5}`); code != http.StatusForbidden {
		t.Fatalf("foreign owner POST = %d %v; want 403", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, batches, f.keyB, `{"name":"x","discount_pct":15,"count":5}`); code != http.StatusForbidden {
		t.Fatalf("foreign API key POST = %d %v; want 403", code, body)
	}

	batch := f.createPromoBatch(`{"name":"Spring goods","discount_pct":15,"count":3}`)
	batchID := batch["id"].(string)
	if batch["effective_status"] != "active" || batch["code_count"] != float64(3) {
		t.Fatalf("created batch = %v", batch)
	}
	wantPromoCounts(t, batch, 0, 0, 3)
	codes := f.batchCodes(batchID)
	if len(codes) != 3 {
		t.Fatalf("codes written = %d; want 3", len(codes))
	}
	for _, c := range codes {
		if len(c) != 12 || strings.ContainsAny(c, "01IO") {
			t.Fatalf("code %q is not 12 characters of the unambiguous alphabet", c)
		}
	}
	if !f.promoCodesActive() {
		t.Fatal("promo_codes_active is false while a batch applies")
	}

	// --- another organization cannot see or touch the batch ---------------
	foreign := f.orgPath(f.orgB, "/promo-batches/"+batchID)
	if code, body, _ := f.do(http.MethodGet, foreign+"/codes.csv", f.ownerB, ""); code != http.StatusNotFound || shopErrCode(body) != "shop.promo_batch_not_found" {
		t.Fatalf("foreign CSV = %d %v; want 404 shop.promo_batch_not_found", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, foreign+"/deactivate", f.ownerB, ""); code != http.StatusNotFound {
		t.Fatalf("foreign deactivate = %d %v; want 404", code, body)
	}
	if code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgB, "/promo-batches"), f.ownerB, ""); code != http.StatusOK || len(body["items"].([]any)) != 0 {
		t.Fatalf("org B list = %d %v; want its own empty list", code, body)
	}

	// --- a buyer redeems a code (case and dashes do not matter) -----------
	code0 := codes[0]
	typed := strings.ToLower(code0[:4] + "-" + code0[4:8] + "-" + code0[8:])
	e1, p1 := randomShopContact()
	code, body := f.buy(variant, 1, e1, p1, typed)
	if code != http.StatusCreated {
		t.Fatalf("checkout with a batch code = %d %v", code, body)
	}
	// 15 percent of the goods (4500) is 675; the delivery fee (5000) is never discounted.
	if body["subtotal"].(float64) != 4500 || body["discount"].(float64) != 675 || body["total"].(float64) != 8825 {
		t.Fatalf("order subtotal/discount/total = %v/%v/%v; want 4500/675/8825", body["subtotal"], body["discount"], body["total"])
	}
	firstToken := body["order_token"].(string)
	first, err := f.q.GetShopOrderByToken(ctx, firstToken)
	if err != nil || first.PromoCodeID != nil {
		t.Fatalf("first order = %+v (%v); a batch code is not a promo_codes row", first, err)
	}
	wantPromoCounts(t, f.promoBatch(batchID), 0, 1, 2)

	// The code is reserved while that order waits for its payment.
	e2, p2 := randomShopContact()
	if code, body := f.buy(variant, 1, e2, p2, code0); code != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.in_use" {
		t.Fatalf("second order with a reserved code = %d %v; want 422 promo.in_use", code, body)
	}

	// The first order's hold ends unpaid: the code is free again.
	f.exec(`UPDATE shop_orders SET expires_at = now() - interval '1 minute' WHERE id = $1`, first.ID)
	wantPromoCounts(t, f.promoBatch(batchID), 0, 0, 3)
	code, body = f.buy(variant, 2, e2, p2, code0)
	if code != http.StatusCreated || body["discount"].(float64) != 1350 {
		t.Fatalf("second order after the first expired = %d %v; want 201 with discount 1350", code, body)
	}
	secondToken := body["order_token"].(string)
	f.pay(secondToken)
	wantPromoCounts(t, f.promoBatch(batchID), 1, 0, 2)

	// A paid code is used up for everybody.
	e3, p3 := randomShopContact()
	if code, body := f.buy(variant, 1, e3, p3, code0); code != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.used" {
		t.Fatalf("third order with a used code = %d %v; want 422 promo.used", code, body)
	}
	// A refund does not give the code back.
	second, err := f.q.GetShopOrderByToken(ctx, secondToken)
	if err != nil {
		t.Fatalf("second order: %v", err)
	}
	f.exec(`UPDATE shop_orders SET status = 'refunded' WHERE id = $1`, second.ID)
	if code, body := f.buy(variant, 1, e3, p3, code0); code != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.used" {
		t.Fatalf("code of a refunded order = %d %v; want 422 promo.used", code, body)
	}

	// --- the CSV: shop.manage, every code with its state -------------------
	csvPath := batches + "/" + batchID + "/codes.csv"
	req := httptest.NewRequest(http.MethodGet, csvPath+"?locale=en", nil)
	req.Header.Set("Authorization", "Bearer "+f.ownerA)
	rec := httptest.NewRecorder()
	f.srv.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("CSV = %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	csv := strings.TrimPrefix(rec.Body.String(), "\ufeff")
	lines := strings.Split(strings.TrimRight(csv, "\r\n"), "\r\n")
	if len(lines) != 4 || !strings.Contains(lines[0], "Promo code") {
		t.Fatalf("CSV lines = %q; want a header and 3 codes", lines)
	}
	usedLine := ""
	for _, l := range lines[1:] {
		if strings.Contains(l, code0) {
			usedLine = l
		}
	}
	if !strings.Contains(usedLine, `"used"`) || !strings.Contains(usedLine, fmt.Sprint(second.Number)) {
		t.Fatalf("CSV line of the used code = %q; want state used and order %d", usedLine, second.Number)
	}

	// --- deactivation: the remaining codes stop applying -------------------
	code, body, _ = f.do(http.MethodPost, batches+"/"+batchID+"/deactivate", f.ownerA, "")
	if code != http.StatusOK || body["effective_status"] != "deactivated" || body["status"] != "deactivated" {
		t.Fatalf("deactivate = %d %v", code, body)
	}
	if code, again, _ := f.do(http.MethodPost, batches+"/"+batchID+"/deactivate", f.ownerA, ""); code != http.StatusOK || again["deactivated_at"] != body["deactivated_at"] {
		t.Fatalf("second deactivate = %d %v; want the same batch unchanged", code, again)
	}
	if code, body := f.buy(variant, 1, e3, p3, codes[1]); code != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_active" {
		t.Fatalf("code of a deactivated batch = %d %v; want 422 promo.not_active", code, body)
	}
	if f.promoCodesActive() {
		t.Fatal("promo_codes_active stays true after the only batch was deactivated")
	}

	// --- a batch that starts later does not apply yet ----------------------
	later := f.createPromoBatch(fmt.Sprintf(`{"name":"Later","discount_pct":10,"count":1,"valid_from":%q}`,
		time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339)))
	if later["effective_status"] != "scheduled" {
		t.Fatalf("future batch = %v; want scheduled", later)
	}
	if code, body := f.buy(variant, 1, e3, p3, f.batchCodes(later["id"].(string))[0]); code != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_active" {
		t.Fatalf("code before valid_from = %d %v; want 422 promo.not_active", code, body)
	}
}

func TestShopPromoBatch_WrongCodesAreLimited(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, variant := f.openShop(1000, 50)
	f.remote = "10.77.0.9:4000"
	for i := 0; i < 10; i++ {
		e, p := randomShopContact()
		if code, body := f.buy(variant, 1, e, p, fmt.Sprintf("WRONGCODE%03d", i)); code != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_applicable" {
			t.Fatalf("wrong code %d = %d %v; want 422 promo.not_applicable", i, code, body)
		}
	}
	e, p := randomShopContact()
	code, body := f.buy(variant, 1, e, p, "WRONGCODE999")
	if code != http.StatusTooManyRequests || shopErrCode(body) != "promo.too_many_attempts" {
		t.Fatalf("11th wrong code = %d %v; want 429 promo.too_many_attempts", code, body)
	}
	// An order without a code is still served from that address.
	if code, body := f.buy(variant, 1, e, p, ""); code != http.StatusCreated {
		t.Fatalf("order without a code after the limit = %d %v; want 201", code, body)
	}
}

func TestShopPromoBatch_ConcurrentCheckoutsTakeOneCode(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, variant := f.openShop(2000, 100)
	batch := f.createPromoBatch(`{"name":"Race","discount_pct":20,"count":1}`)
	code := f.batchCodes(batch["id"].(string))[0]

	const buyers = 12
	type result struct {
		status int
		err    string
	}
	results := make([]result, buyers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < buyers; i++ {
		e, p := randomShopContact()
		wg.Add(1)
		go func(i int, e, p string) {
			defer wg.Done()
			<-start
			status, body := f.buy(variant, 1, e, p, code)
			results[i] = result{status, shopErrCode(body)}
		}(i, e, p)
	}
	close(start)
	wg.Wait()

	created := 0
	for i, r := range results {
		switch {
		case r.status == http.StatusCreated:
			created++
		case r.status == http.StatusUnprocessableEntity && r.err == "promo.in_use":
		default:
			t.Errorf("buyer %d = %d %q; want 201 or 422 promo.in_use", i, r.status, r.err)
		}
	}
	if created != 1 {
		t.Fatalf("%d orders took the one code; want exactly 1", created)
	}
	var withDiscount int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_orders WHERE org_id = $1 AND discount > 0`, f.orgA).Scan(&withDiscount); err != nil || withDiscount != 1 {
		t.Fatalf("orders with a discount = %d (%v); want 1", withDiscount, err)
	}
	wantPromoCounts(t, f.promoBatch(batch["id"].(string)), 0, 1, 0)
}

func (f *shopFixture) orderOf(token string) (status, reason string, paid bool) {
	f.t.Helper()
	var r *string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT status, review_reason, paid_at IS NOT NULL FROM shop_orders WHERE order_token = $1`, token).Scan(&status, &r, &paid); err != nil {
		f.t.Fatalf("read order: %v", err)
	}
	if r != nil {
		reason = *r
	}
	return status, reason, paid
}

func (f *shopFixture) expire(token string) {
	f.t.Helper()
	f.exec(`UPDATE shop_orders SET expires_at = now() - interval '1 minute' WHERE order_token = $1`, token)
}

// A late payment must never let one code pay two orders: the first order's
// code passed to a second order while the first was expired, and then the
// first order's money arrives after all.
func TestShopPromoBatch_LatePaymentOfAnOrderWhoseCodeWasTaken(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	ctx := context.Background()
	_, variant := f.openShop(4000, 50)
	batch := f.createPromoBatch(`{"name":"Late","discount_pct":25,"count":3}`)
	codes := f.batchCodes(batch["id"].(string))

	buy := func(code string) string {
		t.Helper()
		e, p := randomShopContact()
		status, body := f.buy(variant, 1, e, p, code)
		if status != http.StatusCreated {
			t.Fatalf("checkout with %s = %d %v", code, status, body)
		}
		return body["order_token"].(string)
	}

	// --- 1. the code is held by a live order: the late payment is parked --
	a := buy(codes[0])
	f.expire(a)
	b := buy(codes[0])
	f.pay(a)
	if status, reason, paid := f.orderOf(a); status != "manual_review" || reason != "promo_code_taken" || !paid {
		t.Fatalf("late order A = %s/%s paid=%v; want manual_review/promo_code_taken with paid_at", status, reason, paid)
	}
	var holder, aID, bID string
	if err := f.pool.QueryRow(ctx, `SELECT c.order_id::text, a.id::text, b.id::text FROM shop_promo_codes c, shop_orders a, shop_orders b
		WHERE c.code = $1 AND a.order_token = $2 AND b.order_token = $3`, codes[0], a, b).Scan(&holder, &aID, &bID); err != nil {
		t.Fatalf("read holder: %v", err)
	}
	if holder != bID {
		t.Fatalf("code holder = %s; want order B %s", holder, bID)
	}
	var history int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM shop_promo_code_orders h JOIN shop_promo_codes c ON c.id = h.code_id
		WHERE c.code = $1`, codes[0]).Scan(&history); err != nil || history != 2 {
		t.Fatalf("history rows of the code = %d (%v); want both orders kept", history, err)
	}
	// The parked order took nothing off the shelf, and its money already
	// counts: nobody else may take the code even after B lapses.
	f.expire(b)
	e, p := randomShopContact()
	if status, body := f.buy(variant, 1, e, p, codes[0]); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.used" {
		t.Fatalf("code after a parked late payment = %d %v; want 422 promo.used", status, body)
	}
	// The buyer's page reads the order as paid and names the cause.
	if code, body, _ := f.do(http.MethodGet, "/v1/public/shop/checkout/"+a, "", ""); code != http.StatusOK ||
		body["status"] != "paid" || body["review_reason"] != "promo_code_taken" || body["review_message"] == "" {
		t.Fatalf("public status of the parked order = %d %v", code, body)
	}

	// --- 2. the other order lapsed unpaid: the late payment reclaims the code
	c := buy(codes[1])
	f.expire(c)
	d := buy(codes[1])
	f.expire(d)
	f.pay(c)
	if status, _, _ := f.orderOf(c); status != "paid" {
		t.Fatalf("late order C after D lapsed = %s; want paid (the code is free again)", status)
	}
	if status, body := f.buy(variant, 1, e, p, codes[1]); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.used" {
		t.Fatalf("code reclaimed by a paid order = %d %v; want 422 promo.used", status, body)
	}

	// --- 3. the other order already PAID with the code ---------------------
	g := buy(codes[2])
	f.expire(g)
	h := buy(codes[2])
	f.pay(h)
	f.pay(g)
	if status, reason, _ := f.orderOf(g); status != "manual_review" || reason != "promo_code_taken" {
		t.Fatalf("late order G after H paid with the code = %s/%s; want manual_review/promo_code_taken", status, reason)
	}
	wantPromoCounts(t, f.promoBatch(batch["id"].(string)), 3, 0, 0)

	// --- the operator settles a parked order: fulfil at the price paid ----
	path := f.orgPath(f.orgA, "/orders/"+aID+"/resolve")
	code, body, _ := f.do(http.MethodPost, path, f.ownerA, `{"action":"fulfil"}`)
	if code != http.StatusOK || body["order"].(map[string]any)["status"] != "paid" ||
		body["order"].(map[string]any)["discount"].(float64) != 1000 {
		t.Fatalf("resolve fulfil of the promo-parked order = %d %v; want 200 paid with the discount kept", code, body)
	}
}

func TestShopPromoBatch_ActiveCapsPerOrganization(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	f.openShop(1000, 5)
	batches := f.orgPath(f.orgA, "/promo-batches")
	// The code cap: 20000 codes in active batches.
	for i := 0; i < 4; i++ {
		f.createPromoBatch(fmt.Sprintf(`{"name":"Big %d","discount_pct":5,"count":5000}`, i))
	}
	code, body, _ := f.do(http.MethodPost, batches, f.ownerA, `{"name":"One more","discount_pct":5,"count":1}`)
	if code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop.promo_batch_limit" {
		t.Fatalf("batch over the code cap = %d %v; want 422 shop.promo_batch_limit", code, body)
	}
	// A deactivated batch no longer counts.
	first := f.promoBatchList()[0]["id"].(string)
	if code, body, _ := f.do(http.MethodPost, batches+"/"+first+"/deactivate", f.ownerA, ""); code != http.StatusOK {
		t.Fatalf("deactivate = %d %v", code, body)
	}
	// The batch cap: 20 active batches (3 big ones are still active).
	for i := 0; i < 17; i++ {
		f.createPromoBatch(fmt.Sprintf(`{"name":"Small %d","discount_pct":5,"count":1}`, i))
	}
	code, body, _ = f.do(http.MethodPost, batches, f.ownerA, `{"name":"Twenty-first","discount_pct":5,"count":1}`)
	if code != http.StatusUnprocessableEntity || shopErrCode(body) != "shop.promo_batch_limit" {
		t.Fatalf("21st active batch = %d %v; want 422 shop.promo_batch_limit", code, body)
	}
	// Another organization has its own caps.
	if code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgB, "/promo-batches"), f.ownerB, `{"name":"B","discount_pct":5,"count":1}`); code != http.StatusCreated {
		t.Fatalf("org B batch = %d %v; want 201", code, body)
	}
}

func (f *shopFixture) promoBatchList() []map[string]any {
	f.t.Helper()
	code, body, _ := f.do(http.MethodGet, f.orgPath(f.orgA, "/promo-batches"), f.ownerA, "")
	if code != http.StatusOK {
		f.t.Fatalf("GET promo batches = %d %v", code, body)
	}
	var out []map[string]any
	for _, it := range body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}
