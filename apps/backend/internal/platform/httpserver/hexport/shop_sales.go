package hexport

import (
	"bytes"
	"net/http"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orderexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// HandleShopSales downloads the same organization-scoped projection in either format.
func (h *Handler) HandleShopSales(w http.ResponseWriter, r *http.Request, db gen.DBTX, xlsx bool) {
	if db == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("dependency.database_unavailable", "export store not configured", r))
		return
	}
	orgID, ok := uuidParam(w, r, "org_id")
	if !ok {
		return
	}
	ctx := r.Context()
	params := r.URL.Query()
	filter := orderexport.ShopSalesFilter{
		FulfillmentStep: params.Get("fulfillment_step"),
		Limit:           h.maxRows + 1,
	}
	if filter.FulfillmentStep != "" && !shop.IsFulfillmentStep(filter.FulfillmentStep) {
		httputil.WriteJSON(w, http.StatusBadRequest,
			httputil.ErrorEnvelope("shop.invalid_fulfillment_step", "unknown fulfillment step", r))
		return
	}
	if raw := params.Get("event_id"); raw != "" {
		eventID, err := uuid.Parse(raw)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest,
				httputil.ErrorEnvelope("export.invalid_event_id", "event_id must be a UUID", r))
			return
		}
		if _, err := gen.New(db).GetEventSummaryHeader(ctx, eventID, orgID); err != nil {
			if isNoRows(err) {
				notFound(w, r, "event.not_found", "event not found")
			} else {
				h.internal(w, r, "shop sales event", err)
			}
			return
		}
		filter.EventID = &eventID
	}
	rows, err := orderexport.QueryShopSales(ctx, db, orgID, filter)
	if err != nil {
		h.internal(w, r, "shop sales query", err)
		return
	}
	if h.tooManyRows(w, r, int64(len(rows))) {
		return
	}

	var file bytes.Buffer
	locale := csvexport.LocaleFromRequest(r)
	name, contentType, write := "shop-sales.csv", "text/csv; charset=utf-8", orderexport.WriteShopSalesCSV
	if xlsx {
		name = "shop-sales.xlsx"
		contentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		write = orderexport.WriteShopSalesXLSX
	}
	if err := write(&file, locale, rows); err != nil {
		h.internal(w, r, "shop sales file", err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = file.WriteTo(w)
}
