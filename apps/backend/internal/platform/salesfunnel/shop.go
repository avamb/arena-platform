package salesfunnel

import "strings"

// The browser steps of the merchandise shop's funnel
// (POST /v1/public/shop/{org_slug}/funnel). They are also the values of the
// table CHECK in migration 0270.
const (
	ShopStepShopView     = "shop_view"
	ShopStepProductView  = "product_view"
	ShopStepAddToCart    = "add_to_cart"
	ShopStepCheckoutOpen = "checkout_open"
)

// The server steps of the shop's funnel, counted from shop_orders by the read
// and never written by the beacon. StepPaymentOpen and StepPaid carry the same
// names as in the ticket funnel.
const ShopStepOrderCreated = "order_created"

// ShopClientSteps are the steps the storefront beacon counts, in funnel order.
var ShopClientSteps = []string{ShopStepShopView, ShopStepProductView, ShopStepAddToCart, ShopStepCheckoutOpen}

// ShopSteps are all seven steps of the shop funnel an organizer reads, in order.
var ShopSteps = []string{
	ShopStepShopView, ShopStepProductView, ShopStepAddToCart, ShopStepCheckoutOpen,
	ShopStepOrderCreated, StepPaymentOpen, StepPaid,
}

// ParseShopStep returns step when it is one of the steps the storefront beacon
// counts.
func ParseShopStep(step string) (string, bool) {
	for _, s := range ShopClientSteps {
		if step == s {
			return s, true
		}
	}
	return "", false
}

// ShopStepHasProduct is true for the steps that are about one product.
func ShopStepHasProduct(step string) bool {
	return step == ShopStepProductView || step == ShopStepAddToCart
}

// ShopLimitKey is the key of the rate-limit bucket of one shop: the
// organization slug, lower-cased and cut like the page slugs of LimitKey.
func ShopLimitKey(orgSlug string) string {
	return "funnel/s/" + cut(strings.ToLower(strings.TrimSpace(orgSlug)), MaxSlugLength)
}
