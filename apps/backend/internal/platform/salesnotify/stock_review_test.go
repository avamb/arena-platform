package salesnotify

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestStockReviewText(t *testing.T) {
	id := uuid.New()
	s := ShopOrder{Order: gen.ShopOrderRow{BuyerName: "A & B", Total: 2000, Currency: "ILS"}, Items: []gen.ShopOrderItemRow{{VariantID: &id, ProductTitle: "<Box>"}, {ProductTitle: "Other"}}}
	msg := stockReviewText(s, "Concert", time.Date(2026, 1, 1, 17, 30, 0, 0, time.UTC), "UTC", []missingItem{{id, 3, 1}})
	for _, part := range []string{"Товара не хватило", "A &amp; B", "Concert", "17:30", "&lt;Box&gt;", "× 2", shopMoney(2000, "ILS", "ru"), "Вернуть деньги за товар", "Оплачено, выдадим"} {
		if !strings.Contains(msg, part) {
			t.Errorf("missing %q in %s", part, msg)
		}
	}
	if strings.Contains(msg, "Other") {
		t.Fatal(msg)
	}
}
