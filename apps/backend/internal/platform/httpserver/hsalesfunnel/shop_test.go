package hsalesfunnel

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
)

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s) // allow:timeformat: a calendar date
	if err != nil {
		panic(err)
	}
	return t
}

func shopInput(since string) ShopInput {
	in := ShopInput{
		From: day("2026-12-10"), To: day("2026-12-20"), Timezone: "Asia/Jerusalem",
		Client: []gen.SalesFunnelClientRow{
			{Step: "shop_view", UTMSource: "ig", UTMCampaign: "120210", Hits: 60, SuspectHits: 3},
			{Step: "shop_view", UTMSource: "fb", Hits: 10},
			{Step: "shop_view", Hits: 30},
			{Step: "product_view", UTMSource: "ig", UTMCampaign: "120210", Hits: 50},
			{Step: "add_to_cart", Hits: 20},
			{Step: "checkout_open", Hits: 10},
			{Step: "unknown", Hits: 999},
		},
		Server: []gen.ShopFunnelServerRow{
			{UTMSource: "ig", UTMCampaign: "120210", Currency: "ILS", Started: 3, PaymentOpen: 3, Paid: 2, PaidOrders: 3, Revenue: 9000},
			{Currency: "ILS", Started: 3, PaymentOpen: 2, Paid: 1, PaidOrders: 1, Revenue: 1000},
		},
		ServerTotals: gen.ShopFunnelServerTotals{Started: 5, PaymentOpen: 4, Paid: 3},
		Products:     []gen.ShopFunnelProductRow{{ProductID: uuid.New(), Slug: "red", Title: "Red", Views: 40, Carts: 12, Paid: 2}},
	}
	if since != "" {
		d := day(since)
		in.Since = &d
	}
	return in
}

func shopStep(steps []Step, name string) Step {
	for _, s := range steps {
		if s.Step == name {
			return s
		}
	}
	return Step{Step: "missing"}
}

func TestShopSteps_IndexesMatchTheList(t *testing.T) {
	for i, name := range map[int]string{
		iShopView: "shop_view", iShopProductView: "product_view", iShopAddToCart: "add_to_cart",
		iShopCheckoutOpen: "checkout_open", iShopOrder: "order_created", iShopPayOpen: "payment_open", iShopPaid: "paid",
	} {
		if salesfunnel.ShopSteps[i] != name {
			t.Errorf("step %d = %s; want %s", i, salesfunnel.ShopSteps[i], name)
		}
	}
	if len(salesfunnel.ShopSteps) != iShopPaid+1 || len(salesfunnel.ShopSteps) > nSteps {
		t.Errorf("%d shop steps", len(salesfunnel.ShopSteps))
	}
}

func TestBuildShop_WholeWindow(t *testing.T) {
	out := BuildShop(shopInput("2026-12-09"))
	want := []int64{100, 50, 20, 10, 5, 4, 3}
	for i, s := range out.Steps {
		if s.Count == nil || *s.Count != want[i] {
			t.Errorf("%s = %v; want %d", s.Step, s.Count, want[i])
		}
	}
	if s := out.Steps[iShopOrder]; s.ShareOfPrevious == nil || *s.ShareOfPrevious != 0.5 {
		t.Errorf("order_created share = %v; want 0.5", s.ShareOfPrevious)
	}
	if out.Steps[0].SuspectCount != 3 || out.Steps[0].ShareOfPrevious != nil {
		t.Errorf("shop_view = %+v", out.Steps[0])
	}
	if out.PaidOrders != 4 || len(out.Revenue) != 1 || out.Revenue[0] != (Money{Currency: "ILS", AmountMinor: 10000}) {
		t.Errorf("paid orders %d, revenue %v", out.PaidOrders, out.Revenue)
	}
	if len(out.Sources) != 3 || out.Sources[0].UTMSource != "ig" || out.Sources[0].TrafficKind != TrafficAd || out.Sources[0].PaidOrders != 3 {
		t.Errorf("sources = %+v", out.Sources)
	}
	if out.TrafficSummary == nil || *out.TrafficSummary != (TrafficSummary{AdViews: 60, OtherViews: 30, MetaUnlabeledViews: 10}) {
		t.Errorf("traffic = %+v", out.TrafficSummary)
	}
	if p := out.Products[0]; p.ProductView == nil || *p.ProductView != 40 || *p.AddToCart != 12 || p.Paid != 2 {
		t.Errorf("product = %+v", p)
	}
	raw, err := json.Marshal(out.Sources[0])
	if err != nil || !strings.Contains(string(raw), `"utm_source":"ig"`) || !strings.Contains(string(raw), `"paid_orders":3`) {
		t.Errorf("source JSON = %s (%v)", raw, err)
	}
}

func TestBuildShop_NoBrowserDataIsNullNotZero(t *testing.T) {
	for name, since := range map[string]string{"never": "", "after the window": "2026-12-21"} {
		in := shopInput(since)
		in.Client = nil
		out := BuildShop(in)
		if out.TrafficSummary != nil {
			t.Errorf("%s: traffic = %+v; want null", name, out.TrafficSummary)
		}
		if (out.BrowserSince == nil) != (since == "") {
			t.Errorf("%s: browser_since = %v", name, out.BrowserSince)
		}
		lists := [][]Step{out.Steps}
		for _, s := range out.Sources {
			lists = append(lists, s.Steps)
		}
		if len(lists) != 3 {
			t.Fatalf("%s: %d step lists; want the total and two sources", name, len(lists))
		}
		for _, steps := range lists {
			for i, s := range steps {
				if (s.Count == nil) != (i < iShopOrder) {
					t.Errorf("%s: %s count = %v", name, s.Step, s.Count)
				}
			}
			if steps[iShopOrder].ShareOfPrevious != nil || steps[iShopPayOpen].ShareOfPrevious == nil {
				t.Errorf("%s: shares = %+v", name, steps)
			}
		}
		if p := out.Products[0]; p.ProductView != nil || p.AddToCart != nil || p.Paid != 2 {
			t.Errorf("%s: product = %+v", name, p)
		}
	}
}

func TestBuildShop_PartialWindowHasNoOrderShare(t *testing.T) {
	out := BuildShop(shopInput("2026-12-20"))
	lists := [][]Step{out.Steps}
	for _, s := range out.Sources {
		lists = append(lists, s.Steps)
	}
	for _, steps := range lists {
		if s := shopStep(steps, "order_created"); s.Count == nil || s.ShareOfPrevious != nil {
			t.Errorf("order_created = %+v; want a count and no share", s)
		}
	}
	if s := shopStep(out.Steps, "product_view"); s.Count == nil || s.ShareOfPrevious == nil {
		t.Errorf("product_view = %+v; want a count and a share", s)
	}
	if out.TrafficSummary == nil {
		t.Error("traffic summary is null in a partly counted window")
	}
}

func TestBuildShop_EmptyListsAndTheSourceCap(t *testing.T) {
	raw, err := json.Marshal(BuildShop(ShopInput{From: day("2026-12-01"), To: day("2026-12-02"), Timezone: "UTC"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"sources":[]`, `"products":[]`, `"revenue":[]`, `"traffic_summary":null`, `"browser_since":null`, `"paid_orders":0`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s misses %s", raw, want)
		}
	}
	in := shopInput("2026-12-10")
	in.Client = nil
	for i := 0; i < maxSources+10; i++ {
		in.Client = append(in.Client, gen.SalesFunnelClientRow{Step: "shop_view", UTMSource: fmt.Sprintf("s%d", i), Hits: 1})
	}
	out := BuildShop(in)
	if len(out.Sources) != maxSources || out.TrafficSummary.OtherViews != maxSources+10 {
		t.Errorf("%d sources, %d other views", len(out.Sources), out.TrafficSummary.OtherViews)
	}
}
