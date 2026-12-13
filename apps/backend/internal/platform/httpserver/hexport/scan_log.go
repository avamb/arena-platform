package hexport

// scan_log.go — the scan log of a date for the organizer's web and bot
// (spec 69 MA-1B, package scanlog):
//
//	GET /v1/organizations/{org_id}/sessions/{session_id}/scan-log.csv (scan_event.read + session.read)
//
// The holder's name is a column only for a person (a member), never for an
// organization API key, and only until the names cutoff (two hours after the
// end of the date). No e-mail or phone is ever in the file.

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanlog"
)

// HandleSessionScanLog serves GET .../sessions/{session_id}/scan-log.csv.
func (h *Handler) HandleSessionScanLog(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	orgID, ok := uuidParam(w, r, "org_id")
	if !ok {
		return
	}
	sessionID, ok := uuidParam(w, r, "session_id")
	if !ok {
		return
	}
	ctx := r.Context()
	head, err := h.queries.GetScanLogHeader(ctx, sessionID, orgID)
	if isNoRows(err) {
		notFound(w, r, "session.not_found", "session not found")
		return
	}
	if err != nil {
		h.internal(w, r, "session", err)
		return
	}
	// A person is organizer-level; an API key never gets a name.
	person := true
	if actor, has := auth.ActorFromContext(ctx); has && actor.IsService() {
		person = false
	}
	loc := scanlog.Location(head.VenueTimezone)
	file, err := scanlog.Build(ctx, h.queries, scanlog.Options{
		OrgID: orgID, SessionID: sessionID, Locale: csvexport.LocaleFromRequest(r), Loc: loc,
		WithNames: scanlog.NamesAllowed(person, head.EndAt, time.Now()), MaxRows: h.maxRows,
	})
	if errors.Is(err, scanlog.ErrTooManyRows) {
		httputil.WriteJSON(w, http.StatusRequestEntityTooLarge, httputil.ErrorEnvelopeWithDetails(
			"export.too_many_rows", "the scan log exceeds the row limit", r, map[string]any{"max_rows": h.maxRows}))
		return
	}
	if err != nil {
		h.internal(w, r, "scan log", err)
		return
	}
	slug := ""
	if head.EventSlug != nil {
		slug = *head.EventSlug
	}
	w.Header().Set("Content-Type", scanlog.ContentType)
	w.Header().Set("X-Row-Count", strconv.Itoa(file.Rows))
	w.Header().Set("Content-Disposition", `attachment; filename="`+scanlog.FileName(slug, head.StartAt, loc)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(file.Body)
}
