package salesfunnel

import (
	"strings"
	"testing"
)

func TestParseShopStep_OnlyTheFourBrowserSteps(t *testing.T) {
	for _, s := range []string{"shop_view", "product_view", "add_to_cart", "checkout_open"} {
		if got, ok := ParseShopStep(s); !ok || got != s {
			t.Errorf("ParseShopStep(%q) = %q, %v; want accepted", s, got, ok)
		}
		if _, ok := ParseStep(s); ok {
			t.Errorf("the ticket beacon accepts the shop step %q", s)
		}
	}
	for _, s := range []string{"", "order_created", "payment_open", "paid", "view", "Shop_view", " shop_view"} {
		if _, ok := ParseShopStep(s); ok {
			t.Errorf("ParseShopStep(%q) accepted; want refused", s)
		}
	}
	if got := strings.Join(ShopSteps, ","); got != "shop_view,product_view,add_to_cart,checkout_open,order_created,payment_open,paid" {
		t.Errorf("ShopSteps = %s", got)
	}
}

func TestShopStepHasProduct(t *testing.T) {
	want := map[string]bool{"shop_view": false, "product_view": true, "add_to_cart": true, "checkout_open": false}
	for s, w := range want {
		if got := ShopStepHasProduct(s); got != w {
			t.Errorf("ShopStepHasProduct(%q) = %v", s, got)
		}
	}
}

func TestShopLimitKey(t *testing.T) {
	if got := ShopLimitKey(" Acme "); got != "funnel/s/acme" {
		t.Errorf("key = %q", got)
	}
	if k := ShopLimitKey(strings.Repeat("A", 5000)); len(k) > MaxSlugLength+len("funnel/s/") {
		t.Errorf("key %d bytes; want it cut", len(k))
	}
}
