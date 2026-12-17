package orderexport

import (
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
)

// ShopSalesFilter selects an organization's sales. An event restricts the
// report to orders assigned for pickup at one of its sessions.
type ShopSalesFilter struct {
	EventID         *uuid.UUID
	FulfillmentStep string
	Limit           int64 // Zero reads all matching rows.
}

// ShopSale is one paid shop order. Quantity is the original number of
// products. A partial refund is recorded as an amount on the order.
type ShopSale struct {
	Number          int64
	Origin          string
	FulfillmentStep string
	Quantity        int64
	Total           int64
	Refunded        int64
	Currency        string
}

// ShopSalesTotal is the shop sales breakdown for one currency.
type ShopSalesTotal struct {
	Currency string
	Quantity int64
	Gross    int64
	Net      int64
}

// The paid statuses determine which orders count as sales. Fulfillment
// filters use the separate shop_orders.fulfillment_step column.
const shopPaidStatuses = `('paid', 'shipped', 'partially_refunded')`

const shopSalesFrom = `
FROM shop_orders so
LEFT JOIN sessions s ON s.id = so.pickup_session_id
LEFT JOIN events e ON e.id = s.event_id AND e.org_id = so.org_id
CROSS JOIN LATERAL (
    SELECT COALESCE(SUM(i.qty), 0) AS quantity
    FROM shop_order_items i
    WHERE i.order_id = so.id
) items
WHERE so.org_id = $1
  AND ($2::uuid IS NULL OR e.id = $2)
  AND ($3::text = '' OR so.fulfillment_step = $3)
  AND so.status IN ` + shopPaidStatuses + `
`

// QueryShopSales reads the rows used by both shop export formats.
func QueryShopSales(ctx context.Context, db gen.DBTX, orgID uuid.UUID, filter ShopSalesFilter) ([]ShopSale, error) {
	const query = `
SELECT so.number, so.origin, COALESCE(so.fulfillment_step, ''),
       items.quantity, so.total, so.refunded_minor, so.currency
` + shopSalesFrom + `ORDER BY so.number, so.id LIMIT NULLIF($4::bigint, 0)`
	rows, err := db.Query(ctx, query, orgID, filter.EventID, filter.FulfillmentStep, filter.Limit)
	if err != nil {
		return nil, fmt.Errorf("query shop sales: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ShopSale])
}

// QueryEventShopSales totals the shop sales of an event without combining
// different currencies or adding those sales to the ticket totals.
func QueryEventShopSales(ctx context.Context, db gen.DBTX, orgID, eventID uuid.UUID) ([]ShopSalesTotal, error) {
	const query = `
SELECT so.currency, SUM(items.quantity)::bigint, SUM(so.total)::bigint,
       SUM(so.total - so.refunded_minor)::bigint
` + shopSalesFrom + `GROUP BY so.currency ORDER BY so.currency`
	rows, err := db.Query(ctx, query, orgID, eventID, "")
	if err != nil {
		return nil, fmt.Errorf("query event shop sales: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ShopSalesTotal])
}

var shopSalesColumns = []csvexport.Column{
	csvexport.ColOrderNumber, csvexport.ColFromEvent, csvexport.ColFulfillmentStep,
	csvexport.ColCount, csvexport.ColRevenue, csvexport.ColRefundedAmount, csvexport.ColNet, csvexport.ColCurrency,
}

func shopSaleCells(s ShopSale) []csvexport.Cell {
	return []csvexport.Cell{
		csvexport.Text(strconv.FormatInt(s.Number, 10)),
		csvexport.YesNo(s.Origin == "ticket_cart" || s.Origin == "ticket_topup"),
		csvexport.Text(s.FulfillmentStep), csvexport.Number(s.Quantity),
		csvexport.Money(s.Total), csvexport.Money(s.Refunded), csvexport.Money(s.Total - s.Refunded),
		csvexport.Text(s.Currency),
	}
}

// WriteShopSalesCSV writes the shop sales report with localized headers.
func WriteShopSalesCSV(w io.Writer, locale string, sales []ShopSale) error {
	out := csvexport.NewWriter(w)
	if err := out.WriteHeader(csvexport.Header(locale, shopSalesColumns...)); err != nil {
		return err
	}
	for _, sale := range sales {
		if err := out.WriteRow(shopSaleCells(sale)...); err != nil {
			return err
		}
	}
	return out.Flush()
}

// WriteShopSalesXLSX writes the same report as an Excel workbook.
func WriteShopSalesXLSX(w io.Writer, locale string, sales []ShopSale) error {
	sheet := xlsxexport.Sheet{
		Name:    csvexport.Label(locale, csvexport.ColProducts),
		Columns: make([]xlsxexport.Column, len(shopSalesColumns)),
		Rows:    make([][]csvexport.Cell, 0, len(sales)),
	}
	for i, col := range shopSalesColumns {
		sheet.Columns[i] = xlsxexport.Column{
			Header: csvexport.Label(locale, col),
			Text:   col == csvexport.ColOrderNumber,
		}
	}
	for _, sale := range sales {
		sheet.Rows = append(sheet.Rows, shopSaleCells(sale))
	}
	return xlsxexport.Write(w, sheet)
}
