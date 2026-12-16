package hfeed

import (
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

func TestMyTicketsGoods(t *testing.T) {
	got := myTicketsGoods([]mytickets.GoodsOrder{{
		Status: "paid", Total: 1500, Currency: "EUR",
		Items: []gen.ShopOrderItemRow{
			{ProductTitle: "Badge", VariantTitle: "Default Title", Qty: 1, TotalMinor: 500},
			{ProductTitle: "Shirt", VariantTitle: "L", Qty: 1, TotalMinor: 1000},
		},
	}})
	if len(got) != 1 || got[0].Status != "paid" || got[0].Items[0].Title != "Badge" || got[0].Items[1].Title != "Shirt (L)" {
		t.Fatalf("goods = %+v", got)
	}
	for _, c := range [][3]string{
		{"paid", "waiting", "paid"}, {"shipped", "handed_over", "ready"}, {"shipped", "delivered", "collected"},
		{"manual_review", "", "review"}, {"refunded", "delivered", "refunded"},
	} {
		if s := goodsStatus(c[0], c[1]); s != c[2] {
			t.Errorf("goodsStatus(%q, %q) = %q, want %q", c[0], c[1], s, c[2])
		}
	}
}
