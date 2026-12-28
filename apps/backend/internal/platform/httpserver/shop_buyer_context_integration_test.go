//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/conversions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// TestShop_BuyerContext takes the storefront checkout through the real router:
// the browser context is stored with the server-seen IP, a broken one never
// refuses the order, the paid order queues one Meta delivery, and erasing the
// buyer's account empties the context.
func TestShop_BuyerContext(t *testing.T) {
	f := newShopFixture(t)
	_, variant := f.openShop(4500, 50)
	ctx := context.Background()
	checkout := func(email, bc string) (uuid.UUID, string) {
		t.Helper()
		if bc != "" {
			bc = `,"buyer_context":` + bc
		}
		f.remote = "203.0.113." + fmt.Sprint(len(email)) + ":4000"
		code, body, _ := f.do(http.MethodPost, "/v1/public/shop/"+f.orgASlug+"/checkout", "", fmt.Sprintf(`{
			"items":[{"variant_id":%q,"qty":1}],"buyer":{"name":"Anna","email":%q,"phone":"+972501112233"},
			"ship":{"address1":"Herzl 1","city":"Haifa","postal":"3100000","country":"IL"},
			"locale":"en","return_url":"%s/checkout"%s}`, variant, email, shopTestBase, bc))
		if code != http.StatusCreated {
			t.Fatalf("checkout with context %s = %d %v", bc, code, body)
		}
		token := body["order_token"].(string)
		o, err := f.q.GetShopOrderByToken(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		return o.ID, token
	}
	stored := func(id uuid.UUID) (conversions.BuyerContext, *bool, bool) {
		t.Helper()
		var raw []byte
		var consent *bool
		err := f.pool.QueryRow(ctx, `SELECT context, tracking_consent FROM shop_order_buyer_contexts WHERE order_id = $1`, id).Scan(&raw, &consent)
		if errors.Is(err, pgx.ErrNoRows) {
			return conversions.BuyerContext{}, nil, false
		}
		if err != nil {
			t.Fatal(err)
		}
		var bc conversions.BuyerContext
		if err := json.Unmarshal(raw, &bc); err != nil {
			t.Fatal(err)
		}
		return bc, consent, true
	}
	suffix := uuid.NewString()[:8]

	for i, bad := range []string{"", `null`, `"x"`, `[1]`, `{"fbp":7}`} {
		id, _ := checkout(fmt.Sprintf("bad%s-%s@example.test", "xxxxx"[:i], suffix), bad)
		if bc, _, ok := stored(id); ok {
			t.Errorf("context %q stored as %+v", bad, bc)
		}
	}
	id, _ := checkout("refused-buyer-"+suffix+"@example.test", `{"fbp":"fb.1.1.2","tracking_consent":false}`)
	if _, consent, ok := stored(id); !ok || consent == nil || *consent {
		t.Errorf("a refusal stored as %v (row %v)", consent, ok)
	}

	email := "good-long-address-" + suffix + "@example.test"
	id, token := checkout(email, `{"fbp":"fb.1.1.2","fbc":"fb.1.3.clk","page_url":"https://shop.test/checkout"}`)
	bc, consent, ok := stored(id)
	if !ok || consent != nil || bc.FBP != "fb.1.1.2" || bc.FBC != "fb.1.3.clk" || bc.PageURL != "https://shop.test/checkout" ||
		bc.ClientIP != fmt.Sprintf("203.0.113.%d", len(email)) {
		t.Fatalf("stored = %+v consent %v row %v", bc, consent, ok)
	}

	f.exec(`INSERT INTO org_conversion_settings (org_id, meta_pixel_id, meta_capi_token) VALUES ($1, '1352226752766944', 'meta-token-123')`, f.orgA)
	f.pay(token)
	if n := f.outboxCount(shop.EventOrderPaid, id); n != 1 {
		t.Fatalf("paid events = %d", n)
	}
	leg := conversions.NewDispatcher(conversions.NewPGStore(f.pool), nil)
	for i := 0; i < 2; i++ {
		_ = leg.Dispatch(ctx, outbox.Event{EventType: shop.EventOrderPaid, AggregateID: id.String()})
	}
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM conversion_deliveries WHERE shop_order_id = $1`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("deliveries = %d err %v, want 1", n, err)
	}

	// The buyer erases their account: the order still waits to be handed over
	// and keeps its address, the browser context goes at once.
	u, err := f.q.InsertUser(ctx, email, "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	f.users = append(f.users, u.ID)
	if n, err := f.q.ForgetUserShopOrders(ctx, u.ID); err != nil || n != 0 {
		t.Fatalf("ForgetUserShopOrders = %d, %v; an open order keeps its address", n, err)
	}
	if bc, _, _ := stored(id); bc != (conversions.BuyerContext{}) {
		t.Errorf("context after the erasure = %+v", bc)
	}
}
