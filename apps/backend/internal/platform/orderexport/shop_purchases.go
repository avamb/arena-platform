package orderexport

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
)

// ShopPurchase is one item with the order and product details saved at purchase.
type ShopPurchase struct {
	OrderID    uuid.UUID
	PaidAt     time.Time
	Number     int64
	BuyerName  string
	BuyerEmail string
	BuyerPhone string
	Product    string
	Variant    string
	Quantity   int32
	Total      int64
	Currency   string
	Status     string
	Refunded   int64
}

// QueryShopPurchases reads up to limit items, in order, over [from, until).
func QueryShopPurchases(ctx context.Context, db gen.DBTX, orgID uuid.UUID, from, until time.Time, limit int64) ([]ShopPurchase, error) {
	const query = `
SELECT so.id, so.paid_at, so.number, so.buyer_name, so.buyer_email, so.buyer_phone,
       i.product_title, i.variant_title, i.qty, i.total_minor, so.currency, so.status, so.refunded_minor
FROM shop_orders so
JOIN shop_order_items i ON i.order_id = so.id
WHERE so.org_id = $1 AND so.paid_at >= $2 AND so.paid_at < $3
  AND so.status IN ` + shopPaidStatuses + `
ORDER BY so.paid_at, so.number, so.id, i.ordinal, i.id
LIMIT $4`
	rows, err := db.Query(ctx, query, orgID, from, until, limit)
	if err != nil {
		return nil, fmt.Errorf("query shop purchases: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ShopPurchase])
}

var shopPurchaseColumns = []csvexport.Column{
	csvexport.ColPaidAt, csvexport.ColOrderNumber, csvexport.ColBuyer, csvexport.ColEmail,
	csvexport.ColPhone, csvexport.ColProduct, csvexport.ColVariant, csvexport.ColCount,
	csvexport.ColLineTotal, csvexport.ColCurrency, csvexport.ColOrderStatus, csvexport.ColRefundedAmount,
}

func shopPurchaseCells(row ShopPurchase, zone *time.Location, firstInOrder bool) []csvexport.Cell {
	refunded := csvexport.Text("")
	if firstInOrder {
		refunded = csvexport.Money(row.Refunded)
	}
	return []csvexport.Cell{
		csvexport.DateTime(row.PaidAt, zone), csvexport.Text(strconv.FormatInt(row.Number, 10)),
		csvexport.Text(row.BuyerName), csvexport.Text(row.BuyerEmail), csvexport.Text(row.BuyerPhone),
		csvexport.Text(row.Product), csvexport.Text(row.Variant), csvexport.Number(int64(row.Quantity)),
		csvexport.Money(row.Total), csvexport.Text(row.Currency), csvexport.Text(row.Status), refunded,
	}
}

// WriteShopPurchases writes the same projection in either spreadsheet format.
func WriteShopPurchases(w io.Writer, locale string, zone *time.Location, rows []ShopPurchase, xlsx bool) error {
	headers := csvexport.Header(locale, shopPurchaseColumns...)
	if xlsx {
		sheet := xlsxexport.Sheet{
			Name:    csvexport.Label(locale, csvexport.ColProducts),
			Columns: make([]xlsxexport.Column, len(headers)),
			Rows:    make([][]csvexport.Cell, 0, len(rows)),
		}
		for i, col := range shopPurchaseColumns {
			sheet.Columns[i] = xlsxexport.Column{
				Header: headers[i],
				Text:   col == csvexport.ColOrderNumber || col == csvexport.ColPhone,
			}
		}
		for i, row := range rows {
			sheet.Rows = append(sheet.Rows, shopPurchaseCells(row, zone, i == 0 || row.OrderID != rows[i-1].OrderID))
		}
		return xlsxexport.Write(w, sheet)
	}
	out := csvexport.NewWriter(w)
	if err := out.WriteHeader(headers); err != nil {
		return err
	}
	for i, row := range rows {
		if err := out.WriteRow(shopPurchaseCells(row, zone, i == 0 || row.OrderID != rows[i-1].OrderID)...); err != nil {
			return err
		}
	}
	return out.Flush()
}
