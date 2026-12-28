package conversions

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

func newShopFake(consent *bool) (*fakeStore, Delivery) {
	id := uuid.New()
	d := Delivery{ID: uuid.New(), ShopOrderID: &id, OrgID: uuid.New(), Provider: "meta", Kind: "purchase", CreatedAt: time.Unix(1700000000, 0)}
	return &fakeStore{
		settings: Settings{MetaPixelID: "123", MetaCAPIToken: "tok-secret", MetaTestEventCode: "TEST123"},
		due:      []Delivery{d},
		shopOrder: ShopOrderData{Consent: consent, OrderData: OrderData{
			Number: "1875", Total: 11050, Currency: "ILS", Email: "Buyer@Example.com", Phone: "+972 50-123", Name: "Anna Levi",
			Context: BuyerContext{FBP: "fb.1.1.2", FBC: "fb.1.3.clk", ClientIP: "203.0.113.5", UserAgent: "UA/1", PageURL: "https://www.shop.test/checkout"},
			Products: []OrderProduct{
				{ID: "rose-2022", Title: "Rosé", Quantity: 2, UnitPrice: 2525, Total: 5050},
				{ID: "mug", Title: "Mug", Quantity: 1, UnitPrice: 1000, Total: 1000},
			},
		}},
	}, d
}

// The server's Purchase of a shop order must be the browser pixel's one:
// event id order-<number>, slugs, prices and total (apps/shop-page pixel.ts).
// Contacts are added only with an explicit yes, and the settings' test event
// code is never used for a real order.
func TestShopPurchase_PayloadAndConsent(t *testing.T) {
	yes := true
	for name, consent := range map[string]*bool{"not asked": nil, "explicit yes": &yes} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(b, &got)
			}))
			defer srv.Close()
			f, _ := newShopFake(consent)
			if _, err := RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: srv.URL}}, slog.Default(), time.Now()); err != nil || f.status != "sent" {
				t.Fatalf("status=%s reason=%s err=%v", f.status, f.reason, err)
			}
			if _, ok := got["test_event_code"]; ok {
				t.Error("a real shop order must not carry the test event code")
			}
			ev := got["data"].([]any)[0].(map[string]any)
			if ev["event_name"] != "Purchase" || ev["event_id"] != "order-1875" || ev["event_source_url"] != "https://www.shop.test/checkout" {
				t.Errorf("event = %v", ev)
			}
			cd := ev["custom_data"].(map[string]any)
			if cd["value"] != 110.5 || cd["currency"] != "ILS" || cd["order_id"] != "1875" || cd["num_items"] != 3.0 {
				t.Errorf("custom_data = %v", cd)
			}
			if ids := cd["content_ids"].([]any); len(ids) != 2 || ids[0] != "rose-2022" || ids[1] != "mug" {
				t.Errorf("content_ids = %v", ids)
			}
			if c := cd["contents"].([]any)[0].(map[string]any); c["id"] != "rose-2022" || c["quantity"] != 2.0 || c["item_price"] != 25.25 {
				t.Errorf("contents[0] = %v", c)
			}
			ud := ev["user_data"].(map[string]any)
			if ud["fbp"] != "fb.1.1.2" || ud["fbc"] != "fb.1.3.clk" || ud["client_ip_address"] != "203.0.113.5" || ud["client_user_agent"] != "UA/1" {
				t.Errorf("user_data = %v", ud)
			}
			for _, k := range []string{"em", "ph", "fn", "ln"} {
				if _, ok := ud[k]; ok != (consent != nil) {
					t.Errorf("user_data[%s] present = %v with consent %v", k, ok, consent != nil)
				}
			}
		})
	}
}

func TestShopPurchase_NotSent(t *testing.T) {
	no := false
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	for reason, setup := range map[string]func(*fakeStore){
		"no_consent":       func(f *fakeStore) { f.shopOrder.Consent = &no },
		"no_context":       func(f *fakeStore) { f.shopOrder.Context = BuyerContext{} },
		"not_configured":   func(f *fakeStore) { f.settings.MetaCAPIToken = "" },
		"unknown_provider": func(f *fakeStore) { f.due[0].Provider = "ga4" },
	} {
		f, _ := newShopFake(nil)
		setup(f)
		_, _ = RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: srv.URL}, GA4: GA4Sender{BaseURL: srv.URL}}, slog.Default(), time.Now())
		if f.status != "skipped" || f.reason != reason {
			t.Errorf("want skipped %s, got %s %s", reason, f.status, f.reason)
		}
	}
	if hits != 0 {
		t.Errorf("%d requests left the platform", hits)
	}
}

func TestShopPurchase_FailuresLikeTickets(t *testing.T) {
	srv := graphErrorServer(400, 190, 460)
	defer srv.Close()
	f, _ := newShopFake(nil)
	f.settings.MetaTokenSource = TokenSourceConnection
	c := &connFake{fakeStore: f, connStatus: "active"}
	_, _ = RunOnce(context.Background(), c, Senders{Meta: MetaSender{BaseURL: srv.URL}}, slog.Default(), time.Now())
	if f.status != "failed" || c.invalidCalls != 1 || c.connError != "graph_190" {
		t.Errorf("190: status=%s calls=%d conn=%s", f.status, c.invalidCalls, c.connError)
	}

	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
	defer busy.Close()
	now := time.Now()
	f, _ = newShopFake(nil)
	_, _ = RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: busy.URL}}, slog.Default(), now)
	if f.retryAt.IsZero() || !f.retryAt.Equal(now.Add(Backoff(0))) {
		t.Errorf("503: status=%s retry at %v, want %v", f.status, f.retryAt, now.Add(Backoff(0)))
	}
}

func TestDispatcher_ShopOrderPaid(t *testing.T) {
	f := &fakeStore{}
	leg := NewDispatcher(f, nil)
	id := uuid.New()
	for _, ev := range []outbox.Event{
		{EventType: EventShopOrderPaid, AggregateID: id.String()},
		{EventType: EventShopOrderPaid, AggregateID: "not-a-uuid"},
		{EventType: "v1.shop.order.refunded", AggregateID: id.String()},
		{EventType: EventOrderPaid, AggregateID: id.String()},
	} {
		if err := leg.Dispatch(context.Background(), ev); err != nil {
			t.Fatalf("%s: %v", ev.EventType, err)
		}
	}
	if len(f.shopQueued) != 1 || f.shopQueued[0] != id {
		t.Errorf("queued = %v, want only %s", f.shopQueued, id)
	}
}
