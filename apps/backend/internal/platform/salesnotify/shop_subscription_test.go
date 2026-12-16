package salesnotify

import (
	"strings"
	"testing"
)

func TestFormatShopSubscriptionUnpaid_OrgLanguageNoBuyerData(t *testing.T) {
	ru := FormatShopSubscriptionUnpaid("ru", "Vino & Co", 42)
	for _, want := range []string{"Подписка №42", "Vino &amp; Co", "Возобновить"} {
		if !strings.Contains(ru, want) {
			t.Errorf("missing %q in %q", want, ru)
		}
	}
	en := FormatShopSubscriptionUnpaid("", "Org", 7)
	if !strings.Contains(en, "Subscription #7") || strings.Contains(en, "salesnotify.") {
		t.Errorf("English fallback: %q", en)
	}
}

func TestRouteShopNotice_ReachesTheShopSalesChatOnly(t *testing.T) {
	subs := []Subscription{
		{ID: "tickets", OrgID: "o", OnOrderPaid: true, Kinds: []string{KindTickets}},
		{ID: "sale", OrgID: "o", OnOrderPaid: true, Kinds: []string{KindShopSale}},
		{ID: "delivery", OrgID: "o", OnOrderPaid: true, Kinds: []string{KindShopDelivery}},
		{ID: "off", OrgID: "o", OnOrderPaid: false, Kinds: []string{KindShopSale}},
		{ID: "other", OrgID: "x", OnOrderPaid: true, Kinds: []string{KindShopSale}},
	}
	sale, delivery := RouteShop(subs, "o", TriggerShopOrderReview, false)
	if len(sale) != 1 || sale[0].ID != "sale" || len(delivery) != 0 {
		t.Fatalf("sale %v delivery %v", sale, delivery)
	}
}
