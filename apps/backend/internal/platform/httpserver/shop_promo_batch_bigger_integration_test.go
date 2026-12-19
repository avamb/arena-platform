//go:build integration

package httpserver

// More cases of the "one discount, the bigger" rule for one-time codes (see
// TestShopPromoBatchCodes_BiggerOfSaleAndCode): a mixed cart, a quantity with
// rounding remainders, a fixed-price sale, a 100 % code, and the code of a
// refused order used again once nothing beats it.

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// buyCart places an order for several lines with one optional code.
func (f *shopFixture) buyCart(lines [][2]any, promo string) (int, map[string]any) {
	f.t.Helper()
	items := ""
	for i, l := range lines {
		if i > 0 {
			items += ","
		}
		items += fmt.Sprintf(`{"variant_id":%q,"qty":%d}`, l[0], l[1])
	}
	e, p := randomShopContact()
	code, body, _ := f.do(http.MethodPost, "/v1/public/shop/"+f.orgASlug+"/checkout", "", fmt.Sprintf(`{
		"items":[%s],
		"buyer":{"name":"Buyer","email":%q,"phone":%q},
		"ship":{"address1":"Herzl 1","city":"Haifa","postal":"3100000","country":"IL"},
		"locale":"ru","return_url":"%s/checkout","promo_code":%q}`, items, e, p, shopTestBase, promo))
	return code, body
}

func (f *shopFixture) addProduct(price, stock int) (string, string) {
	f.t.Helper()
	code, body, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/products"), f.ownerA, fmt.Sprintf(
		`{"title":"Extra %s","status":"active","variants":[{"price_minor":%d,"stock":%d,"sku":"X%s"}]}`,
		uuid.NewString()[:6], price, stock, uuid.NewString()[:6]))
	if code != http.StatusCreated {
		f.t.Fatalf("POST product = %d %v", code, body)
	}
	return body["id"].(string), body["variants"].([]any)[0].(map[string]any)["id"].(string)
}

func fixedPriceSale(t *testing.T, f *shopFixture, slug, product, variant string, price int) string {
	t.Helper()
	now := shopSaleNow(t, f)
	id := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), slug, fmt.Sprintf(
		`"discount_kind":"fixed_price","scope":"selected","items":[{"product_id":%q,"variant_id":%q,"price_minor":%d}]`, product, variant, price))
	publishShopSale(t, f, id)
	return id
}

// One line on a 50 % sale (10000 -> 5000), one without: the comparison is on
// the whole cart, sale 5000 against the code's percent of 20000.
func TestShopPromoBatchCodes_MixedCartBiggerDiscount(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	pA, vA := f.openShop(10000, 20)
	_, vB := f.addProduct(10000, 20)
	fixedPriceSale(t, f, "mixed", pA, vA, 5000)
	cart := [][2]any{{vA, 1}, {vB, 1}}

	weak, strong := testPromoCode(), testPromoCode()
	f.createPromoBatch(fmt.Sprintf(`{"name":"Weak","discount_pct":15,"count":1,"codes":%s}`, codesJSON(weak)))
	sb := f.createPromoBatch(fmt.Sprintf(`{"name":"Strong","discount_pct":30,"count":1,"codes":%s}`, codesJSON(strong)))
	// 15 % of 20000 = 3000 < the sale's 5000.
	if status, body := f.buyCart(cart, weak); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_better_than_sale" {
		t.Fatalf("15 %% code on a mixed cart = %d %v; want 422 promo.not_better_than_sale", status, body)
	}
	// 30 % of 20000 = 6000: 1000 on top of the sale, the goods cost 14000.
	status, body := f.buyCart(cart, strong)
	if status != http.StatusCreated || body["subtotal"] != float64(15000) || body["discount"] != float64(1000) || body["total"] != float64(14000+5000) {
		t.Fatalf("30 %% code on a mixed cart = %d %v; want subtotal 15000 discount 1000 total 19000", status, body)
	}
	wantPromoCounts(t, f.promoBatch(sb["id"].(string)), 0, 1, 0)
}

// Several units: the code's discount is rounded down once on the whole cart
// (30 % of 9999 = 2999), the goods cost regular minus that.
func TestShopPromoBatchCodes_RoundingRemainderUnderASale(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, v := f.openShop(3333, 50)
	now := shopSaleNow(t, f)
	publishShopSale(t, f, createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "rounding", `"discount_kind":"percent","percent":20,"scope":"all"`))
	code := testPromoCode()
	f.createPromoBatch(fmt.Sprintf(`{"name":"Round","discount_pct":30,"count":1,"codes":%s}`, codesJSON(code)))
	// 20 % off 3333 is 2666 a unit, 7998 for three; the code takes 2999 of 9999.
	status, body := f.buyCart([][2]any{{v, 3}}, code)
	if status != http.StatusCreated || body["subtotal"] != float64(7998) || body["discount"] != float64(998) || body["total"] != float64(7000+5000) {
		t.Fatalf("3 units = %d %v; want subtotal 7998 discount 998 total 12000", status, body)
	}
}

// A fixed-price sale is weighed the same way.
func TestShopPromoBatchCodes_FixedPriceSale(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	p, v := f.openShop(10000, 50)
	fixedPriceSale(t, f, "fixed-vs-code", p, v, 7000) // sale takes 3000
	same, better := testPromoCode(), testPromoCode()
	f.createPromoBatch(fmt.Sprintf(`{"name":"Tie","discount_pct":30,"count":1,"codes":%s}`, codesJSON(same)))
	f.createPromoBatch(fmt.Sprintf(`{"name":"Better","discount_pct":40,"count":1,"codes":%s}`, codesJSON(better)))
	if status, body := f.buyCart([][2]any{{v, 1}}, same); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_better_than_sale" {
		t.Fatalf("30 %% code against a 3000 fixed-price sale = %d %v; want 422 promo.not_better_than_sale", status, body)
	}
	status, body := f.buyCart([][2]any{{v, 1}}, better)
	if status != http.StatusCreated || body["subtotal"] != float64(7000) || body["discount"] != float64(1000) || body["total"] != float64(6000+5000) {
		t.Fatalf("40 %% code against a fixed-price sale = %d %v; want discount 1000 total 11000", status, body)
	}
}

// A 100 % code beats any sale: the goods cost nothing, the delivery fee is
// charged as always.
func TestShopPromoBatchCodes_FullCodeBeatsASale(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, v := f.openShop(4500, 50)
	now := shopSaleNow(t, f)
	publishShopSale(t, f, createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "full-code", `"discount_kind":"percent","percent":50,"scope":"all"`))
	code := testPromoCode()
	f.createPromoBatch(fmt.Sprintf(`{"name":"Full","discount_pct":100,"count":1,"codes":%s}`, codesJSON(code)))
	status, body := f.buyCart([][2]any{{v, 1}}, code)
	if status != http.StatusCreated || body["subtotal"] != float64(2250) || body["discount"] != float64(2250) || body["total"] != float64(5000) {
		t.Fatalf("100 %% code under a 50 %% sale = %d %v; want subtotal 2250 discount 2250 total 5000 (delivery only)", status, body)
	}
}

// A refusal leaves the code free: once the sale is stopped the same code
// takes its full percent.
func TestShopPromoBatchCodes_RefusedCodeWorksWithoutTheSale(t *testing.T) {
	f := newShopFixture(t)
	shopPromoCleanup(f)
	_, v := f.openShop(4500, 50)
	now := shopSaleNow(t, f)
	sale := createShopSale(t, f, now.Add(-time.Hour), now.Add(time.Hour), "stop-me", `"discount_kind":"percent","percent":50,"scope":"all"`)
	publishShopSale(t, f, sale)
	code := testPromoCode()
	b := f.createPromoBatch(fmt.Sprintf(`{"name":"Later","discount_pct":15,"count":1,"codes":%s}`, codesJSON(code)))
	if status, body := f.buyCart([][2]any{{v, 1}}, code); status != http.StatusUnprocessableEntity || shopErrCode(body) != "promo.not_better_than_sale" {
		t.Fatalf("15 %% code under a 50 %% sale = %d %v; want 422", status, body)
	}
	wantPromoCounts(t, f.promoBatch(b["id"].(string)), 0, 0, 1)
	if c, out, _ := f.do(http.MethodPost, f.orgPath(f.orgA, "/sales/"+sale+"/stop"), f.ownerA, ""); c != http.StatusOK {
		t.Fatalf("stop sale = %d %v", c, out)
	}
	status, body := f.buyCart([][2]any{{v, 1}}, code)
	if status != http.StatusCreated || body["subtotal"] != float64(4500) || body["discount"] != float64(675) {
		t.Fatalf("same code without a sale = %d %v; want subtotal 4500 discount 675", status, body)
	}
	wantPromoCounts(t, f.promoBatch(b["id"].(string)), 0, 1, 0)
}
