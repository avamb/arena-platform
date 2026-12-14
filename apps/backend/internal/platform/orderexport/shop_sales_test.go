package orderexport_test

import (
	"bytes"
	"encoding/csv"
	"reflect"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orderexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport/xlsxtest"
)

func TestShopSalesReportCSVAndXLSX(t *testing.T) {
	sales := []orderexport.ShopSale{
		{Number: 1234567890123456, Origin: "ticket_cart", FulfillmentStep: "handed_over", Quantity: 2, Total: 1800, Refunded: 400, Currency: "EUR"},
		{Number: 2, Origin: "ticket_topup", FulfillmentStep: "waiting", Quantity: 1, Total: 800, Currency: "EUR"},
		{Number: 3, Origin: "shop", Quantity: 1, Total: 900, Currency: "EUR"},
	}
	var csvFile, workbook bytes.Buffer
	if err := orderexport.WriteShopSalesCSV(&csvFile, "ru", sales); err != nil {
		t.Fatal(err)
	}
	if err := orderexport.WriteShopSalesXLSX(&workbook, "ru", sales); err != nil {
		t.Fatal(err)
	}
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(csvFile.String(), "\uFEFF")))
	reader.Comma = csvexport.Separator
	reader.LazyQuotes = true // The long identifier uses Excel's ="…" cell format.
	csvRows, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if csvRows[1][0] != `="1234567890123456"` {
		t.Fatalf("CSV order number = %q", csvRows[1][0])
	}
	csvRows[1][0] = "1234567890123456"
	want := [][]string{
		{"Номер заказа", "С мероприятия", "Шаг выдачи", "Количество", "Выручка", "Возвращено", "Нетто", "Валюта"},
		{"1234567890123456", "yes", "handed_over", "2", "18.00", "4.00", "14.00", "EUR"},
		{"2", "yes", "waiting", "1", "8.00", "0.00", "8.00", "EUR"},
		{"3", "no", "", "1", "9.00", "0.00", "9.00", "EUR"},
	}
	parsed := xlsxtest.Open(t, workbook.Bytes())
	if !reflect.DeepEqual(csvRows, want) || !reflect.DeepEqual(parsed.Values(), want) {
		t.Fatalf("CSV rows = %v, XLSX rows = %v, want %v", csvRows, parsed.Values(), want)
	}
	cell, ok := parsed.CellAt("G2")
	if !ok || cell.Type != "" || cell.Value != "14.00" {
		t.Fatalf("XLSX net amount should be numeric: %+v", cell)
	}
}
