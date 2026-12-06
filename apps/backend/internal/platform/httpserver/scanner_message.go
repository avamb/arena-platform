package httpserver

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

const scannerMessageTicketOwner = ` FROM tickets t
 LEFT JOIN checkout_sessions cs ON cs.id=t.checkout_session_id
 LEFT JOIN complimentary_issuances ci ON ci.id=t.complimentary_issuance_id
 LEFT JOIN sessions sess ON sess.id=t.session_id
 LEFT JOIN events ev ON ev.id=sess.event_id
 WHERE t.id=$1 AND COALESCE(cs.org_id,ci.org_id,ev.org_id)=$2`

func (s *Server) handleTicketScannerMessage(w http.ResponseWriter, r *http.Request) {
	s.setScannerMessage(w, r, false)
}

func (s *Server) handleOrderScannerMessage(w http.ResponseWriter, r *http.Request) {
	s.setScannerMessage(w, r, true)
}

func (s *Server) setScannerMessage(w http.ResponseWriter, r *http.Request, order bool) {
	if actor, ok := auth.ActorFromContext(r.Context()); ok && actor.IsService() {
		httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope("scanner_message.api_key_forbidden", "a signed-in organization member is required", r))
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok || !s.enforceMembershipInOrg(w, r, orgID) {
		return
	}
	param, kind := "ticket_id", "ticket"
	if order {
		param, kind = "order_id", "order"
	}
	id, ok := httputil.UUIDPathParam(w, r, param)
	if !ok {
		return
	}
	if s.pgxPool == nil {
		httputil.WriteJSON(w, 503, httputil.ErrorEnvelope("dependency.database_unavailable", "database is not available", r))
		return
	}
	ctx := r.Context()
	if !order {
		owner, e := gen.New(s.pgxPool).GetTicketOrgID(ctx, id)
		if errors.Is(e, pgx.ErrNoRows) || (e == nil && owner != orgID) {
			httputil.WriteJSON(w, 404, httputil.ErrorEnvelope("ticket.not_found", "ticket not found", r))
			return
		}
		if e != nil {
			httputil.WriteJSON(w, 500, httputil.ErrorEnvelope("ticket.lookup_failed", "ticket lookup failed", r))
			return
		}
	}
	if r.Method == http.MethodGet {
		query := "SELECT t.scanner_message" + scannerMessageTicketOwner
		args := []any{id, orgID}
		if order {
			query = "SELECT scanner_message FROM orders WHERE id=$1 AND org_id=$2"
		}
		var message *string
		err := s.pgxPool.QueryRow(ctx, query, args...).Scan(&message)
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, 404, httputil.ErrorEnvelope(kind+".not_found", kind+" not found", r))
			return
		}
		if err != nil {
			httputil.WriteJSON(w, 500, httputil.ErrorEnvelope("scanner_message.failed", "failed to read message", r))
			return
		}
		httputil.WriteJSON(w, 200, map[string]any{"message": message})
		return
	}
	var body map[string]json.RawMessage
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil || json.Unmarshal(raw, &body) != nil || len(body) != 1 || body["message"] == nil {
		httputil.WriteJSON(w, 400, httputil.ErrorEnvelope("scanner_message.invalid", "message must be a string or null", r))
		return
	}
	var message *string
	if json.Unmarshal(body["message"], &message) != nil || (message != nil && (utf8.RuneCountInString(*message) > 500 || strings.ContainsRune(*message, '\x00'))) {
		httputil.WriteJSON(w, 400, httputil.ErrorEnvelope("scanner_message.invalid", "message must be a string of at most 500 characters or null", r))
		return
	}
	actor, via := refundActor(r)
	err = pgx.BeginFunc(ctx, s.pgxPool, func(tx pgx.Tx) error {
		var found string
		if order {
			err = tx.QueryRow(ctx, "SELECT id::text FROM orders WHERE id=$1 AND org_id=$2 FOR UPDATE", id, orgID).Scan(&found)
		} else {
			err = tx.QueryRow(ctx, "SELECT t.id::text"+scannerMessageTicketOwner+" FOR UPDATE OF t", id, orgID).Scan(&found)
		}
		if err != nil {
			return err
		}
		query := "UPDATE tickets SET scanner_message=$2 WHERE id=$1 AND scanner_message IS DISTINCT FROM $2"
		if order {
			query = "UPDATE orders SET scanner_message=$2 WHERE id=$1 AND scanner_message IS DISTINCT FROM $2"
		}
		tag, e := tx.Exec(ctx, query, id, message)
		if e != nil {
			return e
		}
		if tag.RowsAffected() == 0 || s.audit == nil {
			return nil
		}
		return s.audit.WriteTx(ctx, tx, audit.Event{ActorType: actor.Type, ActorID: actor.ID, Action: "v1." + kind + ".scanner_message_set", ResourceType: kind, ResourceID: id.String(), Metadata: map[string]any{"org_id": orgID.String(), "via": via, "set": message != nil}})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteJSON(w, 404, httputil.ErrorEnvelope(kind+".not_found", kind+" not found", r))
		return
	}
	if err != nil {
		httputil.WriteJSON(w, 500, httputil.ErrorEnvelope("scanner_message.failed", "failed to update message", r))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
