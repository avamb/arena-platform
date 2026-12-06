package hscannerapp

import (
	"errors"
	"net/http"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

// HandleUnverifiedFreeze exposes only a staged, non-acknowledgeable event to
// its authenticated roster device. Capability remains disabled.
func (h *Handler) HandleUnverifiedFreeze(w http.ResponseWriter, r *http.Request) {
	d, session, ok := h.copyArgs(w, r)
	if !ok {
		return
	}
	event, err := scannerapp.ReadUnverifiedFreeze(r.Context(), h.Pool, d, session, h.now())
	if errors.Is(err, scannerapp.ErrSessionNotFound) {
		writeSessionNotFound(w, r)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusServiceUnavailable, "scanner_app.freeze_unavailable", "freeze status temporarily unavailable")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httputil.WriteJSON(w, http.StatusOK, event)
}
