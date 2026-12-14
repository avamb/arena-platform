package xlsxexport

import (
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/handoverlist"
)

// HandoverSheet accumulates the products for pickup in one session.
type HandoverSheet struct {
	Sheet
}

// NewHandoverSheet starts an export with the pickup column headers.
func NewHandoverSheet() *HandoverSheet {
	return &HandoverSheet{Sheet: Sheet{
		Name: "Выдача товаров",
		Columns: []Column{
			{Header: "Покупатель"},
			{Header: "Почта"},
			{Header: "Телефон", Text: true},
			{Header: "Заказ", Text: true},
			{Header: "Товар"},
			{Header: "Количество"},
			{Header: "Выдано"},
			{Header: "Кто выдал"},
			{Header: "Когда выдал"},
		},
	}}
}

// Append adds one page of pickup entries to the sheet.
func (s *HandoverSheet) Append(entries []handoverlist.Entry) error {
	if len(entries) > MaxRows-1-len(s.Rows) {
		return ErrTooManyRows
	}
	for _, entry := range entries {
		var order, handedBy, handedAt csvexport.Cell
		if entry.OrderNumber != nil {
			order = csvexport.Number(*entry.OrderNumber)
		}
		product := entry.ProductName
		if entry.VariantName != "" {
			product += " (" + entry.VariantName + ")"
		}
		handedOver := "Нет"
		if entry.HandedOver {
			handedOver = "Да"
			handedBy = csvexport.TextPtr(entry.HandedByName)
			if handedBy.Value() == "" && entry.HandedBy != nil {
				handedBy = csvexport.Text(entry.HandedBy.String())
			}
			if entry.HandedAt != nil {
				handedAt = csvexport.Text(entry.HandedAt.UTC().Format(time.RFC3339))
			}
		}
		s.Rows = append(s.Rows, []csvexport.Cell{
			csvexport.Text(entry.BuyerName),
			csvexport.Text(entry.BuyerEmail),
			csvexport.TextPtr(entry.BuyerPhone),
			order,
			csvexport.Text(product),
			csvexport.Number(int64(entry.Quantity)),
			csvexport.Text(handedOver),
			handedBy,
			handedAt,
		})
	}
	return nil
}
