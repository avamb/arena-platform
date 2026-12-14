package xlsxexport_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/handoverlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport/xlsxtest"
)

func TestHandoverExport(t *testing.T) {
	sheet := xlsxexport.NewHandoverSheet()
	open := func() xlsxtest.Parsed {
		t.Helper()
		body, err := xlsxexport.Build(sheet.Sheet)
		if err != nil {
			t.Fatal(err)
		}
		return xlsxtest.Open(t, body)
	}
	want := [][]string{{
		"Покупатель", "Почта", "Телефон", "Заказ", "Товар", "Количество", "Выдано", "Кто выдал", "Когда выдал",
	}}
	empty := open()
	if empty.SheetName != "Выдача товаров" || !reflect.DeepEqual(empty.Values(), want) {
		t.Fatalf("empty workbook: %q, %v", empty.SheetName, empty.Values())
	}

	number := int64(9007199254740993)
	phone := "+0123456789"
	worker := "Оператор"
	at := time.Date(2026, 12, 14, 14, 15, 16, 0, time.FixedZone("CET", 3600))
	for _, entry := range []handoverlist.Entry{
		{
			Source: handoverlist.ShopOrder, BuyerName: "=Имя", BuyerEmail: "buyer@example.test",
			BuyerPhone: &phone, OrderNumber: &number, ProductName: "Товар", VariantName: "Синий",
			Quantity: 2, HandedOver: true, HandedByName: &worker, HandedAt: &at,
		},
		{Source: handoverlist.GoodsTicket, ProductName: "Другой товар", Quantity: 1},
	} {
		if err := sheet.Append([]handoverlist.Entry{entry}); err != nil {
			t.Fatal(err)
		}
	}
	want = append(want,
		[]string{"=Имя", "buyer@example.test", phone, "9007199254740993", "Товар (Синий)", "2", "Да", worker, "2026-12-14T13:15:16Z"},
		[]string{"", "", "", "", "Другой товар", "1", "Нет"},
	)
	book := open()
	if got := book.Values(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows: got %v, want %v", got, want)
	}
	for _, ref := range []string{"C2", "D2"} {
		cell, ok := book.CellAt(ref)
		if !ok || cell.Type != "inlineStr" || !book.TextFormat(cell.Style) {
			t.Errorf("%s must be stored as text: %+v", ref, cell)
		}
	}
	if cell, _ := book.CellAt("A2"); cell.Type != "inlineStr" {
		t.Errorf("buyer name must be an inline string: %+v", cell)
	}
	if cell, ok := book.CellAt("F2"); !ok || cell.Type != "" {
		t.Errorf("quantity must be a number: %+v", cell)
	}
}
