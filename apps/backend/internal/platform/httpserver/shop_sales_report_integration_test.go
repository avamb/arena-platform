//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hreports"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orderexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/reporting"
)

func TestShopSalesReportProjectsEventOrders(t *testing.T) {
	ctx := t.Context()
	pool := integrationPool(t)
	f := newHostedOrgFixture(t, ctx, pool, "shop-sales-report")
	t.Cleanup(f.cleanup)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	secondSession, reservation, checkout, ticketOrder := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, admission_mode, currency, currency_source)
		SELECT $1, event_id, venue_id, start_at + interval '1 day', end_at + interval '1 day',
			capacity_total, status, admission_mode, currency, currency_source FROM sessions WHERE id = $2`, secondSession, f.sessionID)
	exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, expires_at)
		VALUES ($1, $2, $3, $4, 1, now() + interval '30 minutes')`, reservation, f.orgID, f.channelID, f.sessionID)
	exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state, subtotal, total, currency, completed_at)
		VALUES ($1, $2, $3, $4, 'completed', 2500, 2500, 'EUR', now())`, checkout, f.orgID, f.channelID, reservation)
	exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id,
			reservation_id, source, status, currency, subtotal, discount, charge, total)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'checkout_api', 'paid', 'EUR', 2500, 0, 0, 2500)`,
		ticketOrder, f.orgID, f.channelID, f.eventID, f.sessionID, checkout, reservation)
	exec(`INSERT INTO tickets (checkout_session_id, session_id, order_id) VALUES ($1, $2, $3)`,
		checkout, f.sessionID, ticketOrder)

	addSale := func(origin, status, step string, session, cart, order *uuid.UUID, qty, refunded int) {
		t.Helper()
		id := uuid.New()
		exec(`INSERT INTO shop_orders (id, org_id, order_token, status, currency, subtotal, total,
			refunded_minor, delivery_kind, origin, fulfillment_step, pickup_session_id, checkout_session_id, ticket_order_id)
		VALUES ($1, $2, repeat(replace($1::uuid::text, '-', ''), 2), $3, 'EUR', $4, $4, $5,
			'pickup', $6, $7, $8, $9, $10)`, id, f.orgID, status, qty*700, refunded, origin, step, session, cart, order)
		exec(`INSERT INTO shop_order_items (order_id, product_title, qty, unit_price_minor, total_minor, ordinal)
			VALUES ($1, 'Product', $2, 700, $3, 1)`, id, qty, qty*700)
	}
	addSale("ticket_cart", "shipped", "handed_over", &f.sessionID, &checkout, nil, 2, 0)
	addSale("ticket_topup", "partially_refunded", "handed_over", &secondSession, nil, &ticketOrder, 3, 400)
	addSale("ticket_topup", "refunded", "handed_over", &secondSession, nil, &ticketOrder, 1, 700)
	addSale("shop", "paid", "waiting", nil, nil, nil, 1, 0)

	totals, err := orderexport.QueryEventShopSales(ctx, tx, f.orgID, f.eventID)
	want := []orderexport.ShopSalesTotal{{Currency: "EUR", Quantity: 5, Gross: 3500, Net: 3100}}
	if err != nil || !reflect.DeepEqual(totals, want) {
		t.Fatalf("event sales = %+v, want %+v, error = %v", totals, want, err)
	}
	rows, err := orderexport.QueryShopSales(ctx, tx, f.orgID, orderexport.ShopSalesFilter{})
	if err != nil || len(rows) != 3 {
		t.Fatalf("shop sales = %+v, error = %v", rows, err)
	}
	handed, err := orderexport.QueryShopSales(ctx, tx, f.orgID, orderexport.ShopSalesFilter{FulfillmentStep: "handed_over"})
	if err != nil || len(handed) != 2 || handed[0].Origin != "ticket_cart" || handed[1].Origin != "ticket_topup" {
		t.Fatalf("handed over = %+v, error = %v", handed, err)
	}
	foreign, err := orderexport.QueryEventShopSales(ctx, tx, uuid.New(), f.eventID)
	if err != nil || len(foreign) != 0 {
		t.Fatalf("foreign sales = %+v, error = %v", foreign, err)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM worker_jobs WHERE payload->>'report_id' IN (SELECT id::text FROM event_reports WHERE org_id = $1)`,
			`DELETE FROM event_reports WHERE org_id = $1`,
			`DELETE FROM shop_orders WHERE org_id = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, f.orgID); err != nil {
				t.Error(err)
			}
		}
	})

	queries := gen.New(pool)
	router := chi.NewRouter()
	router.Post("/events/{event_id}/report", hreports.New(queries, pool, slog.Default()).HandleTriggerEventReport)
	exports := hexport.New(queries, nil)
	router.Get("/organizations/{org_id}/sales.csv", func(w http.ResponseWriter, r *http.Request) {
		exports.HandleShopSales(w, r, pool, false)
	})
	router.Get("/organizations/{org_id}/sales.xlsx", func(w http.ResponseWriter, r *http.Request) {
		exports.HandleShopSales(w, r, pool, true)
	})
	request := httptest.NewRequest(http.MethodPost, "/events/"+f.eventID.String()+"/report", nil)
	request = request.WithContext(auth.WithSuperadminOrgAccess(request.Context()))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var accepted struct {
		ReportID uuid.UUID `json:"report_id"`
	}
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &accepted) != nil || accepted.ReportID == uuid.Nil {
		t.Fatalf("trigger report: %d %s", response.Code, response.Body)
	}
	var job []byte
	err = pool.QueryRow(ctx, `SELECT payload FROM worker_jobs WHERE job_type = $1 AND payload->>'report_id' = $2`,
		reporting.JobType, accepted.ReportID.String()).Scan(&job)
	if err != nil {
		t.Fatal(err)
	}
	generate := reporting.NewHandler(reporting.HandlerOptions{ReportQueries: queries, Pool: pool})
	for range 2 {
		if err := generate(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	report, err := queries.GetEventReportByID(ctx, accepted.ReportID)
	if err != nil || report.State != "ready" {
		t.Fatalf("report state = %s, error = %v", report.State, err)
	}
	lines, err := queries.ListEventReportLinesByReport(ctx, accepted.ReportID)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range lines {
		switch line.Category {
		case "sales":
			if line.Quantity != 1 || line.GrossAmount != 2500 || line.NetAmount != 2500 {
				t.Errorf("ticket sales line = %+v", line)
			}
		case reporting.CategoryShopSales:
			if line.Quantity != 5 || line.GrossAmount != 3500 || line.NetAmount != 3100 || line.Currency != "EUR" {
				t.Errorf("shop sales line = %+v", line)
			}
		}
	}
	if len(lines) != 8 {
		t.Fatalf("report lines = %+v, want 8 categories", lines)
	}

	exportPath := "/organizations/" + f.orgID.String() + "/sales."
	filters := "?event_id=" + f.eventID.String() + "&fulfillment_step=handed_over"
	csv := httptest.NewRecorder()
	router.ServeHTTP(csv, httptest.NewRequest(http.MethodGet, exportPath+"csv"+filters, nil))
	if csv.Code != http.StatusOK || strings.Count(csv.Body.String(), "handed_over") != 2 {
		t.Fatalf("download CSV: %d %s", csv.Code, csv.Body)
	}
	xlsx := httptest.NewRecorder()
	router.ServeHTTP(xlsx, httptest.NewRequest(http.MethodGet, exportPath+"xlsx"+filters, nil))
	if xlsx.Code != http.StatusOK || !strings.HasPrefix(xlsx.Body.String(), "PK") {
		t.Fatalf("download Excel: %d, %d bytes", xlsx.Code, xlsx.Body.Len())
	}
}
