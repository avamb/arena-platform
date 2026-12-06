package hscannerapp

// sessions.go — the dates a device sees (spec 69 appendix B, MA-13).
// Both routes sit behind the device-token middleware, scan.read and
// RequireActiveDevice: a device of a closed pass is 403 here.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// SessionCounters are the door counters of a date.
type SessionCounters struct {
	TicketsTotal int64 `json:"tickets_total"`
	Entered      int64 `json:"entered"`
}

// SessionItem is one date of the list.
type SessionItem struct {
	SessionID     uuid.UUID  `json:"session_id"`
	EventID       uuid.UUID  `json:"event_id"`
	Title         string     `json:"title"`
	VenueName     *string    `json:"venue_name"`
	VenueTimezone *string    `json:"venue_timezone"`
	StartAt       time.Time  `json:"start_at"`
	EndAt         time.Time  `json:"end_at"`
	DoorsOpenAt   *time.Time `json:"doors_open_at"`
	Status        string     `json:"status"`
	ControlOnly   bool       `json:"control_only"`
	ExitEnabled   bool       `json:"exit_enabled"`
	// This server cannot yet prove the freeze and copy-coverage protocol.
	// Never advertise support until the complete protocol is implemented.
	OfflineExitV1 bool            `json:"offline_exit_v1"`
	Counters      SessionCounters `json:"counters"`
}

// SessionList is the 200 body of GET /v1/scanner-app/sessions.
type SessionList struct {
	ServerTime time.Time     `json:"server_time"`
	HasMore    bool          `json:"has_more"`
	Sessions   []SessionItem `json:"sessions"`
}

// SessionOne is the 200 body of GET /v1/scanner-app/sessions/{session_id}:
// the item plus server_time.
type SessionOne struct {
	ServerTime time.Time `json:"server_time"`
	SessionItem
}

func buildSessionItem(s scannerapp.AppSession) SessionItem {
	return SessionItem{
		SessionID: s.SessionID, EventID: s.EventID, Title: s.Title,
		VenueName: s.VenueName, VenueTimezone: s.VenueTimezone,
		StartAt: s.StartAt.UTC(), EndAt: s.EndAt.UTC(), DoorsOpenAt: utcPtr(s.DoorsOpenAt),
		Status: s.Status, ControlOnly: s.ControlOnly, ExitEnabled: s.ExitEnabled,
		Counters: SessionCounters{TicketsTotal: s.Counters.TicketsTotal, Entered: s.Counters.Entered},
	}
}

func writeSessionNotFound(w http.ResponseWriter, r *http.Request) {
	writeErr(w, r, http.StatusNotFound, "scanner_app.session_not_found", "session not found")
}

// etagOf is the strong ETag of a body without server_time.
func etagOf(stable any) (string, error) {
	raw, err := json.Marshal(stable)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(sum[:16]) + `"`, nil
}

// etagMatches reports whether If-None-Match names etag (a list, `*` and the
// weak prefix are understood).
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" {
			return true
		}
		if strings.TrimPrefix(p, "W/") == etag {
			return true
		}
	}
	return false
}

// writeWithETag answers 200 with the body and its ETag, or 304 without a
// body when the request's If-None-Match names that ETag. stable is the body
// without server_time.
func writeWithETag(w http.ResponseWriter, r *http.Request, stable, full any) error {
	etag, err := etagOf(stable)
	if err != nil {
		return err
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	httputil.WriteJSON(w, http.StatusOK, full)
	return nil
}

func (h *Handler) sessionsFailed(w http.ResponseWriter, r *http.Request, err error) {
	h.Logger.Error("hscannerapp: read sessions failed", "error", err.Error())
	writeErr(w, r, http.StatusInternalServerError, "scanner_app.read_failed", "failed to read the sessions")
}

// HandleListSessions serves GET /v1/scanner-app/sessions.
func (h *Handler) HandleListSessions(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		writeNoDB(w, r)
		return
	}
	d, ok := scannerapp.DeviceFromContext(r.Context())
	if !ok {
		writeUnauthorized(w, r)
		return
	}
	now := h.now().UTC()
	list, hasMore, err := scannerapp.ListSessions(r.Context(), h.DB, d, now)
	if err != nil {
		h.sessionsFailed(w, r, err)
		return
	}
	items := make([]SessionItem, 0, len(list))
	for _, s := range list {
		items = append(items, buildSessionItem(s))
	}
	stable := struct {
		HasMore  bool          `json:"has_more"`
		Sessions []SessionItem `json:"sessions"`
	}{hasMore, items}
	if err := writeWithETag(w, r, stable, SessionList{ServerTime: now, HasMore: hasMore, Sessions: items}); err != nil {
		h.sessionsFailed(w, r, err)
	}
}

// HandleGetSession serves GET /v1/scanner-app/sessions/{session_id}.
func (h *Handler) HandleGetSession(w http.ResponseWriter, r *http.Request) {
	if h.DB == nil {
		writeNoDB(w, r)
		return
	}
	d, ok := scannerapp.DeviceFromContext(r.Context())
	if !ok {
		writeUnauthorized(w, r)
		return
	}
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "session_id")))
	if err != nil {
		writeSessionNotFound(w, r)
		return
	}
	now := h.now().UTC()
	s, err := scannerapp.GetSession(r.Context(), h.DB, d, id, now)
	if errors.Is(err, scannerapp.ErrSessionNotFound) {
		writeSessionNotFound(w, r)
		return
	}
	if err != nil {
		h.sessionsFailed(w, r, err)
		return
	}
	item := buildSessionItem(s)
	if err := writeWithETag(w, r, item, SessionOne{ServerTime: now, SessionItem: item}); err != nil {
		h.sessionsFailed(w, r, err)
	}
}
