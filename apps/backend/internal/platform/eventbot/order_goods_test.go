package eventbot

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// The card names the order's sum "Tickets", lists the goods with their
// collection note and refunds, and ends with the total payment.
func TestOrderCard_Goods(t *testing.T) {
	t.Parallel()
	b := ecTestBot(t)
	d := orderDetail(t, "paid", "", 1, "")
	plain := b.orderCardText("en", d, testMeta, true, false)
	if strings.Contains(plain, "Goods") || strings.Contains(plain, "Total payment") {
		t.Fatalf("an order without goods must have no goods part:\n%s", plain)
	}

	d.Goods = &[]openapi.OrderGoods{{
		Number: 77, Status: "partially_refunded", Currency: d.Currency, Total: 1800, RefundedMinor: 900,
		PickupText: "Bar <by> the door",
		Items:      []openapi.OrderGoodsItem{{ProductTitle: "Poster", VariantTitle: "A2", Qty: 2, UnitPrice: 900, Total: 1800}},
	}}
	got := b.orderCardText("en", d, testMeta, true, false)
	for _, want := range []string{
		"Tickets " + FormatMoney(int64(d.Total), d.Currency, "en"),
		"Shop order №77 · Partially refunded",
		"Poster · A2 × 2 · " + FormatMoney(1800, d.Currency, "en"),
		"Pickup: Bar &lt;by&gt; the door",
		"Goods refunded: " + FormatMoney(900, d.Currency, "en"),
		"Tickets: " + FormatMoney(int64(d.Total), d.Currency, "en"),
		"Goods: " + FormatMoney(1800, d.Currency, "en"),
		"Total payment: " + FormatMoney(int64(d.Total)+1800, d.Currency, "en"),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("card lacks %q:\n%s", want, got)
		}
	}

	row := OrderRowLabel(openapi.OrderListItem{SystemId: 5, Status: "paid", Currency: d.Currency, Total: 5000, Goods: d.Goods}, "en")
	if !strings.Contains(row, "🛍 "+FormatMoney(1800, d.Currency, "en")) {
		t.Errorf("list row lacks the goods amount: %s", row)
	}
}
