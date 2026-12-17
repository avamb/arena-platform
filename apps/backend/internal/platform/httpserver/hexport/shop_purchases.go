package hexport

import (
	"bytes"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orderexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
)

const AuditShopPurchasesExport = "v1.shop.purchases_export.download"

// HandleShopPurchases writes an audited export for the authorized shop member.
func (h *Handler) HandleShopPurchases(w http.ResponseWriter, r *http.Request, db gen.DBTX, orgID uuid.UUID, xlsx bool) {
	query := r.URL.Query()
	fromDate, toDate := query.Get("from"), query.Get("to")
	from, fromErr := time.Parse(time.DateOnly, fromDate)
	to, toErr := time.Parse(time.DateOnly, toDate)
	if fromErr != nil || toErr != nil || to.Before(from) || !to.Before(from.AddDate(0, 0, 366)) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"shop.invalid_purchase_period", "Choose both dates (YYYY-MM-DD) in order, within 366 days.", r))
		return
	}
	if db == nil || h.audit == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The purchase export is unavailable. Try again later.", r))
		return
	}

	ctx := r.Context()
	settings, err := gen.New(db).GetShopSettings(ctx, orgID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.internal(w, r, "shop purchases timezone", err)
		return
	}
	// Organizations have no timezone setting. Old shops may have no explicit zone.
	zone := time.UTC
	if settings.Timezone != nil && *settings.Timezone != "Local" {
		if location, err := time.LoadLocation(*settings.Timezone); err == nil {
			zone = location
		}
	}
	start := purchaseDayStart(from, zone)
	until := purchaseDayStart(to.AddDate(0, 0, 1), zone)
	rows, err := orderexport.QueryShopPurchases(ctx, db, orgID, start, until, h.maxRows+1)
	if err != nil {
		h.internal(w, r, "shop purchases query", err)
		return
	}
	if int64(len(rows)) > h.maxRows {
		httputil.WriteJSON(w, http.StatusRequestEntityTooLarge, httputil.ErrorEnvelopeWithDetails(
			"shop.purchase_export_too_many_rows", "The file has too many rows. Choose a shorter period.", r,
			map[string]any{"max_rows": h.maxRows}))
		return
	}

	format, contentType := "csv", "text/csv; charset=utf-8"
	if xlsx {
		format, contentType = "xlsx", xlsxexport.ContentType
	}
	var file bytes.Buffer
	if err := orderexport.WriteShopPurchases(&file, csvexport.LocaleFromRequest(r), zone, rows, xlsx); err != nil {
		h.internal(w, r, "shop purchases file", err)
		return
	}
	actor, _ := auth.ActorFromContext(ctx)
	if err := h.audit.Write(ctx, audit.Event{
		OccurredAt:   time.Now().UTC(),
		ActorType:    "user",
		ActorID:      actor.ID,
		Action:       AuditShopPurchasesExport,
		ResourceType: "organization",
		ResourceID:   orgID.String(),
		RequestID:    logging.RequestID(ctx),
		TraceID:      logging.TraceID(ctx),
		IP:           httputil.ExtractClientIP(r),
		Metadata: map[string]any{
			"from": fromDate, "to": toDate,
			"format": format, "rows": len(rows),
		},
	}); err != nil {
		h.internal(w, r, "shop purchases audit", err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="shop-purchases.`+format+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = file.WriteTo(w)
}

// Resolve midnight and handle shifts that skip or repeat midnight itself.
func purchaseDayStart(day time.Time, zone *time.Location) time.Time {
	midnight := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, zone)
	start, end := midnight.ZoneBounds()
	y, m, d := midnight.Date()
	localDate := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	switch {
	case localDate.Before(day):
		return end
	case localDate.After(day) || midnight.Hour() != 0 || midnight.Minute() != 0 || midnight.Second() != 0:
		return start
	case !start.IsZero():
		_, offset := midnight.Zone()
		_, previousOffset := start.Add(-time.Nanosecond).Zone()
		earlier := midnight.Add(time.Duration(offset-previousOffset) * time.Second)
		if _, earlierOffset := earlier.Zone(); earlier.Before(start) && earlierOffset == previousOffset {
			return earlier
		}
	}
	return midnight
}
