//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/handoverlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport/xlsxtest"
)

func TestSessionHandovers(t *testing.T) {
	f := newEC07Fixture(t)
	ctx := context.Background()
	db := f.q.DB()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	tier, order := uuid.New(), uuid.New()
	exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, is_addon, admits)
	      VALUES ($1, $2, 'Ticket product', 'fixed', 1000, 'EUR', true, false)`, tier, f.sessID)
	t.Cleanup(func() {
		exec(`DELETE FROM audit_events WHERE resource_id = $1 AND action = 'goods_handover.removed'`, f.ticket2.String())
		exec(`DELETE FROM goods_handovers WHERE ticket_id = $1`, f.ticket2)
		exec(`DELETE FROM outbox_events WHERE aggregate_id = $1`, order.String())
		exec(`DELETE FROM shop_orders WHERE id = $1`, order)
		exec(`UPDATE tickets SET tier_id = (SELECT tier_id FROM tickets WHERE id = $1) WHERE id = $2`, f.ticket1, f.ticket2)
		exec(`DELETE FROM ticket_tiers WHERE id = $1`, tier)
	})
	exec(`UPDATE tickets SET tier_id = $1 WHERE id = $2`, tier, f.ticket2)
	exec(`UPDATE orders SET metadata = '{"phone_hidden":true}' WHERE id = (SELECT order_id FROM tickets WHERE id = $1)`, f.ticket2)
	exec(`INSERT INTO shop_orders (id, org_id, order_token, status, delivery_kind, currency, subtotal, total,
	                              buyer_name, buyer_email, buyer_phone, fulfillment_step, origin, ticket_order_id, pickup_session_id)
	      SELECT $1, $2, md5($3) || md5($3), 'paid', 'pickup', 'EUR', 1000, 1000, 'Test Buyer',
	             'pickup@example.test', '+15550000000', 'waiting', 'ticket_topup', order_id, $4
	      FROM tickets WHERE id = $5`, order, f.orgID, order.String(), f.sessID, f.ticket2)
	exec(`INSERT INTO shop_order_items (order_id, product_title, qty, unit_price_minor, total_minor, ordinal)
	      VALUES ($1, 'Shop product', 2, 500, 1000, 1)`, order)

	worker := f.member(t, "handover")
	base := fmt.Sprintf("/v1/organizations/%s/events/%s/sessions/%s/handovers", f.orgID, f.eventID, f.sessID)
	call := func(method, path, token, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(audit.HeaderClientChannel, string(audit.ChannelTelegramBot))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.srv.Router().ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, rec.Code, status, rec.Body.String())
		}
		return rec
	}
	read := func(rec *httptest.ResponseRecorder) []handoverlist.Entry {
		t.Helper()
		var body struct {
			Items []handoverlist.Entry `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Items
	}
	entries := read(call(http.MethodGet, base, worker, "", http.StatusOK))
	if len(entries) != 2 {
		t.Fatalf("pickup list: %+v", entries)
	}
	var orderNumber *int64
	for _, entry := range entries {
		if entry.BuyerPhone != nil || entry.HandedOver {
			t.Fatalf("initial pickup row: %+v", entry)
		}
		if entry.TargetID == order {
			orderNumber = entry.OrderNumber
		}
	}
	if orderNumber == nil {
		t.Fatal("shop order number is missing")
	}
	export := func(path string) xlsxtest.Parsed {
		t.Helper()
		rec := call(http.MethodGet, path, worker, "", http.StatusOK)
		if rec.Header().Get("Content-Type") != xlsxexport.ContentType ||
			rec.Header().Get("Cache-Control") != "no-store" ||
			rec.Header().Get("Content-Disposition") != `attachment; filename="handovers.xlsx"` {
			t.Fatalf("export headers: %v", rec.Header())
		}
		return xlsxtest.Open(t, rec.Body.Bytes())
	}
	exportPath := base + "/export.xlsx"
	all := export(exportPath)
	if len(all.Values()) != 3 {
		t.Fatalf("export must include both sources: %v", all.Values())
	}
	for _, ref := range []string{"C2", "C3"} {
		if phone, exists := all.CellAt(ref); exists {
			t.Fatalf("hidden phone in %s: %+v", ref, phone)
		}
	}
	for _, query := range []string{"TEST buyer", "pickup@example.test", fmt.Sprint(*orderNumber)} {
		results := read(call(http.MethodPost, base+"/search", worker, fmt.Sprintf(`{"query":%q}`, query), http.StatusOK))
		if len(results) != 1 || results[0].TargetID != order || results[0].Quantity != 2 {
			t.Fatalf("search result: %+v", results)
		}
		book := export(exportPath + "?query=" + url.QueryEscape(query))
		if rows := book.Values(); len(rows) != 2 || rows[1][4] != results[0].ProductName || rows[1][5] != "2" {
			t.Fatalf("export search result: %v", rows)
		}
	}
	call(http.MethodGet, exportPath+"?query="+strings.Repeat("a", handoverlist.MaxSearch+1), worker, "", http.StatusBadRequest)
	call(http.MethodGet, base, f.member(t, "agent"), "", http.StatusForbidden)
	call(http.MethodGet, exportPath, f.member(t, "agent"), "", http.StatusForbidden)
	call(http.MethodPut, base+"/goods_ticket/"+f.ticket1.String(), worker, "", http.StatusNotFound)
	wrongEvent := strings.Replace(base, f.eventID.String(), uuid.NewString(), 1)
	call(http.MethodGet, wrongEvent, worker, "", http.StatusNotFound)
	call(http.MethodGet, wrongEvent+"/export.xlsx", worker, "", http.StatusNotFound)
	call(http.MethodPost, wrongEvent+"/search", worker, `{"query":"pickup"}`, http.StatusNotFound)
	call(http.MethodPut, wrongEvent+"/shop_order/"+order.String(), worker, "", http.StatusNotFound)
	call(http.MethodPost, wrongEvent+"/goods_ticket/"+f.ticket2.String()+"/unmark", worker, `{"reason":"Wrong pickup"}`, http.StatusNotFound)
	other := newEC07FixtureOn(t, f.srv, f.secret)
	call(http.MethodGet, base, other.member(t, "handover"), "", http.StatusForbidden)
	call(http.MethodGet, exportPath, other.member(t, "handover"), "", http.StatusForbidden)
	call(http.MethodPut, base+"/goods_ticket/"+other.ticket2.String(), worker, "", http.StatusNotFound)

	for _, target := range []string{"/goods_ticket/" + f.ticket2.String(), "/shop_order/" + order.String()} {
		path := base + target
		checkChange := func(method, path, body string, want bool) {
			t.Helper()
			rec := call(method, path, worker, body, http.StatusOK)
			var result struct {
				Changed bool `json:"changed"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.Changed != want {
				t.Fatalf("changed: %s, want %t", rec.Body.String(), want)
			}
		}
		checkChange(http.MethodPut, path, "", true)
		checkChange(http.MethodPut, path, "", false)
		call(http.MethodPost, path+"/unmark", worker, `{"reason":" "}`, http.StatusBadRequest)
	}
	for _, entry := range read(call(http.MethodGet, base, worker, "", http.StatusOK)) {
		if !entry.HandedOver || entry.HandedAt == nil || entry.HandedBy == nil {
			t.Fatalf("marked row: %+v", entry)
		}
	}
	for _, target := range []string{"/goods_ticket/" + f.ticket2.String(), "/shop_order/" + order.String()} {
		call(http.MethodPost, base+target+"/unmark", worker, `{"reason":"Wrong pickup"}`, http.StatusOK)
		call(http.MethodPost, base+target+"/unmark", worker, `{"reason":"Wrong pickup"}`, http.StatusOK)
	}
	var ticketUndo, orderUndo int
	err := db.QueryRow(ctx, `SELECT
	    (SELECT count(*) FROM audit_events WHERE resource_id = $1 AND action = 'goods_handover.removed' AND metadata->>'reason' = 'Wrong pickup'),
	    (SELECT count(*) FROM shop_order_events WHERE order_id = $2 AND step = 'waiting' AND from_step = 'handed_over' AND reason = 'Wrong pickup')`,
		f.ticket2.String(), order).Scan(&ticketUndo, &orderUndo)
	if err != nil || ticketUndo != 1 || orderUndo != 1 {
		t.Fatalf("undo journal: ticket=%d order=%d err=%v", ticketUndo, orderUndo, err)
	}
	exec(`UPDATE shop_orders SET status = 'refunded' WHERE id = $1`, order)
	exec(`UPDATE tickets SET status = 'cancelled' WHERE id = $1`, f.ticket2)
	if items := read(call(http.MethodGet, base, worker, "", http.StatusOK)); len(items) != 0 {
		t.Fatalf("closed pickups: %+v", items)
	}
	empty := export(exportPath)
	if rows := empty.Values(); len(rows) != 1 || len(rows[0]) != 9 {
		t.Fatalf("empty pickup export: %v", rows)
	}
}
