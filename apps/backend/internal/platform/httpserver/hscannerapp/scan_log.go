package hscannerapp

// scan_log.go — the scan log of a date as a CSV for the organizer's device,
// so the app can share it (spec 69 MA-1B, package scanlog). The route sits
// behind the device-token middleware, scan.read and RequireActiveDevice; a
// device of a pass is 403 scanner_app.organizer_only, a date the device does
// not see 404 scanner_app.session_not_found. The holder's name is in the file
// until the names cutoff (two hours after the end of the date), the same
// cutoff as the offline copy; e-mail and phone never.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanlog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// HandleScanLog serves GET /v1/scanner-app/sessions/{session_id}/scan-log.csv.
func (h *Handler) HandleScanLog(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		writeNoDB(w, r)
		return
	}
	d, ok := scannerapp.DeviceFromContext(r.Context())
	if !ok {
		writeUnauthorized(w, r)
		return
	}
	if d.Kind != scannerapp.KindOrganizer {
		writeErr(w, r, http.StatusForbidden, "scanner_app.organizer_only", "only a device of the organizer can read the scan log")
		return
	}
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "session_id")))
	if err != nil {
		writeSessionNotFound(w, r)
		return
	}
	now := h.now().UTC()
	sess, err := scannerapp.GetSession(r.Context(), h.DB, d, id, now)
	if err != nil {
		if errors.Is(err, scannerapp.ErrSessionNotFound) {
			writeSessionNotFound(w, r)
			return
		}
		h.sessionsFailed(w, r, err)
		return
	}
	loc := scanlog.Location(sess.VenueTimezone)
	file, err := scanlog.Build(r.Context(), gen.New(h.DB), scanlog.Options{
		OrgID: d.OrgID, SessionID: id, Locale: csvexport.LocaleFromRequest(r), Loc: loc,
		WithNames: scanlog.NamesAllowed(true, sess.EndAt, now),
	})
	if errors.Is(err, scanlog.ErrTooManyRows) {
		writeErr(w, r, http.StatusRequestEntityTooLarge, "export.too_many_rows", "the scan log of this date is too long to export")
		return
	}
	if err != nil {
		h.sessionsFailed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", scanlog.ContentType)
	w.Header().Set("X-Row-Count", strconv.Itoa(file.Rows))
	w.Header().Set("Content-Disposition", `attachment; filename="`+scanlog.FileName(sess.Title, sess.StartAt, loc)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(file.Body)
}
