package hscannerapp

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// HandlePrivacy is restricted to scanner administrators by the organization router.
func (h *Handler) HandlePrivacy(w http.ResponseWriter, r *http.Request) {
	org, user, ok := h.passCaller(w, r)
	if !ok {
		return
	}
	event, err := uuid.Parse(chi.URLParam(r, "event_id"))
	if err != nil {
		writeErr(w, r, 400, "event.invalid_id", "invalid event ID")
		return
	}
	var enabled bool
	ctx := r.Context()
	if r.Method == http.MethodPut {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if !readJSON(r, &input) || input.Enabled == nil {
			writeErr(w, r, 400, "scanner_privacy.invalid", "enabled must be boolean")
			return
		}
		err = h.Pool.QueryRow(ctx, `UPDATE events SET scanner_privacy=$3, updated_at=now() WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL RETURNING scanner_privacy`, event, org, *input.Enabled).Scan(&enabled)
	} else {
		err = h.Pool.QueryRow(ctx, `SELECT scanner_privacy FROM events WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL`, event, org).Scan(&enabled)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, r, 404, "event.not_found", "event not found")
		return
	}
	if err != nil {
		h.passFailed(w, r, "event privacy", err)
		return
	}
	if r.Method == http.MethodPut {
		h.writeAudit(r, "user", user.String(), "v1.scanner_privacy.update", "event", event.String(), map[string]any{"enabled": enabled, "org_id": org.String()})
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, map[string]bool{"enabled": enabled})
}
