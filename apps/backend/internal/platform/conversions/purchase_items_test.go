package conversions

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func sampleSessions() []OrderSession {
	return []OrderSession{{
		SessionID: "sess-1", EventID: "evt-1", EventName: "Silver Hoof", Venue: "Palac Akropolis",
		City: "Prague", Country: "CZ", Quantity: 2, UnitPrice: 1890,
		StartAt: time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC), SessionDate: "2026-12-19",
	}}
}

func captureBody(t *testing.T, got *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, got)
		w.WriteHeader(200)
	}))
}

func TestPurchaseWithProducts(t *testing.T) {
	for _, provider := range []string{"meta", "ga4"} {
		t.Run(provider, func(t *testing.T) {
			var got map[string]any
			srv := captureBody(t, &got)
			defer srv.Close()
			f, d := newFake(provider, true)
			f.order.Sessions = sampleSessions()
			f.order.Total = 3500 // ticket total after discount and fees
			f.order.addProduct(OrderProduct{ID: "v1", Title: "Poster", Quantity: 2, UnitPrice: 525, Total: 1050})
			f.order.addProduct(OrderProduct{ID: "v2", Title: "Bag", Quantity: 1, UnitPrice: 300, Total: 300})
			senders := Senders{Meta: MetaSender{BaseURL: srv.URL}, GA4: GA4Sender{BaseURL: srv.URL}}
			if _, err := RunOnce(context.Background(), f, senders, slog.Default(), time.Now()); err != nil || f.status != "sent" {
				t.Fatalf("status=%s err=%v", f.status, err)
			}
			if provider == "meta" {
				data := got["data"].([]any)
				ev := data[0].(map[string]any)
				cd := ev["custom_data"].(map[string]any)
				want := []any{
					map[string]any{"id": "sess-1", "quantity": 2.0, "item_price": 18.9},
					map[string]any{"id": "v1", "quantity": 2.0, "item_price": 5.25},
					map[string]any{"id": "v2", "quantity": 1.0, "item_price": 3.0},
				}
				if len(data) != 1 || ev["event_id"] != d.OrderID.String() || cd["value"] != 48.5 || cd["num_items"] != 5.0 || !reflect.DeepEqual(cd["contents"], want) {
					t.Fatalf("Meta purchase: %v", cd)
				}
				return
			}
			events := got["events"].([]any)
			p := events[0].(map[string]any)["params"].(map[string]any)
			items := p["items"].([]any)
			want := map[string]any{"item_id": "v1", "item_name": "Poster", "quantity": 2.0, "price": 5.25}
			if len(events) != 1 || p["transaction_id"] != f.order.Number || p["value"] != 48.5 || len(items) != 3 || !reflect.DeepEqual(items[1], want) || items[2].(map[string]any)["item_id"] != "v2" {
				t.Fatalf("GA4 purchase: %v", p)
			}
		})
	}
}

func TestMetaPurchase_CarriesEventSessionCityAndContents(t *testing.T) {
	var got map[string]any
	srv := captureBody(t, &got)
	defer srv.Close()
	f, _ := newFake("meta", true)
	f.order.Sessions = sampleSessions()
	if _, err := RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: srv.URL}}, slog.Default(), time.Now()); err != nil || f.status != "sent" {
		t.Fatalf("status=%s err=%v reason=%s", f.status, err, f.reason)
	}
	cd := got["data"].([]any)[0].(map[string]any)["custom_data"].(map[string]any)
	want := map[string]any{
		"currency": "ILS", "value": 18.9, "order_id": "1000000501",
		"content_ids": []any{"sess-1"}, "content_type": "product",
		"content_name": "Silver Hoof — Prague", "session_date": "2026-12-19",
		"contents":  []any{map[string]any{"id": "sess-1", "quantity": 2.0, "item_price": 18.9}},
		"num_items": 2.0, "event_id": "evt-1", "event_name": "Silver Hoof",
		"city": "Prague", "country": "CZ", "venue": "Palac Akropolis",
	}
	if !reflect.DeepEqual(cd, want) {
		t.Fatalf("custom_data:\n got %v\nwant %v", cd, want)
	}
}

func TestMetaPurchase_MissingDataIsOmitted(t *testing.T) {
	var got map[string]any
	srv := captureBody(t, &got)
	defer srv.Close()
	f, _ := newFake("meta", true)
	f.order.Sessions = []OrderSession{{SessionID: "sess-1", EventName: "Show", Quantity: 1, UnitPrice: 500}}
	if _, err := RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: srv.URL}}, slog.Default(), time.Now()); err != nil || f.status != "sent" {
		t.Fatalf("status=%s err=%v", f.status, err)
	}
	cd := got["data"].([]any)[0].(map[string]any)["custom_data"].(map[string]any)
	if cd["content_name"] != "Show" {
		t.Fatalf("content_name = %v", cd["content_name"])
	}
	for _, k := range []string{"city", "country", "venue", "event_id"} {
		if _, ok := cd[k]; ok {
			t.Fatalf("%s should be omitted: %v", k, cd)
		}
	}
}

func TestMetaPurchase_NoSessionsKeepsOldShape(t *testing.T) {
	var got map[string]any
	srv := captureBody(t, &got)
	defer srv.Close()
	f, _ := newFake("meta", true)
	if _, err := RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: srv.URL}}, slog.Default(), time.Now()); err != nil || f.status != "sent" {
		t.Fatalf("status=%s err=%v", f.status, err)
	}
	cd := got["data"].([]any)[0].(map[string]any)["custom_data"].(map[string]any)
	if len(cd) != 3 {
		t.Fatalf("custom_data = %v", cd)
	}
}

func TestMetaPurchase_SeveralSessions(t *testing.T) {
	var got map[string]any
	srv := captureBody(t, &got)
	defer srv.Close()
	f, _ := newFake("meta", true)
	s2 := sampleSessions()[0]
	s2.SessionID, s2.Quantity = "sess-2", 1
	f.order.Sessions = append(sampleSessions(), s2)
	if _, err := RunOnce(context.Background(), f, Senders{Meta: MetaSender{BaseURL: srv.URL}}, slog.Default(), time.Now()); err != nil {
		t.Fatal(err)
	}
	cd := got["data"].([]any)[0].(map[string]any)["custom_data"].(map[string]any)
	if !reflect.DeepEqual(cd["content_ids"], []any{"sess-1", "sess-2"}) || cd["num_items"].(float64) != 3 {
		t.Fatalf("custom_data: %v", cd)
	}
}

func TestGA4Purchase_Items(t *testing.T) {
	var got map[string]any
	srv := captureBody(t, &got)
	defer srv.Close()
	f, _ := newFake("ga4", true)
	f.order.Sessions = sampleSessions()
	if _, err := RunOnce(context.Background(), f, Senders{GA4: GA4Sender{BaseURL: srv.URL}}, slog.Default(), time.Now()); err != nil || f.status != "sent" {
		t.Fatalf("status=%s err=%v", f.status, err)
	}
	p := got["events"].([]any)[0].(map[string]any)["params"].(map[string]any)
	want := []any{map[string]any{
		"item_id": "sess-1", "item_name": "Silver Hoof — Prague",
		"item_category": "Prague", "quantity": 2.0, "price": 18.9,
	}}
	if !reflect.DeepEqual(p["items"], want) {
		t.Fatalf("items: got %v want %v", p["items"], want)
	}
	if p["session_date"] != "2026-12-19" {
		t.Fatalf("session_date = %v", p["session_date"])
	}
}

func TestSessionDate_VenueZone(t *testing.T) {
	late := time.Date(2026, 12, 19, 23, 30, 0, 0, time.UTC)
	cases := []struct{ tz, want string }{
		{"Asia/Jerusalem", "2026-12-20"}, // UTC+2: already the next day at the venue
		{"America/New_York", "2026-12-19"},
		{"", "2026-12-19"},          // unknown zone: UTC
		{"Not/AZone", "2026-12-19"}, // bad zone: UTC
	}
	for _, c := range cases {
		if got := SessionDate(late, c.tz); got != c.want {
			t.Errorf("SessionDate(%q) = %q, want %q", c.tz, got, c.want)
		}
	}
	if got := SessionDate(time.Time{}, "Asia/Jerusalem"); got != "" {
		t.Errorf("zero start: %q", got)
	}
}

func TestContentName_NoDate(t *testing.T) {
	it := PurchaseItem{EventName: "Show", City: "Haifa", StartAt: time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)}
	if got := it.contentName(); got != "Show — Haifa" {
		t.Fatalf("contentName = %q", got)
	}
	it.City = ""
	if got := it.contentName(); got != "Show" {
		t.Fatalf("contentName without city = %q", got)
	}
}
