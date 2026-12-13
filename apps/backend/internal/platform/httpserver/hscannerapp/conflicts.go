package hscannerapp

// conflicts.go — the double entries of a date for the organizer's device
// (spec 69 sections 5.4 and 5.7, MA-18). The route sits behind the
// device-token middleware, scan.read and RequireActiveDevice; a device of a
// pass is 403 scanner_app.organizer_only.

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// ConflictEntry is one entry of a ticket in a conflict.
type ConflictEntry struct {
	At             time.Time  `json:"at"`
	Gate           string     `json:"gate"`
	ControllerName string     `json:"controller_name"`
	DeviceID       *uuid.UUID `json:"device_id"`
	DeviceLabel    *string    `json:"device_label"`
	Source         string     `json:"source"`
	Offline        bool       `json:"offline"`
	TimeSuspect    bool       `json:"time_suspect"`
}

// ConflictItem is a ticket that got in twice.
type ConflictItem struct {
	ScanRecordID uuid.UUID     `json:"scan_record_id"`
	TicketID     uuid.UUID     `json:"ticket_id"`
	TicketNumber int64         `json:"ticket_number"`
	HolderName   *string       `json:"holder_name"`
	First        ConflictEntry `json:"first"`
	Second       ConflictEntry `json:"second"`
}

// ConflictList is the 200 body of GET /v1/scanner-app/sessions/{session_id}/conflicts.
type ConflictList struct {
	ServerTime time.Time      `json:"server_time"`
	SessionID  uuid.UUID      `json:"session_id"`
	HasMore    bool           `json:"has_more"`
	Conflicts  []ConflictItem `json:"conflicts"`
}

func conflictEntry(e scannerapp.ConflictEntry) ConflictEntry {
	return ConflictEntry{
		At: e.At.UTC(), Gate: e.Gate, ControllerName: e.ControllerName, DeviceID: e.DeviceID,
		DeviceLabel: e.DeviceLabel, Source: e.Source, Offline: e.Offline, TimeSuspect: e.TimeSuspect,
	}
}

// HandleConflicts serves GET /v1/scanner-app/sessions/{session_id}/conflicts.
func (h *Handler) HandleConflicts(w http.ResponseWriter, r *http.Request) {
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
		writeErr(w, r, http.StatusForbidden, "scanner_app.organizer_only", "only a device of the organizer can read the conflicts")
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
	list, hasMore, err := scannerapp.ListConflicts(r.Context(), h.DB, d, id)
	if err != nil {
		h.sessionsFailed(w, r, err)
		return
	}
	// The names go away from the organizer's screen when they go away from
	// the copy: two hours after the end of the date.
	namesGone := !now.Before(sess.EndAt.Add(scannerapp.NamesEraseAfterEnd))
	items := make([]ConflictItem, 0, len(list))
	for _, c := range list {
		if namesGone {
			c.HolderName = nil
		}
		items = append(items, ConflictItem{
			ScanRecordID: c.ScanRecordID, TicketID: c.TicketID, TicketNumber: c.TicketNumber, HolderName: c.HolderName,
			First: conflictEntry(c.First), Second: conflictEntry(c.Second),
		})
	}
	httputil.WriteJSON(w, http.StatusOK, ConflictList{ServerTime: now, SessionID: id, HasMore: hasMore, Conflicts: items})
}
