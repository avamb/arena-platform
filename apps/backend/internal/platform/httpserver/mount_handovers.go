package httpserver

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/handoverlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func (s *Server) mountHandoverRoutes(r chi.Router) {
	if !s.authEnabled() {
		return
	}
	var db shop.DB
	if s.pgxPool != nil {
		db = s.pgxPool
	}
	svc := handoverlist.New(db, s.shopService(), s.audit)
	const base = "/organizations/{org_id}/events/{event_id}/sessions/{session_id}/handovers"
	r.Group(func(pr chi.Router) {
		s.applyAuth(pr, "shop.handover", "shop")
		pr.Get(base, s.handoverHandler(svc, "list"))
		pr.Get(base+"/export.xlsx", s.handoverHandler(svc, "export"))
		pr.Post(base+"/search", s.handoverHandler(svc, "search"))
		pr.Put(base+"/{source}/{target_id}", s.handoverHandler(svc, "mark"))
		pr.Post(base+"/{source}/{target_id}/unmark", s.handoverHandler(svc, "unmark"))
	})
}

func (s *Server) handoverHandler(svc *handoverlist.Service, action string) http.HandlerFunc {
	return s.orgGated(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, ok := auth.ActorFromContext(r.Context())
		userID, parseErr := uuid.Parse(actor.ID)
		if !ok || actor.Type != auth.ActorTypeUser || parseErr != nil || userID == uuid.Nil {
			httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
				"handover.user_required", "sign in as a user to open the pickup list", r))
			return
		}
		orgID, _ := pathOrganization(r)
		eventID, ok := httputil.UUIDPathParam(w, r, "event_id")
		if !ok {
			return
		}
		sessionID, ok := httputil.UUIDPathParam(w, r, "session_id")
		if !ok {
			return
		}
		scope := handoverlist.Scope{OrgID: orgID, EventID: eventID, SessionID: sessionID}
		if action == "export" {
			s.exportHandovers(w, r, scope)
			return
		}
		if action == "list" || action == "search" {
			s.listHandovers(w, r, svc, scope, action == "search")
			return
		}
		id, ok := httputil.UUIDPathParam(w, r, "target_id")
		if !ok {
			return
		}
		origin := handoverlist.Actor{UserID: userID, Via: "web"}
		if channel, _ := audit.ClientChannelFromContext(r.Context()); channel == audit.ChannelTelegramBot {
			origin.Via = "bot"
		}
		source := chi.URLParam(r, "source")
		var changed bool
		var err error
		if action == "unmark" {
			var body struct {
				Reason string `json:"reason"`
			}
			if !readHandoverJSON(w, r, &body) {
				return
			}
			changed, err = svc.Unmark(r.Context(), scope, source, id, origin, body.Reason)
		} else {
			changed, err = svc.Mark(r.Context(), scope, source, id, origin)
		}
		if err != nil {
			s.handoverError(w, r, err)
			return
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]bool{"changed": changed})
	})
}

func (s *Server) listHandovers(w http.ResponseWriter, r *http.Request, svc *handoverlist.Service, scope handoverlist.Scope, search bool) {
	filters := struct {
		Query string `json:"query"`
	}{}
	if search && !readHandoverJSON(w, r, &filters) {
		return
	}
	limit, validLimit := handoverPageParam(r, "limit", 100)
	offset, validOffset := handoverPageParam(r, "offset", 0)
	if !validLimit || !validOffset {
		s.handoverError(w, r, handoverlist.ErrInvalid)
		return
	}
	entries, err := svc.List(r.Context(), scope, filters.Query, limit, offset)
	if err != nil {
		s.handoverError(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, struct {
		Items []handoverlist.Entry `json:"items"`
	}{entries})
}

func handoverPageParam(r *http.Request, field string, fallback int) (int, bool) {
	value := r.URL.Query().Get(field)
	if value == "" {
		return fallback, true
	}
	n, err := strconv.ParseInt(value, 10, 32)
	return int(n), err == nil
}

func readHandoverJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err == nil {
		if err := decoder.Decode(new(any)); errors.Is(err, io.EOF) {
			return true
		}
	}
	httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
		"handover.invalid_body", "send a valid JSON object", r))
	return false
}

func (s *Server) handoverError(w http.ResponseWriter, r *http.Request, err error) {
	if refusal, ok := shop.AsError(err); ok {
		httputil.WriteJSON(w, refusal.Status, httputil.ErrorEnvelopeWithDetails(refusal.Code, refusal.Message, r, refusal.Details))
		return
	}
	status, code := http.StatusInternalServerError, "handover.failed"
	switch {
	case errors.Is(err, handoverlist.ErrNotFound):
		status, code = http.StatusNotFound, "handover.not_found"
	case errors.Is(err, handoverlist.ErrReason):
		status, code = http.StatusBadRequest, "handover.reason_required"
	case errors.Is(err, handoverlist.ErrInvalid):
		status, code = http.StatusBadRequest, "handover.invalid_request"
	case errors.Is(err, handoverlist.ErrUnavailable):
		status, code = http.StatusServiceUnavailable, "handover.unavailable"
	case errors.Is(err, handoverlist.ErrOrderMoved):
		status, code = http.StatusConflict, "handover.order_changed"
	}
	message := err.Error()
	if status == http.StatusInternalServerError {
		s.logger.Error("pickup request failed", "error", err)
		message = "the pickup request failed"
	}
	httputil.WriteJSON(w, status, httputil.ErrorEnvelope(code, message, r))
}
