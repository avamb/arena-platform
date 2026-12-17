//go:build integration

package httpserver

import (
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport/xlsxtest"
)

func TestShopPurchasesExport(t *testing.T) {
	f := newShopFixture(t)
	f.exec(`INSERT INTO shop_settings (org_id, currency, timezone) VALUES ($1, 'EUR', 'Europe/Madrid')`, f.orgA)
	t.Cleanup(func() {
		f.exec(`DELETE FROM audit_events WHERE resource_id = $1 AND action = $2`, f.orgA.String(), hexport.AuditShopPurchasesExport)
	})
	addOrder := func(org uuid.UUID, paidAt, status, product string, refunded int) uuid.UUID {
		id := uuid.New()
		f.exec(`INSERT INTO shop_orders (id, org_id, order_token, paid_at, created_at, status, currency, subtotal, total,
			refunded_minor, buyer_name, buyer_email, buyer_phone, delivery_kind)
			VALUES ($1, $2, repeat(replace($1::uuid::text, '-', ''), 2), $3::text::timestamptz,
			'2026-03-01T10:00:00Z', $4, 'EUR', 1000, 1000, $5, '=1+2', 'buyer@example.test', '5550100', 'none')`,
			id, org, paidAt, status, refunded)
		f.exec(`INSERT INTO shop_order_items (order_id, product_title, variant_title, qty, unit_price_minor, total_minor, ordinal)
			VALUES ($1, $2, 'Variant', 1, 500, 500, 1)`, id, product)
		return id
	}
	// Madrid's spring clock change makes this local day 23 hours long.
	addOrder(f.orgA, "2026-03-28T22:59:59Z", "paid", "Before the period", 0)
	first := addOrder(f.orgA, "2026-03-28T23:00:00Z", "partially_refunded", "First item", 250)
	f.exec(`INSERT INTO shop_order_items (order_id, product_title, qty, unit_price_minor, total_minor, ordinal)
		VALUES ($1, 'Second item', 1, 500, 500, 2)`, first)
	addOrder(f.orgA, "2026-03-29T21:59:59Z", "shipped", "Last item", 0)
	addOrder(f.orgA, "2026-03-29T22:00:00Z", "paid", "After the period", 0)
	addOrder(f.orgA, "2026-03-29T12:00:00Z", "pending_payment", "Unpaid item", 0)
	addOrder(f.orgB, "2026-03-29T12:00:00Z", "paid", "Foreign item", 0)

	get := func(org uuid.UUID, token, suffix string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, f.orgPath(org, suffix), nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		f.srv.Router().ServeHTTP(response, request)
		return response
	}
	const period = "?from=2026-03-29&to=2026-03-29&locale=en"
	response := get(f.orgA, f.ownerA, "/purchases.csv"+period)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("CSV status = %d, headers = %v, body = %s", response.Code, response.Header(), response.Body)
	}
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(response.Body.String(), "\uFEFF")))
	reader.Comma = csvexport.Separator
	reader.LazyQuotes = true // The order number is emitted as an Excel text literal.
	rows, err := reader.ReadAll()
	if err != nil || len(rows) != 4 {
		t.Fatalf("CSV rows = %v, error = %v", rows, err)
	}
	for i, product := range []string{"First item", "Second item", "Last item"} {
		if row := rows[i+1]; len(row) != 12 || row[5] != product || row[2] != "'=1+2" || row[3] != "buyer@example.test" || row[4] != "5550100" {
			t.Fatalf("CSV row %d = %v", i+1, row)
		}
	}
	if rows[1][0] != "2026-03-29 00:00" || rows[3][0] != "2026-03-29 23:59" {
		t.Fatalf("local payment times = %q and %q", rows[1][0], rows[3][0])
	}
	if rows[1][11] != "2.50" || rows[2][11] != "" || rows[3][11] != "0.00" {
		t.Fatalf("order refunds in CSV = %q, %q, %q", rows[1][11], rows[2][11], rows[3][11])
	}
	xlsx := get(f.orgA, f.ownerA, "/purchases.xlsx"+period)
	if xlsx.Code != http.StatusOK || xlsx.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("XLSX status = %d, headers = %v", xlsx.Code, xlsx.Header())
	}
	sheet := xlsxtest.Open(t, xlsx.Body.Bytes())
	if len(sheet.Sheet.Data.Rows) != 4 {
		t.Fatalf("XLSX row count = %d", len(sheet.Sheet.Data.Rows))
	}
	name := sheet.Sheet.Data.Rows[1].Cells[2]
	if name.T != "inlineStr" || name.Is == nil || name.Is.T != "=1+2" {
		t.Fatalf("XLSX buyer name is not literal text: %+v", name)
	}
	if strings.Contains(string(sheet.Parts["xl/worksheets/sheet1.xml"]), "<f>") {
		t.Fatal("XLSX contains a formula")
	}

	for _, invalid := range []string{"", "?from=2026-03-29", "?from=2026-03-30&to=2026-03-29", "?from=2025-03-28&to=2026-03-29"} {
		if got := get(f.orgA, f.ownerA, "/purchases.csv"+invalid); got.Code != http.StatusBadRequest {
			t.Errorf("invalid period %q = %d, want 400", invalid, got.Code)
		}
	}
	if got := get(f.orgB, f.ownerA, "/purchases.csv"+period); got.Code != http.StatusNotFound {
		t.Errorf("foreign organization = %d, want 404", got.Code)
	}
	if got := get(f.orgB, f.keyB, "/purchases.xlsx"+period); got.Code != http.StatusForbidden {
		t.Errorf("organization API key = %d, want 403", got.Code)
	}
	f.srv.exportMaxRows = 2
	if got := get(f.orgA, f.ownerA, "/purchases.csv"+period); got.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("row limit = %d, want 413", got.Code)
	}

	audits, err := f.pool.Query(t.Context(), `SELECT actor_id::text, metadata
		FROM audit_events WHERE resource_id = $1 AND action = $2 ORDER BY metadata->>'format'`,
		f.orgA.String(), hexport.AuditShopPurchasesExport)
	if err != nil {
		t.Fatal(err)
	}
	defer audits.Close()
	for _, format := range []string{"csv", "xlsx"} {
		var actorID string
		var metadata map[string]any
		want := map[string]any{"from": "2026-03-29", "to": "2026-03-29", "format": format, "rows": float64(3)}
		if !audits.Next() || audits.Scan(&actorID, &metadata) != nil || actorID != f.users[0].String() || !reflect.DeepEqual(metadata, want) {
			t.Fatalf("audit %s: actor = %s, metadata = %v, error = %v", format, actorID, metadata, audits.Err())
		}
	}
	if audits.Next() || audits.Err() != nil {
		t.Fatalf("unexpected audit row or error: %v", audits.Err())
	}
}
