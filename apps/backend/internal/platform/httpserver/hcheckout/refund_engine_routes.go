// refund_engine_routes.go — the flat refund routes' PAY-03 checks: refuse a
// payment arena cannot refund through before anything is written, and
// answer an approval with the refund AFTER its provider call.
package hcheckout

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// refusedScanned answers 409 refund.ticket_scanned and journals the attempt:
// a ticket scanned at the gate is never refunded, on any surface.
func (h *Handler) refusedScanned(w http.ResponseWriter, r *http.Request, orgID, ticket uuid.UUID) {
	var actor refunds.Actor
	if a, ok := auth.ActorFromContext(r.Context()); ok {
		actor = refunds.Actor{Type: "user", ID: a.ID}
		if a.IsService() {
			actor.Type = "api_key"
		}
	}
	via, _ := audit.ClientChannelFromContext(r.Context())
	notice := h.refundEngine.RecordScannedBlock(r.Context(), orgID, ticket, actor, via)
	writeRefundError(w, r, refunds.ScannedRefusalWithNotice(ticket, notice))
}

// scanCheckUnavailable answers when whether a ticket was scanned could not be
// read: 503, the caller retries; nothing is written.
func scanCheckUnavailable(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
		refunds.CodeEngineUnavailable, "whether the ticket was scanned could not be checked; try again", r))
}

// writeRefundError answers a refunds.Error.
func writeRefundError(w http.ResponseWriter, r *http.Request, e *refunds.Error) {
	if len(e.Details) > 0 {
		httputil.WriteJSON(w, e.Status, httputil.ErrorEnvelopeWithDetails(e.Code, e.Message, r, e.Details))
		return
	}
	httputil.WriteJSON(w, e.Status, httputil.ErrorEnvelope(e.Code, e.Message, r))
}

// writeDisputeCheckError answers the result of refunds.CheckDisputesTx: its
// refusal as it is, a database error as a 500.
func (h *Handler) writeDisputeCheckError(w http.ResponseWriter, r *http.Request, err error) {
	if ref, ok := refunds.AsDisputeRefusal(err); ok {
		writeRefundError(w, r, ref)
		return
	}
	h.logger.Error("refund: dispute check failed", "error", err.Error())
	httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
		"refund.dispute_check_failed", "failed to check the payment's disputes", r))
}

// refundRouteAllowed is the create route's pre-check on the pool. A missing
// payment passes: the transactional path answers its own 404. A foreign one
// answers the same 404 as a missing one (PAY-00) before its route could
// leak anything.
func (h *Handler) refundRouteAllowed(w http.ResponseWriter, r *http.Request, paymentIntentID uuid.UUID) bool {
	pi, err := h.paymentIntentQueries.GetPaymentIntentByID(r.Context(), paymentIntentID)
	if err != nil {
		return true
	}
	if !h.rowOrgAllowed(w, r, pi.OrgID, true, "refund.payment_intent_not_found", "payment intent not found") {
		return false
	}
	if ref := refunds.RouteRefusal(refundRoute(r.Context(), h.refundQueries, pi), pi.Provider); ref != nil {
		writeRefundError(w, r, ref)
		return false
	}
	if h.refundEngine == nil {
		// The scan rule cannot be checked: never let a refund through on a guess.
		scanCheckUnavailable(w, r)
		return false
	}
	ticket, scanned, serr := h.refundEngine.ScannedTicketOfPayment(r.Context(), paymentIntentID)
	if serr != nil {
		// The check could not be made: never let a refund through on a guess.
		scanCheckUnavailable(w, r)
		return false
	}
	if scanned {
		h.refusedScanned(w, r, pi.OrgID, ticket)
		return false
	}
	return true
}

// approvePrecheckResult is what the approve route decided before its
// transaction.
type approvePrecheckResult struct {
	paymentIntentID *uuid.UUID
	route           refunds.Route
	requested       bool // the refund still waits for this approval
}

// approvePrecheck loads the refund and its payment on the pool and decides
// the route. ok=false means a response was written. A refund or payment
// that cannot be read here is left to the transactional path, which answers
// its own 404.
func (h *Handler) approvePrecheck(w http.ResponseWriter, r *http.Request, id uuid.UUID) (approvePrecheckResult, bool) {
	var res approvePrecheckResult
	ctx := r.Context()
	rf, err := h.refundQueries.GetRefundByID(ctx, id)
	if err != nil || rf.PaymentIntentID == nil || h.paymentIntentQueries == nil {
		return res, true
	}
	if !h.rowOrgAllowed(w, r, rf.OrgID, true, "refund.not_found", "refund not found") {
		return res, false
	}
	res.paymentIntentID = rf.PaymentIntentID
	pi, err := h.paymentIntentQueries.GetPaymentIntentByID(ctx, *rf.PaymentIntentID)
	if err != nil {
		return res, true
	}
	res.route = refundRoute(ctx, h.refundQueries, pi)
	if rf.State != "requested" {
		// The transactional path answers refund.invalid_state.
		return res, true
	}
	res.requested = true
	if h.refundEngine != nil {
		ticket, scanned, serr := h.refundEngine.ScannedTicketForRefund(ctx, id)
		if serr != nil {
			scanCheckUnavailable(w, r)
			return res, false
		}
		if scanned {
			h.refusedScanned(w, r, rf.OrgID, ticket)
			return res, false
		}
	}
	if ref := refunds.RouteRefusal(res.route, pi.Provider); ref != nil {
		writeRefundError(w, r, ref)
		return res, false
	}
	if res.route == refunds.RouteArenaProvider && h.refundEngine == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			refunds.CodeEngineUnavailable, "refunds cannot be sent to the payment provider right now", r,
		))
		return res, false
	}
	return res, true
}

// respondDrivenRefund drives an approved refund through its provider and
// answers 200 with the refund as it stands afterwards: succeeded, failed
// (failure_reason says why; the tickets are untouched), or still
// provider_pending (an asynchronous provider, or an unknown outcome
// refund.sweep retries). The approval itself is committed in every case, so
// the route never answers an error for the provider's verdict.
func (h *Handler) respondDrivenRefund(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	ctx := r.Context()
	if _, err := h.refundEngine.Drive(ctx, id); err != nil {
		h.logger.Error("refund: provider call after approval failed; refund.sweep retries it",
			slog.String("id", id.String()), slog.String("error", err.Error()))
	}
	row, err := h.refundQueries.GetRefundByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund.not_found", "refund not found", r))
			return
		}
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.get_failed", "failed to retrieve refund", r,
		))
		return
	}
	h.logger.Info("refund: approved and sent to the provider",
		slog.String("id", id.String()), slog.String("state", row.State))
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"refund": refundFromRow(row)})
}
