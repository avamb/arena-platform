//go:build integration

package httpserver

// shop_promo_batch_codes_integration_test.go - a partner's own promo codes
// and the loss guard (shop/promo_batch.go, migrations 0251 and 0254) through
// the real router and a live database: the own list is normalized, repeats
// and malformed entries come back as rejected, a code another batch of the
// organization already has refuses the whole new batch (409, nothing
// written, also when two batches race), one code pays one order (twelve
// concurrent checkouts, one wins), and the threshold judges the goods after
// the discount, and a code never adds to a running sale: the bigger of the
// two discounts applies.
//
// Run against a FRESH migrated database (AGENTS.md CI-Integration recipe):
//
//	go test -tags integration -run TestShopPromoBatchCodes ./apps/backend/internal/platform/httpserver/

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// testPromoCode is a random code of the format, never a partner's real one.
func testPromoCode() string {
	return "TST" + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:11])
}

func (f *shopFixture) promoBatchCount() int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_promo_batches WHERE org_id = $1`, f.orgA).Scan(&n); err != nil {
		f.t.Fatalf("count batches: %v", err)
	}
	return n
}

func promoErrDetails(body map[string]any) map[string]any {
	e, _ := body["error"].(map[string]any)
	d, _ := e["details"].(map[string]any)
	return d
}

func codesJSON(codes ...string) string {
	b, _ := json.Marshal(codes)
	return string(b)
}

func TestShopPromoBatchCodes_OwnListAndConflict(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	f.openShop(4500, 50)
	batches := f.orgPath(f.orgA, "/promo-batches")
	a, b, c := testPromoCode(), testPromoCode(), testPromoCode()

	// Rights: the batch writes need shop.manage in THIS organization.
	own := fmt.Sprintf(`{"name":"Partner","discount_pct":10,"count":1,"codes":%s}`, codesJSON(a))
	if code, body, _ := f.do(http.MethodPost, batches, f.ownerB, own); code != http.StatusForbidden {
		t.Fatalf("foreign owner POST own codes = %d %v; want 403", code, body)
	}
	if code, body, _ := f.do(http.MethodPost, batches, f.keyB, own); code != http.StatusForbidden {
		t.Fatalf("foreign API key POST own codes = %d %v; want 403", code, body)
	}

	// The own list: normalized, a repeat and a malformed entry rejected.
	typedA := strings.ToLower(a[:5] + "-" + a[5:])
	body := f.createPromoBatch(fmt.Sprintf(`{"name":"Partner","discount_pct":10,"count":1,"codes":%s}`,
		codesJSON(typedA, b, a, "bad!", " "+c+" ")))
	if body["code_count"] != float64(3) || fmt.Sprint(body["accepted_codes"]) != fmt.Sprint([]any{a, b, c}) {
		t.Fatalf("own batch = %v; want 3 codes %s %s %s", body, a, b, c)
	}
	rej, _ := body["rejected_codes"].([]any)
	if len(rej) != 2 || fmt.Sprint(rej[0]) != fmt.Sprintf("map[code:%s reason:duplicate]", a) || fmt.Sprint(rej[1]) != "map[code:bad! reason:format]" {
		t.Fatalf("rejected = %v", body["rejected_codes"])
	}
	stored := f.batchCodes(body["id"].(string))
	if strings.Join(stored, ",") != strings.Join(sortedCopy(a, b, c), ",") {
		t.Fatalf("stored codes = %q; want exactly the accepted ones, nothing generated", stored)
	}

	// A later list holding one code of that batch: 409, nothing written.
	before := f.promoBatchCount()
	d := testPromoCode()
	code, out, _ := f.do(http.MethodPost, batches, f.ownerA,
		fmt.Sprintf(`{"name":"Second","discount_pct":20,"count":1,"codes":%s}`, codesJSON(d, b)))
	if code != http.StatusConflict || shopErrCode(out) != "shop.promo_codes_conflict" {
		t.Fatalf("overlapping list = %d %v; want 409 shop.promo_codes_conflict", code, out)
	}
	if det := promoErrDetails(out); fmt.Sprint(det["codes"]) != fmt.Sprint([]any{b}) || det["count"] != float64(1) {
		t.Fatalf("conflict details = %v; want [%s]", det, b)
	}
	var dRows int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_promo_codes WHERE org_id = $1 AND code = $2`, f.orgA, d).Scan(&dRows); err != nil || dRows != 0 {
		t.Fatalf("rows of the free code of a refused list = %d (%v); want 0", dRows, err)
	}
	if after := f.promoBatchCount(); after != before {
		t.Fatalf("batches after a refused list = %d; want %d", after, before)
	}

	// Another organization may hold the same code (the index is per
	// organization).
	if code, out, _ := f.do(http.MethodPost, f.orgPath(f.orgB, "/promo-batches"), f.ownerB,
		fmt.Sprintf(`{"name":"B","discount_pct":5,"count":1,"codes":%s}`, codesJSON(b))); code != http.StatusCreated {
		t.Fatalf("org B with the same code = %d %v; want 201", code, out)
	}

	// Limits: 5001 distinct codes and an empty list are refused.
	many := make([]string, 5001)
	for i := range many {
		many[i] = fmt.Sprintf("TSTMANY%07d", i)
	}
	for _, list := range [][]string{many, {}} {
		code, out, _ := f.do(http.MethodPost, batches, f.ownerA,
			fmt.Sprintf(`{"name":"Big","discount_pct":5,"count":1,"codes":%s}`, codesJSON(list...)))
		if code != http.StatusUnprocessableEntity || shopErrCode(out) != "shop.promo_batch_invalid" || promoErrDetails(out)["field"] != "codes" {
			t.Fatalf("list of %d = %d %v; want 422 on codes", len(list), code, out)
		}
	}
}

func sortedCopy(codes ...string) []string {
	out := append([]string(nil), codes...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Two lists sharing a code, sent at once: the organization's batch lock lets
// one in and the other sees the code and writes nothing.
func TestShopPromoBatchCodes_ConcurrentBatchesShareACode(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	f.openShop(1000, 5)
	shared := testPromoCode()
	batches := f.orgPath(f.orgA, "/promo-batches")
	statuses := make([]int, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			statuses[i], _, _ = f.do(http.MethodPost, batches, f.ownerA,
				fmt.Sprintf(`{"name":"Race %d","discount_pct":10,"count":1,"codes":%s}`, i, codesJSON(shared, testPromoCode())))
		}(i)
	}
	close(start)
	wg.Wait()
	created, conflicts := 0, 0
	for _, s := range statuses {
		switch s {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("racing lists = %v; want one 201 and one 409", statuses)
	}
	if n := f.promoBatchCount(); n != 1 {
		t.Fatalf("batches = %d; want 1", n)
	}
	var codes int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_promo_codes WHERE org_id = $1`, f.orgA).Scan(&codes); err != nil || codes != 2 {
		t.Fatalf("codes = %d (%v); want only the winner's 2", codes, err)
	}
}

// One own code, twelve buyers at once: exactly one order takes it; once that
// order is paid the code is used up for everybody.
func TestShopPromoBatchCodes_OneCodeOneOrderUnderRace(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, variant := f.openShop(2000, 100)
	code := testPromoCode()
	batch := f.createPromoBatch(fmt.Sprintf(`{"name":"Race","discount_pct":20,"count":1,"codes":%s}`, codesJSON(code)))

	const buyers = 12
	type result struct {
		status int
		err    string
		token  string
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
			tok, _ := body["order_token"].(string)
			results[i] = result{status, shopErrCode(body), tok}
		}(i, e, p)
	}
	close(start)
	wg.Wait()
	winner := ""
	for i, r := range results {
		switch {
		case r.status == http.StatusCreated:
			if winner != "" {
				t.Fatalf("two orders took the one code")
			}
			winner = r.token
		case r.status == http.StatusUnprocessableEntity && r.err == "promo.in_use":
		default:
			t.Errorf("buyer %d = %d %q; want 201 or 422 promo.in_use", i, r.status, r.err)
		}
	}
	if winner == "" {
		t.Fatal("no order took the code")
	}
	var holders int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM shop_promo_code_orders h JOIN shop_promo_codes c ON c.id = h.code_id
		WHERE c.org_id = $1 AND c.code = $2`, f.orgA, code).Scan(&holders); err != nil || holders != 1 {
		t.Fatalf("orders recorded on the code = %d (%v); want 1", holders, err)
	}
	f.pay(winner)
	wantPromoCounts(t, f.promoBatch(batch["id"].(string)), 1, 0, 0)
	f.remote = "10.77.1.2:4000"
	e, p := randomShopContact()
	if status, body := f.buy(variant, 1, e, p, code); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.used" {
		t.Fatalf("paid code again = %d %v; want 422 promo.used", status, body)
	}
}

// The loss guard: judged on the goods after the discount (delivery not
// counted), equal passes, below is 422 and leaves the code free.
func TestShopPromoBatchCodes_MinimumAfterDiscount(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, variant := f.openShop(4500, 50)
	batches := f.orgPath(f.orgA, "/promo-batches")
	for _, bad := range []string{
		`{"name":"x","discount_pct":10,"count":1,"min_order_after_discount_minor":0}`,
		`{"name":"x","discount_pct":10,"count":1,"min_order_after_discount_minor":100000000001}`,
	} {
		if code, out, _ := f.do(http.MethodPost, batches, f.ownerA, bad); code != http.StatusUnprocessableEntity ||
			promoErrDetails(out)["field"] != "min_order_after_discount_minor" {
			t.Fatalf("POST %s = %d %v; want 422 on min_order_after_discount_minor", bad, code, out)
		}
	}

	// 10 % of one unit (4500) is 450: 4050 of goods remain.
	above := testPromoCode()
	guarded := f.createPromoBatch(fmt.Sprintf(`{"name":"Guard","discount_pct":10,"count":1,"min_order_after_discount_minor":4051,"codes":%s}`, codesJSON(above)))
	if guarded["min_order_after_discount_minor"] != float64(4051) {
		t.Fatalf("batch threshold = %v; want 4051", guarded["min_order_after_discount_minor"])
	}
	e, p := randomShopContact()
	status, body := f.buy(variant, 1, e, p, above)
	if status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.below_minimum" ||
		promoErrDetails(body)["min_order_after_discount_minor"] != float64(4051) {
		t.Fatalf("order of 4050 after the discount under 4051 = %d %v; want 422 promo.below_minimum", status, body)
	}
	wantPromoCounts(t, f.promoBatch(guarded["id"].(string)), 0, 0, 1)
	// Two units: 9000 - 900 = 8100 passes, the delivery fee is not discounted.
	status, body = f.buy(variant, 2, e, p, above)
	if status != http.StatusCreated || body["discount"] != float64(900) || body["total"] != float64(8100+5000) {
		t.Fatalf("order of 8100 after the discount = %d %v; want 201 discount 900 total 13100", status, body)
	}

	// Exactly at the threshold passes.
	equal := testPromoCode()
	f.createPromoBatch(fmt.Sprintf(`{"name":"Equal","discount_pct":10,"count":1,"min_order_after_discount_minor":4050,"codes":%s}`, codesJSON(equal)))
	e, p = randomShopContact()
	if status, body := f.buy(variant, 1, e, p, equal); status != http.StatusCreated || body["discount"] != float64(450) {
		t.Fatalf("order exactly at the threshold = %d %v; want 201 discount 450", status, body)
	}

}

// A code never adds to a running sale: of the two the buyer gets the bigger
// discount. A running 20 % sale makes the 4500 unit cost 3600 (900 off). A
// 10 % code (450) and a 20 % code (900, a tie) are refused with 422
// promo.not_better_than_sale and stay free; a 30 % code (1350 of the regular
// price) takes the 450 it beats the sale by, so the goods cost 3150, and the
// loss guard is judged on that.
func TestShopPromoBatchCodes_BiggerOfSaleAndCode(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, variant := f.openShop(4500, 50)
	now := shopSaleNow(t, f)
	sale := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "promo-bigger", `"discount_kind":"percent","percent":20,"scope":"all"`)
	publishShopSale(t, f, sale)

	for _, pct := range []int{10, 20} {
		weaker := testPromoCode()
		b := f.createPromoBatch(fmt.Sprintf(`{"name":"Weaker %d","discount_pct":%d,"count":1,"codes":%s}`, pct, pct, codesJSON(weaker)))
		e, p := randomShopContact()
		status, body := f.buy(variant, 1, e, p, weaker)
		if status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_better_than_sale" {
			t.Fatalf("%d %% code against a 20 %% sale = %d %v; want 422 promo.not_better_than_sale", pct, status, body)
		}
		wantPromoCounts(t, f.promoBatch(b["id"].(string)), 0, 0, 1)
	}

	better, guarded := testPromoCode(), testPromoCode()
	b := f.createPromoBatch(fmt.Sprintf(`{"name":"Better","discount_pct":30,"count":1,"min_order_after_discount_minor":3150,"codes":%s}`, codesJSON(better)))
	f.createPromoBatch(fmt.Sprintf(`{"name":"Better guarded","discount_pct":30,"count":1,"min_order_after_discount_minor":3151,"codes":%s}`, codesJSON(guarded)))
	e, p := randomShopContact()
	if status, body := f.buy(variant, 1, e, p, guarded); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.below_minimum" {
		t.Fatalf("3150 after the code under a 3151 guard = %d %v; want 422 promo.below_minimum", status, body)
	}
	e, p = randomShopContact()
	status, body := f.buy(variant, 1, e, p, better)
	if status != http.StatusCreated || body["subtotal"] != float64(3600) || body["discount"] != float64(450) || body["total"] != float64(3150+5000) {
		t.Fatalf("30 %% code against a 20 %% sale = %d %v; want subtotal 3600 discount 450 total 8150", status, body)
	}
	wantPromoCounts(t, f.promoBatch(b["id"].(string)), 0, 1, 0)
}
