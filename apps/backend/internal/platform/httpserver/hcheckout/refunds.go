// refunds.go implements the refund state machine HTTP API (feature #138).
//
// A refund wraps a provider refund operation into a stateful object that
// tracks the full lifecycle from customer request to provider completion.
//
// State machine:
//
//	requested → approved → provider_pending → succeeded|failed|manual_review
//	requested → rejected (terminal)
//	manual_review → succeeded|failed (admin resolves)
//	succeeded|failed|rejected → (terminal)
//
// Endpoints:
//
//	POST /v1/refunds                  — create refund request (refund.create)
//	GET  /v1/refunds/{id}             — read refund state   (refund.read)
//	POST /v1/refunds/{id}/approve     — approve refund      (refund.approve)
//	POST /v1/refunds/{id}/reject      — reject refund       (refund.approve)
//	POST /v1/refunds/webhook          — provider webhook (no JWT auth)
//
// Webhook idempotency: the webhook endpoint records each (provider_refund_id,
// event_type) pair in refund_events. Duplicate deliveries from the provider
// return 204 without reprocessing.
//
// Ticket revocation: when a refund webhook reports 'succeeded', all active
// tickets for the linked checkout session are cancelled automatically via
// CancelTicketsByCheckoutSession.
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ─────────────────────────────────────────────────────────────────────────────
// State transition table
// ─────────────────────────────────────────────────────────────────────────────

// validRefundTransitions defines the valid state transitions for the refund
// state machine. Terminal states (succeeded, failed, rejected) map to empty
// sets — no further transitions are allowed.
var validRefundTransitions = map[string]map[string]bool{
	"requested": {
		"approved": true,
		"rejected": true,
	},
	"approved": {
		"provider_pending": true,
	},
	"provider_pending": {
		"succeeded":     true,
		"failed":        true,
		"manual_review": true,
	},
	"manual_review": {
		"succeeded": true,
		"failed":    true,
	},
	"rejected":  {},
	"succeeded": {},
	"failed":    {},
}

// ValidRefundTransitions is the exported form of validRefundTransitions, for use
// by the httpserver shim layer (openapi_refunds_274_test.go references
// validRefundTransitions from package httpserver via checkout_shims.go).
var ValidRefundTransitions = validRefundTransitions

// isTerminalRefundState returns true for states that admit no further transitions.
func isTerminalRefundState(state string) bool {
	targets, exists := validRefundTransitions[state]
	return exists && len(targets) == 0
}

// IsTerminalRefundState is the exported alias of isTerminalRefundState for use
// by the httpserver shim layer (refunds_138_test.go in package httpserver
// references isTerminalRefundState via checkout_shims.go).
func IsTerminalRefundState(state string) bool { return isTerminalRefundState(state) }

// ─────────────────────────────────────────────────────────────────────────────
// Response type
// ─────────────────────────────────────────────────────────────────────────────

// refundResponse is the JSON representation of a refunds row.
type refundResponse struct {
	ID               string  `json:"id"`
	PaymentIntentID  *string `json:"payment_intent_id"`
	OrgID            string  `json:"org_id"`
	Settlement       string  `json:"settlement"`
	OrderID          *string `json:"order_id"`
	TicketID         *string `json:"ticket_id"`
	Amount           int64   `json:"amount"`
	Currency         string  `json:"currency"`
	Reason           *string `json:"reason"`
	RequestedBy      *string `json:"requested_by"`
	State            string  `json:"state"`
	ProviderRefundID *string `json:"provider_refund_id"`
	FailureReason    *string `json:"failure_reason"`
	RequestedAt      string  `json:"requested_at"`
	ApprovedAt       *string `json:"approved_at"`
	SucceededAt      *string `json:"succeeded_at"`
	FailedAt         *string `json:"failed_at"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
}

// refundFromRow converts a RefundRow to a refundResponse.
func refundFromRow(r gen.RefundRow) refundResponse {
	resp := refundResponse{
		ID:               r.ID.String(),
		PaymentIntentID:  uuidPtrString(r.PaymentIntentID),
		OrgID:            r.OrgID.String(),
		Settlement:       r.Settlement,
		OrderID:          uuidPtrString(r.OrderID),
		TicketID:         uuidPtrString(r.TicketID),
		Amount:           r.Amount,
		Currency:         r.Currency,
		Reason:           r.Reason,
		RequestedBy:      r.RequestedBy,
		State:            r.State,
		ProviderRefundID: r.ProviderRefundID,
		FailureReason:    r.FailureReason,
		RequestedAt:      r.RequestedAt.UTC().Format(time.RFC3339),
		CreatedAt:        r.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:        r.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if r.ApprovedAt != nil {
		s := r.ApprovedAt.UTC().Format(time.RFC3339)
		resp.ApprovedAt = &s
	}
	if r.SucceededAt != nil {
		s := r.SucceededAt.UTC().Format(time.RFC3339)
		resp.SucceededAt = &s
	}
	if r.FailedAt != nil {
		s := r.FailedAt.UTC().Format(time.RFC3339)
		resp.FailedAt = &s
	}
	return resp
}

// uuidPtrString renders an optional uuid as an optional string.
func uuidPtrString(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/refunds
// ─────────────────────────────────────────────────────────────────────────────

// createRefundRequest is the request body for POST /v1/refunds.
type createRefundRequest struct {
	PaymentIntentID string  `json:"payment_intent_id"`
	Amount          int64   `json:"amount"`
	Currency        string  `json:"currency"`
	Reason          *string `json:"reason"`
	RequestedBy     *string `json:"requested_by"`
}

// HandleCreateRefund serves POST /v1/refunds.
//
// Creates a new refund request in the 'requested' state after validating:
//   - The payment intent exists and is in the 'succeeded' state, or is a
//     ticket payment under review that is refunded in full.
//   - The refund currency matches the payment intent currency.
//   - The requested amount does not exceed the remaining refundable balance
//     (intent.amount − SUM of all non-failed refunds for that intent).
//
// All three checks are performed inside a single transaction that holds a
// FOR UPDATE lock on the payment_intents row. This serialises concurrent
// refund creation requests so that two simultaneous full-amount refund
// attempts cannot both pass the budget check (feature #361).
//
// Requires JWT + "refund.create" permission.
func (h *Handler) HandleCreateRefund(w http.ResponseWriter, r *http.Request) {
	if h.refundQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.empty_body", "request body is required", r))
		return
	}

	var req createRefundRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_json", "request body is not valid JSON", r))
		return
	}

	// Validate payment_intent_id.
	paymentIntentID, err := uuid.Parse(req.PaymentIntentID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"refund.invalid_payment_intent_id", "payment_intent_id must be a valid UUID", r,
			map[string]any{"field": "payment_intent_id"},
		))
		return
	}

	// Validate amount.
	if req.Amount <= 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"refund.invalid_amount", "amount must be a positive integer", r,
			map[string]any{"field": "amount"},
		))
		return
	}

	// Validate currency.
	if req.Currency == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"refund.missing_currency", "currency is required", r,
			map[string]any{"field": "currency"},
		))
		return
	}

	// "ticket.cancel:" labels the refund the ticket-cancel route writes; a
	// client must not dress a flat refund up as one (PAY-03 fifth review,
	// M-4 — the engine keys on refunds.cancelled_ticket_id, this keeps the
	// audit trail honest too).
	if req.RequestedBy != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(*req.RequestedBy)), refunds.TicketCancelRequestedByPrefix) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"refund.reserved_requested_by", "requested_by must not start with "+refunds.TicketCancelRequestedByPrefix, r,
			map[string]any{"field": "requested_by"},
		))
		return
	}

	if h.paymentIntentQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "payment intent queries not available", r,
		))
		return
	}

	// PAY-03: a payment arena cannot return money through (the seller's own
	// site, a provider without a refund module) is refused before anything
	// is written. Read on the pool BEFORE the transaction opens.
	if !h.refundRouteAllowed(w, r, paymentIntentID) {
		return
	}
	var asked bool
	if r, asked = h.askUnknownOrder(w, r, paymentIntentID, unknownOrderRefund); !asked {
		return
	}
	ctx = r.Context()

	// ── Transactional protection (feature #361) ───────────────────────────────
	// Begin a transaction and lock the payment intent row with FOR UPDATE.
	// This serialises concurrent refund creation so concurrent duplicate
	// full-amount requests cannot both pass the budget check.
	tx, txErr := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if txErr != nil {
		h.logger.Error("refund: begin tx failed", slog.String("error", txErr.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.tx_failed", "failed to begin transaction", r,
		))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// The per-payment advisory lock every refund writer holds, first
	// statement (the refund engine and arena-worker take the same one).
	if lockErr := refunds.LockPayment(ctx, tx, paymentIntentID); lockErr != nil {
		h.logger.Error("refund: payment lock failed", slog.String("error", lockErr.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.tx_failed", "failed to begin transaction", r,
		))
		return
	}

	txq := h.refundQueries.WithTx(tx)

	// Lock the payment intent row — blocks concurrent refund creation/approval.
	pi, piErr := txq.GetPaymentIntentByIDForUpdate(ctx, paymentIntentID)
	if piErr != nil {
		if errors.Is(piErr, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"refund.payment_intent_not_found", "payment intent not found", r,
			))
			return
		}
		h.logger.Error("refund: payment intent lookup failed",
			slog.String("payment_intent_id", paymentIntentID.String()),
			slog.String("error", piErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.pi_lookup_failed", "failed to look up payment intent", r,
		))
		return
	}

	// Guard: the payment belongs to the caller's organization. A foreign
	// payment answers the same 404 as a missing one (PAY-00).
	if !h.rowOrgAllowed(w, r, pi.OrgID, true, "refund.payment_intent_not_found", "payment intent not found") {
		return
	}

	// Guard: the payment intent must be in the 'succeeded' state.
	// Refunding a non-succeeded intent (created, processing, failed, …) is
	// invalid because the charge was never fully captured. A ticket payment
	// under review is refunded in full: its approval closes the review.
	inReview, reviewErr := h.refundReview(ctx, tx, pi, req.Amount)
	if reviewErr != nil {
		if !h.writeReviewConflict(w, r, reviewErr) {
			h.logger.Error("refund: review check failed", slog.String("error", reviewErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.pi_lookup_failed", "failed to look up payment intent", r,
			))
		}
		return
	}
	if pi.State != "succeeded" && !inReview {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.intent_not_succeeded",
			"refunds can only be created for succeeded payment intents",
			r,
			map[string]any{"intent_state": pi.State},
		))
		return
	}

	// Guard: the refund currency must match the payment intent currency.
	if pi.Currency != req.Currency {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.currency_mismatch",
			"refund currency must match payment intent currency",
			r,
			map[string]any{
				"intent_currency":    pi.Currency,
				"requested_currency": req.Currency,
			},
		))
		return
	}

	// The shop's order lock serializes the refund balance with handover.
	order, err := txq.GetShopOrderByPaymentIntentForUpdate(ctx, paymentIntentID)
	var remaining int64
	switch {
	case err == nil:
		remaining, err = shop.RefundBalance(ctx, txq, order, pi.ID, pi.Amount)
	case errors.Is(err, pgx.ErrNoRows):
		var existingSum int64
		existingSum, err = txq.SumNonFailedRefundsByIntent(ctx, paymentIntentID)
		remaining = pi.Amount - existingSum
	}
	if err != nil {
		h.logger.Error("refund: computing the remaining balance failed",
			slog.String("payment_intent_id", paymentIntentID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.sum_failed", "failed to compute refunded total", r,
		))
		return
	}
	if req.Amount > remaining {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.amount_exceeds_refundable",
			"refund amount exceeds the remaining refundable balance",
			r,
			map[string]any{
				"requested":     req.Amount,
				"remaining":     remaining,
				"intent_amount": pi.Amount,
			},
		))
		return
	}

	// A dispute at the buyer's bank refuses the refund (refunds/disputed.go).
	if derr := refunds.CheckDisputesTx(ctx, tx, paymentIntentID, req.Amount); derr != nil {
		h.writeDisputeCheckError(w, r, derr)
		return
	}

	// All validations passed — insert the refund within the same transaction.
	refund, err := txq.InsertRefund(ctx,
		paymentIntentID, pi.OrgID, req.Amount, req.Currency, req.Reason, req.RequestedBy,
	)
	if err != nil {
		h.logger.Error("refund: create failed",
			slog.String("payment_intent_id", paymentIntentID.String()),
			slog.Int64("amount", req.Amount),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.create_failed", "failed to create refund", r,
		))
		return
	}

	// The scan rule again, inside the writing transaction: any scanned ticket
	// sold with the payment blocks it. A superadmin's exception does not count
	// here: it is honoured only by the organization's per-ticket route, where
	// the refund names the ticket.
	if h.refundEngine != nil {
		blockedTicket, blocked, gerr := refunds.PaymentScannedTx(ctx, tx, paymentIntentID)
		if gerr != nil {
			scanCheckUnavailable(w, r)
			return
		}
		if blocked {
			_ = tx.Rollback(ctx)
			h.refusedScanned(w, r, pi.OrgID, blockedTicket)
			return
		}
	}

	if commitErr := tx.Commit(ctx); commitErr != nil {
		h.logger.Error("refund: tx commit failed",
			slog.String("payment_intent_id", paymentIntentID.String()),
			slog.String("error", commitErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.tx_commit_failed", "failed to commit refund transaction", r,
		))
		return
	}

	h.logger.Info("refund: created",
		slog.String("id", refund.ID.String()),
		slog.String("payment_intent_id", paymentIntentID.String()),
		slog.Int64("amount", refund.Amount),
		slog.String("state", refund.State),
	)

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"refund": refundFromRow(refund),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/refunds/{id}
// ─────────────────────────────────────────────────────────────────────────────

// HandleGetRefund serves GET /v1/refunds/{id}.
// Returns the current state of a refund.
// Requires JWT + "refund.read" permission.
func (h *Handler) HandleGetRefund(w http.ResponseWriter, r *http.Request) {
	if h.refundQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_id", "refund id must be a valid UUID", r))
		return
	}

	refund, err := h.refundQueries.GetRefundByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund.not_found", "refund not found", r))
			return
		}
		h.logger.Error("refund: get failed",
			slog.String("id", id.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund.get_failed", "failed to retrieve refund", r))
		return
	}
	if !h.rowOrgAllowed(w, r, refund.OrgID, false, "refund.not_found", "refund not found") {
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"refund": refundFromRow(refund),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/refunds/{id}/approve
// ─────────────────────────────────────────────────────────────────────────────

// approveRefundRequest is the request body for POST /v1/refunds/{id}/approve.
type approveRefundRequest struct {
	Notes *string `json:"notes"` // optional approval notes
}

// HandleApproveRefund serves POST /v1/refunds/{id}/approve.
//
// Policy: if the refund is partial (amount < payment_intent.amount) AND the
// payment intent has a checkout_session_id AND there exist tickets that are not
// all 'active', the refund transitions directly to 'manual_review' for admin
// resolution. Otherwise it transitions to 'approved' then immediately to
// 'provider_pending' (simulating provider submission).
//
// Over-refund re-validation (feature #361): approval re-validates that:
//   - The payment intent is still in 'succeeded' state.
//   - The refund currency still matches.
//   - The total of all non-failed refunds (including this one) does not exceed
//     the payment intent amount.
//
// This check is performed inside a transaction with a FOR UPDATE lock on the
// payment_intents row to close the TOCTOU window where two concurrent approvals
// could both pass the budget check independently.
//
// Requires JWT + "refund.approve" permission.
func (h *Handler) HandleApproveRefund(w http.ResponseWriter, r *http.Request) {
	if h.refundQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_id", "refund id must be a valid UUID", r))
		return
	}

	// Read (optional) body.
	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) > 0 {
		var req approveRefundRequest
		if err := json.Unmarshal(body, &req); err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_json", "request body is not valid JSON", r))
			return
		}
	}

	// PAY-03: decide the route BEFORE the transaction (pool reads). A
	// refundable payment is driven through the refund engine after the
	// commit; a payment arena cannot refund through (including a provider
	// the registry does not know) is refused with nothing written.
	pre, preOK := h.approvePrecheck(w, r, id)
	if !preOK {
		return
	}
	if pre.requested {
		var asked bool
		if r, asked = h.askUnknownOrder(w, r, *pre.paymentIntentID, unknownOrderRefund); !asked {
			return
		}
		ctx = r.Context()
	}

	// ── Transactional protection (feature #361) ───────────────────────────────
	// Wrap the entire approve flow in a transaction that locks the payment
	// intent row. This prevents a race where two concurrent approvals of two
	// full-amount refunds against the same intent both succeed.
	tx, txErr := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if txErr != nil {
		h.logger.Error("refund: approve begin tx failed", slog.String("error", txErr.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.tx_failed", "failed to begin transaction", r,
		))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// The payment's advisory lock is taken UNCONDITIONALLY (PAY-03 review):
	// when the pre-check could not name the payment, read it here — the
	// refund's payment never changes — so no approval runs unlocked next to
	// the engine or the sweep.
	lockPI := pre.paymentIntentID
	if lockPI == nil {
		var pid *uuid.UUID
		if qerr := tx.QueryRow(ctx, `SELECT payment_intent_id FROM refunds WHERE id = $1`, id).Scan(&pid); qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
			h.logger.Error("refund: approve payment read failed", slog.String("error", qerr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.fetch_failed", "failed to retrieve refund", r,
			))
			return
		}
		lockPI = pid
	}
	if lockPI != nil {
		if lockErr := refunds.LockPayment(ctx, tx, *lockPI); lockErr != nil {
			h.logger.Error("refund: approve payment lock failed", slog.String("error", lockErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.tx_failed", "failed to begin transaction", r,
			))
			return
		}
	}

	txq := h.refundQueries.WithTx(tx)

	// Fetch current refund inside the transaction for a consistent view.
	refund, err := txq.GetRefundByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund.not_found", "refund not found", r))
			return
		}
		h.logger.Error("refund: approve fetch failed",
			slog.String("id", id.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund.fetch_failed", "failed to retrieve refund", r))
		return
	}
	if !h.rowOrgAllowed(w, r, refund.OrgID, true, "refund.not_found", "refund not found") {
		return
	}

	// Guard: only 'requested' refunds can be approved.
	if refund.State != "requested" {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.invalid_state",
			"only refunds in 'requested' state can be approved",
			r,
			map[string]any{"current_state": refund.State},
		))
		return
	}

	// Guard: an external refund was settled by the selling site and has no
	// arena payment intent to drive. It is born 'succeeded', so the state
	// guard above already refuses it; this keeps the invariant explicit.
	if refund.PaymentIntentID == nil {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"refund.not_provider_settled", "refund was settled outside arena and cannot be approved", r,
		))
		return
	}
	piID := *refund.PaymentIntentID

	// Lock the payment intent row to serialise concurrent approve operations.
	pi, piErr := txq.GetPaymentIntentByIDForUpdate(ctx, piID)
	if piErr != nil {
		if errors.Is(piErr, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"refund.payment_intent_not_found", "payment intent not found", r,
			))
			return
		}
		h.logger.Error("refund: approve PI lookup failed",
			slog.String("refund_id", id.String()),
			slog.String("payment_intent_id", piID.String()),
			slog.String("error", piErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.pi_lookup_failed", "failed to look up payment intent", r,
		))
		return
	}

	// Re-validate: intent must still be in 'succeeded' state, or the refund is
	// the way out of its review.
	inReview, reviewErr := h.refundReview(ctx, tx, pi, refund.Amount)
	if reviewErr != nil {
		if !h.writeReviewConflict(w, r, reviewErr) {
			h.logger.Error("refund: approve review check failed", slog.String("error", reviewErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.pi_lookup_failed", "failed to look up payment intent", r,
			))
		}
		return
	}
	if pi.State != "succeeded" && !inReview {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.intent_not_succeeded",
			"cannot approve refund: payment intent is no longer in succeeded state",
			r,
			map[string]any{"intent_state": pi.State},
		))
		return
	}

	// Re-validate: currency must match (sanity guard against data corruption).
	if pi.Currency != refund.Currency {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.currency_mismatch",
			"refund currency does not match payment intent currency",
			r,
			map[string]any{
				"intent_currency": pi.Currency,
				"refund_currency": refund.Currency,
			},
		))
		return
	}

	// Re-validate: total non-failed refunds (including this 'requested' one)
	// must not exceed the payment intent amount. This closes the TOCTOU window
	// where two concurrent approvals could both pass independently.
	totalNonFailed, sumErr := txq.SumNonFailedRefundsByIntent(ctx, piID)
	if sumErr != nil {
		h.logger.Error("refund: approve sum failed",
			slog.String("refund_id", id.String()),
			slog.String("error", sumErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"refund.sum_failed", "failed to compute refunded total", r,
		))
		return
	}
	if totalNonFailed > pi.Amount {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.over_refund_detected",
			"approving this refund would exceed the payment intent amount",
			r,
			map[string]any{
				"total_non_failed": totalNonFailed,
				"intent_amount":    pi.Amount,
			},
		))
		return
	}

	// Policy check: determine if manual review is required.
	// Condition: partial refund AND checkout session exists AND some tickets not 'active'.
	// The route again, from inside the transaction: the pre-check may not
	// have been able to read the payment, and a refundable payment must
	// NEVER fall through to the pre-engine "pretend" branch below.
	route := refundRoute(ctx, txq, pi)
	if ref := refunds.RouteRefusal(route, pi.Provider); ref != nil {
		writeRefundError(w, r, ref)
		return
	}
	if route == refunds.RouteArenaProvider && h.refundEngine == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			refunds.CodeEngineUnavailable, "refunds cannot be sent to the payment provider right now", r,
		))
		return
	}

	// A dispute at the buyer's bank refuses the approval (refunds/disputed.go);
	// this refund is already counted in the live refunds.
	if derr := refunds.CheckDisputesTx(ctx, tx, piID, 0); derr != nil {
		h.writeDisputeCheckError(w, r, derr)
		return
	}

	if inReview {
		closed, closeErr := h.closeReviewForRefundTx(ctx, tx, pi)
		if closeErr != nil {
			if !h.writeReviewConflict(w, r, closeErr) {
				h.logger.Error("refund: approve could not close the review",
					slog.String("id", id.String()), slog.String("error", closeErr.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
					"refund.transition_failed", "failed to approve refund", r,
				))
			}
			return
		}
		pi = closed
	}

	needsManualReview := h.refundNeedsManualReviewWithPI(ctx, refund, pi)

	if needsManualReview {
		// Transition directly to manual_review within the same transaction.
		updated, updateErr := txq.UpdateRefundState(ctx, id, "manual_review", nil, nil)
		if updateErr != nil {
			if errors.Is(updateErr, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund.not_found", "refund not found", r))
				return
			}
			h.logger.Error("refund: approve→manual_review transition failed",
				slog.String("id", id.String()),
				slog.String("error", updateErr.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.transition_failed", "failed to transition refund to manual_review", r,
			))
			return
		}
		if commitErr := tx.Commit(ctx); commitErr != nil {
			h.logger.Error("refund: approve→manual_review tx commit failed",
				slog.String("id", id.String()),
				slog.String("error", commitErr.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.tx_commit_failed", "failed to commit refund transaction", r,
			))
			return
		}
		h.logger.Info("refund: approved → manual_review (partial refund with non-active tickets)",
			slog.String("id", id.String()),
		)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"refund": refundFromRow(updated),
		})
		return
	}

	// Engine path (PAY-03): mark it an engine refund waiting for its
	// provider call, commit, then call the provider OUTSIDE the transaction.
	if route == refunds.RouteArenaProvider {
		if _, markErr := refunds.MarkApprovedTx(ctx, tx, id, pi.Provider); markErr != nil {
			if ref, ok := refunds.AsDisputeRefusal(markErr); ok {
				writeRefundError(w, r, ref)
				return
			}
			h.logger.Error("refund: approve (engine) transition failed",
				slog.String("id", id.String()), slog.String("error", markErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.transition_failed", "failed to approve refund", r,
			))
			return
		}
		if commitErr := tx.Commit(ctx); commitErr != nil {
			h.logger.Error("refund: approve (engine) tx commit failed",
				slog.String("id", id.String()), slog.String("error", commitErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"refund.tx_commit_failed", "failed to commit refund transaction", r,
			))
			return
		}
		h.respondDrivenRefund(w, r, id)
		return
	}

	// No other route reaches here: seller-site, unsupported and unknown
	// providers were refused above (RouteRefusal), and the engine route
	// returned. The pre-PAY-03 "pretend" branch (approved → provider_pending
	// with nothing ever calling the provider) is gone (PAY-03 review).
	h.logger.Error("refund: approve reached no refund route", slog.String("id", id.String()), slog.String("route", string(route)))
	httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
		"refund.transition_failed", "failed to approve refund", r,
	))
}

// refundNeedsManualReviewWithPI is the inner implementation of
// refundNeedsManualReview that accepts an already-fetched PaymentIntentRow.
// Called by the transactional HandleApproveRefund path (feature #361) where the
// PI row has already been locked with FOR UPDATE and passed in as pi.
func (h *Handler) refundNeedsManualReviewWithPI(ctx context.Context, refund gen.RefundRow, pi gen.PaymentIntentRow) bool {
	isPartial := refund.Amount > 0 && refund.Amount < pi.TicketAmount()
	if !isPartial || pi.CheckoutSessionID == nil || h.ticketQueries == nil {
		return false
	}
	tickets, err := h.ticketQueries.ListTicketsByCheckoutSession(ctx, *pi.CheckoutSessionID)
	if err != nil || len(tickets) == 0 {
		return false
	}
	for _, t := range tickets {
		if t.Status != "active" {
			return true
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/refunds/{id}/reject
// ─────────────────────────────────────────────────────────────────────────────

// HandleRejectRefund serves POST /v1/refunds/{id}/reject.
// Transitions the refund from 'requested' to the terminal 'rejected' state.
// Requires JWT + "refund.approve" permission.
func (h *Handler) HandleRejectRefund(w http.ResponseWriter, r *http.Request) {
	if h.refundQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund.invalid_id", "refund id must be a valid UUID", r))
		return
	}

	// Fetch current refund.
	refund, err := h.refundQueries.GetRefundByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund.not_found", "refund not found", r))
			return
		}
		h.logger.Error("refund: reject fetch failed",
			slog.String("id", id.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund.fetch_failed", "failed to retrieve refund", r))
		return
	}
	if !h.rowOrgAllowed(w, r, refund.OrgID, true, "refund.not_found", "refund not found") {
		return
	}

	// Guard: only 'requested' refunds can be rejected.
	if refund.State != "requested" {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"refund.invalid_state",
			"only refunds in 'requested' state can be rejected",
			r,
			map[string]any{"current_state": refund.State},
		))
		return
	}

	// The rejection and the return of any scan exception the refund spent
	// are one transaction under the payment's refund lock: a rejected refund
	// moved no money, and one that moved on meanwhile is not rejected.
	updated, err := h.rejectRefundTx(ctx, id, refund.PaymentIntentID)
	if err != nil {
		var moved *refundMovedOn
		if errors.As(err, &moved) {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
				"refund.invalid_state",
				"only refunds in 'requested' state can be rejected",
				r,
				map[string]any{"current_state": moved.state},
			))
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund.not_found", "refund not found", r))
			return
		}
		h.logger.Error("refund: reject transition failed",
			slog.String("id", id.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund.transition_failed", "failed to reject refund", r))
		return
	}

	h.logger.Info("refund: rejected",
		slog.String("id", id.String()),
	)

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"refund": refundFromRow(updated),
	})
}

// refundMovedOn: the refund left 'requested' between the handler's read and
// the rejection (an approval, the engine), so it was not rejected.
type refundMovedOn struct{ state string }

func (e *refundMovedOn) Error() string { return "refund is no longer requested: " + e.state }

// rejectRefundTx moves the refund to rejected and gives back, in the same
// transaction, any scan exception it spent when it was written. It takes the
// payment's refund lock (refunds.LockPayment) like every other writer, and
// rejects only a refund still 'requested': one that moved on is answered
// with *refundMovedOn and its exception stays spent.
func (h *Handler) rejectRefundTx(ctx context.Context, id uuid.UUID, paymentIntentID *uuid.UUID) (gen.RefundRow, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.RefundRow{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if paymentIntentID != nil {
		if err := refunds.LockPayment(ctx, tx, *paymentIntentID); err != nil {
			return gen.RefundRow{}, err
		}
	}
	txq := h.refundQueries.WithTx(tx)
	updated, err := txq.RejectRequestedRefund(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		cur, gerr := txq.GetRefundByID(ctx, id)
		if gerr != nil {
			return gen.RefundRow{}, gerr
		}
		return gen.RefundRow{}, &refundMovedOn{state: cur.State}
	}
	if err != nil {
		return gen.RefundRow{}, err
	}
	if err := refunds.ReleaseScanExceptionsTx(ctx, tx, id, false); err != nil {
		return gen.RefundRow{}, err
	}
	return updated, tx.Commit(ctx)
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/refunds/webhook
// ─────────────────────────────────────────────────────────────────────────────

// refundWebhookRequest is the normalized body for POST /v1/refunds/webhook.
type refundWebhookRequest struct {
	// ProviderRefundID identifies the refund at the provider side (e.g. Stripe's re_… string).
	ProviderRefundID string `json:"provider_refund_id"`
	// EventType is the provider event type string.
	EventType string `json:"event_type"`
	// TargetState is the desired new state to transition to. The webhook handler
	// maps EventType → TargetState automatically, but callers may override by
	// supplying this field directly (mock provider tests).
	TargetState string `json:"target_state"`
	// RefundID is the arena refund UUID — required for webhook lookup since we
	// need to map provider_refund_id back to a refund row.
	RefundID string `json:"refund_id"`
	// FailureReason is set when the refund fails.
	FailureReason *string `json:"failure_reason"`
	// EventPayload is the raw provider webhook payload (stored for audit).
	EventPayload json.RawMessage `json:"event_payload"`
}

// refundWebhookEventTypeToState maps normalized provider event types to refund states.
// "charge.refund.updated" (Stripe) is an UPDATE, not a success: Stripe sends it
// for a refund that went pending (no balance), failed or was cancelled too, so
// its target is read from the refund's own status in the payload
// (refundUpdatedTarget); the "succeeded" here is only what that status must say.
var refundWebhookEventTypeToState = map[string]string{
	"charge.refund.updated": "succeeded", // only when the payload says status=succeeded
	"refund.succeeded":      "succeeded",
	"refund.failed":         "failed",
	"refund.manual_review":  "manual_review",
	// Test shorthands
	"mock.refund.succeeded":     "succeeded",
	"mock.refund.failed":        "failed",
	"mock.refund.manual_review": "manual_review",
}

// RefundWebhookEventTypeToState is the exported alias of refundWebhookEventTypeToState
// for use by the httpserver shim layer (refunds_138_test.go in package httpserver
// inspects this map via checkout_shims.go).
var RefundWebhookEventTypeToState = refundWebhookEventTypeToState

// HandleRefundWebhook serves POST /v1/refunds/webhook.
//
// This endpoint is intentionally unauthenticated via JWT — payment providers
// deliver webhooks from their own infrastructure. Authentication is performed
// via the Stripe-Signature HMAC before the body is parsed or any database
// state is mutated.
//
// Idempotency: each (provider_refund_id, event_type) is recorded in
// refund_events with a UNIQUE constraint. Duplicate deliveries return 204.
//
// Ticket revocation: when a refund succeeds, all active tickets for the linked
// checkout session are cancelled via CancelTicketsByCheckoutSession.
func (h *Handler) HandleRefundWebhook(w http.ResponseWriter, r *http.Request) {
	// Read body first so the HMAC can be verified over the raw bytes.
	// The body is intentionally read BEFORE the DB nil guard so that forged
	// requests are rejected with 401 without leaking service availability.
	body, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.empty_body", "request body is required", r))
		return
	}

	// Verify provider HMAC signature before processing the body. This prevents
	// forged refund events that could cancel legitimate tickets.
	// Returns nil in dev/mock mode (no secrets); production requires a secret.
	signer, sigErr := h.verifyLegacyWebhookSigner(r, body, legacyWebhookRefund)
	if sigErr != nil {
		if h.logger != nil {
			h.logger.Warn("refund_webhook: invalid signature; rejecting request",
				slog.String("error", sigErr.Error()),
				slog.String("remote_addr", r.RemoteAddr),
			)
		}
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"webhook.invalid_signature", "webhook signature verification failed", r,
		))
		return
	}

	if h.refundQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	var req refundWebhookRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.invalid_json", "request body is not valid JSON", r))
		return
	}

	if req.ProviderRefundID == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.missing_provider_refund_id", "provider_refund_id is required", r))
		return
	}
	if req.EventType == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.missing_event_type", "event_type is required", r))
		return
	}
	if req.RefundID == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.missing_refund_id", "refund_id is required", r))
		return
	}

	// Parse refund_id.
	refundID, err := uuid.Parse(req.RefundID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("refund_webhook.invalid_refund_id", "refund_id must be a valid UUID", r))
		return
	}

	// Resolve target state.
	targetState := req.TargetState
	if targetState == "" {
		mapped, ok := refundWebhookEventTypeToState[req.EventType]
		if !ok {
			// Unknown event type — acknowledge without processing.
			httputil.WriteJSON(w, http.StatusOK, map[string]any{
				"acknowledged": true,
				"event_type":   req.EventType,
				"processed":    false,
				"reason":       "unknown event type; no state transition performed",
			})
			return
		}
		targetState = mapped
		if req.EventType == "charge.refund.updated" {
			target, known := refundUpdatedTarget(req.EventPayload)
			if !known {
				// Pending, requires_action, or no status at all: nothing has
				// happened to the money yet.
				httputil.WriteJSON(w, http.StatusOK, map[string]any{
					"acknowledged": true,
					"event_type":   req.EventType,
					"processed":    false,
					"reason":       "the refund is not finished at the provider; no state transition performed",
				})
				return
			}
			targetState = target
		}
	}

	// Look up the refund by ID.
	refund, err := h.refundQueries.GetRefundByID(ctx, refundID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund_webhook.refund_not_found", "no refund found for refund_id", r))
			return
		}
		h.logger.Error("refund_webhook: refund lookup failed",
			slog.String("refund_id", refundID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund_webhook.lookup_failed", "failed to locate refund", r))
		return
	}

	// A delivery verified with an organization's own secret moves only a
	// refund of that organization. Answered like a missing refund, so the
	// answer does not tell whether the id exists.
	if signer.OrgID != nil && refund.OrgID != *signer.OrgID {
		h.logger.Warn("refund_webhook: refund belongs to a different organization than the secret that verified the delivery",
			slog.String("refund_id", refundID.String()),
			slog.String("signer_org_id", signer.OrgID.String()),
		)
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("refund_webhook.refund_not_found", "no refund found for refund_id", r))
		return
	}

	// The secret speaks only for payments of its configuration's mode.
	if refund.PaymentIntentID != nil {
		speaks, err := h.configSpeaksFor(ctx, h.refundQueries, webhookRoute{SignerConfigID: signer.ConfigID}, *refund.PaymentIntentID)
		if err != nil {
			h.logger.Error("refund_webhook: reading the mode of a payment failed", slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund_webhook.lookup_failed", "failed to locate refund", r))
			return
		}
		if !speaks {
			h.writeNotOurPayment(w, r, req.EventType, webhookOutcomeRejected)
			return
		}
	}

	// A refund the engine drives (refunds.provider set, PAY-03) is never
	// moved by this legacy route: its state follows the provider's answer
	// and the sweep, and a webhook flipping it to failed would free its
	// ticket for a second refund. Acknowledge, write nothing (review M3).
	var engineRow, shopRow bool
	if err := h.refundQueries.DB().QueryRow(ctx,
		`SELECT provider IS NOT NULL, shop_order_id IS NOT NULL FROM refunds WHERE id = $1`, refund.ID).Scan(&engineRow, &shopRow); err != nil {
		h.logger.Error("refund_webhook: engine check failed",
			slog.String("refund_id", refundID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("refund_webhook.lookup_failed", "failed to locate refund", r))
		return
	}
	if engineRow {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "refund is driven by the refund engine; this route does not change it",
		})
		return
	}

	var eventPayload []byte
	if req.EventPayload != nil {
		eventPayload, _ = json.Marshal(req.EventPayload)
	}
	res, err := h.applyInboundRefundEvent(ctx, req, refund, shopRow, targetState, eventPayload)
	if err != nil {
		// Nothing of the event is kept, so the provider's next delivery
		// repeats it as a whole.
		h.logger.Error("refund_webhook: applying the event failed; nothing was changed",
			slog.String("id", refund.ID.String()),
			slog.String("provider_refund_id", req.ProviderRefundID),
			slog.String("event_type", req.EventType),
			slog.String("target_state", targetState),
			slog.String("error", err.Error()),
		)
		code, message := "refund_webhook.state_update_failed", "failed to update refund state"
		if errors.Is(err, errRefundEventRecord) {
			code, message = "refund_webhook.event_record_failed", "failed to record webhook event"
		}
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(code, message, r))
		return
	}
	switch {
	case res.duplicate:
		// Duplicate event delivery — already processed.
		h.logger.Info("refund_webhook: duplicate event; skipping",
			slog.String("provider_refund_id", req.ProviderRefundID),
			slog.String("event_type", req.EventType),
		)
		w.WriteHeader(http.StatusNoContent)
		return
	case res.refused != "":
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       res.refused,
		})
		return
	}

	h.logger.Info("refund_webhook: state transitioned",
		slog.String("id", refund.ID.String()),
		slog.String("provider_refund_id", req.ProviderRefundID),
		slog.String("event_type", req.EventType),
		slog.String("to", res.updated.State),
	)
	h.publishInboundRefund(ctx, res)

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"acknowledged": true,
		"event_type":   req.EventType,
		"processed":    true,
		"refund":       refundFromRow(res.updated),
	})
}

// errRefundEventRecord marks a failure to write the refund_events row.
var errRefundEventRecord = errors.New("record the refund event")

// inboundRefund is what one event of the old refund webhook changed.
type inboundRefund struct {
	duplicate bool
	// refused is why the event moved nothing, "" when it did.
	refused string
	updated gen.RefundRow
	// checkoutID is set when the refund concerned the tickets of a checkout:
	// in full (cancelled, kept) or in part (held).
	checkoutID *uuid.UUID
	full       bool
	cancelled  []gen.TicketRow
	kept       int
	held       int64
}

// applyInboundRefundEvent records the event, moves the refund and applies the
// AB-49 inbound-refund semantics to the linked order, all in ONE transaction
// under the refund lock of the checkout's payments: a failure (the scan state
// of a ticket could not be read, say) keeps nothing, and the redelivery
// repeats it. It never overlaps with the ticket issuance of the same payment.
//
// A refund initiated directly at the provider is ORDER-level:
//   - FULL amount → cancel every active ticket of the order that was not used
//     at the gate AND release its seat / GA unit, restore capacity and revoke
//     barcodes; a used ticket stays valid, on review hold;
//   - PARTIAL amount → auto-cancel NOTHING. The platform cannot know which
//     tickets the organizer meant — flag the order's tickets for human review
//     and escalate loudly (owner decision 2026-08-01: the hold flags, never
//     blocks admission).
func (h *Handler) applyInboundRefundEvent(ctx context.Context, req refundWebhookRequest, refund gen.RefundRow, shopRow bool, targetState string, eventPayload []byte) (inboundRefund, error) {
	var out inboundRefund
	if h.pool == nil {
		// A server without a pool (unit tests) moves the refund only.
		return out, moveInboundRefund(ctx, h.refundQueries, req, refund, targetState, eventPayload, &out)
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := h.refundQueries.WithTx(tx)
	if refund.PaymentIntentID != nil {
		if err := refunds.LockPaymentGroupTx(ctx, tx, *refund.PaymentIntentID); err != nil {
			return out, err
		}
		if refund, err = q.GetRefundByID(ctx, refund.ID); err != nil {
			return out, err
		}
	}
	if err := moveInboundRefund(ctx, q, req, refund, targetState, eventPayload, &out); err != nil {
		return out, err
	}
	// A shop-order refund returns goods money: it never cancels or holds the
	// tickets of the same payment.
	if out.updated.State == "succeeded" && out.updated.PaymentIntentID != nil && !shopRow && h.ticketQueries != nil {
		pi, err := q.GetPaymentIntentByID(ctx, *out.updated.PaymentIntentID)
		if err != nil {
			return out, fmt.Errorf("payment of the refund: %w", err)
		}
		if pi.CheckoutSessionID != nil {
			if err := h.applyInboundRefundToTicketsTx(ctx, tx, pi, &out); err != nil {
				return out, err
			}
		}
	}
	if out.updated.State == "succeeded" && out.updated.PaymentIntentID != nil {
		// With a lost dispute it may have been the last of the payment.
		if err := refunds.QueueLossCheckTx(ctx, tx, *out.updated.PaymentIntentID); err != nil {
			return out, fmt.Errorf("lost dispute check: %w", err)
		}
	}
	return out, tx.Commit(ctx)
}

// moveInboundRefund records the event (ON CONFLICT DO NOTHING) and applies the
// state transition when it is valid.
func moveInboundRefund(ctx context.Context, q *gen.Queries, req refundWebhookRequest, refund gen.RefundRow, targetState string, eventPayload []byte, out *inboundRefund) error {
	_, err := q.InsertRefundEvent(ctx, refund.ID, req.ProviderRefundID, req.EventType, eventPayload, &targetState)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		out.duplicate = true
		return nil
	case err != nil:
		return errors.Join(errRefundEventRecord, err)
	case isTerminalRefundState(refund.State):
		out.refused = "refund is already in a terminal state"
		return nil
	case !validRefundTransitions[refund.State][targetState]:
		out.refused = "state transition not valid from current state"
		return nil
	}
	out.updated, err = q.UpdateRefundState(ctx, refund.ID, targetState, &req.ProviderRefundID, req.FailureReason)
	return err
}

// applyInboundRefundToTicketsTx is the ticket side of applyInboundRefundEvent.
func (h *Handler) applyInboundRefundToTicketsTx(ctx context.Context, tx pgx.Tx, pi gen.PaymentIntentRow, out *inboundRefund) error {
	other, err := refunds.PaidByAnotherPaymentTx(ctx, tx, pi.ID)
	if err != nil || other {
		return err // another payment completed the checkout: this one bought none of its tickets
	}
	refund, checkoutID := out.updated, *pi.CheckoutSessionID
	hold := func(reason string) error {
		out.checkoutID = &checkoutID
		out.held, err = h.ticketQueries.WithTx(tx).SetTicketsReviewHoldByCheckoutSession(ctx, checkoutID, reason)
		return err
	}
	if refund.Amount < pi.TicketAmount() {
		return hold("partial inbound refund " + refund.ID.String() +
			" (" + strconv.FormatInt(refund.Amount, 10) + " " + refund.Currency +
			") — attribute to specific tickets")
	}
	// Of several payments another one may still pay a part of the tickets.
	money, several, err := refunds.PaymentCheckoutMoneyTx(ctx, tx, pi.ID, &checkoutID)
	if err != nil {
		return err
	}
	if several && !money.AllReturned {
		if len(money.Unallocated) == 0 {
			return nil // what is back of the other payment names its tickets
		}
		return hold(money.HoldReason())
	}
	out.checkoutID, out.full = &checkoutID, true
	if out.cancelled, out.kept, err = h.cancelCheckoutTicketsTx(ctx, tx, refund, checkoutID); err != nil {
		return err
	}
	if h.refundEngine == nil {
		return nil
	}
	return h.refundEngine.ProjectRefundTx(ctx, tx, refund.ID)
}

// publishInboundRefund logs and publishes what applyInboundRefundEvent
// committed: the Bil24-compatible scanner refund event (feature #143) and one
// v1.ticket.refunded per cancelled ticket (feature S-1). Best-effort and
// deliberately AFTER the commit: this webhook answers 200 and a replay does
// nothing, and an event failure must never roll back the cancellation and
// leave refunded tickets admitting. A used ticket that was kept is not
// announced.
func (h *Handler) publishInboundRefund(ctx context.Context, res inboundRefund) {
	if res.checkoutID == nil {
		return
	}
	refund, checkoutID := res.updated, res.checkoutID.String()
	if !res.full {
		// ERROR level deliberately: this REQUIRES operator attention (the
		// escalation channel of record until AB-50 wires notifications).
		h.logger.Error("refund_webhook: PARTIAL inbound refund — tickets placed under review hold, operator must attribute it",
			slog.String("refund_id", refund.ID.String()),
			slog.String("checkout_session_id", checkoutID),
			slog.Int64("refund_amount", refund.Amount),
			slog.String("currency", refund.Currency),
			slog.Int64("tickets_on_hold", res.held),
		)
		return
	}
	h.logger.Info("refund_webhook: tickets cancelled + inventory released on full refund",
		slog.String("refund_id", refund.ID.String()),
		slog.String("checkout_session_id", checkoutID),
		slog.Int("cancelled_count", len(res.cancelled)),
		slog.Int("kept_used_count", res.kept),
	)
	if h.publishRefunded != nil && (len(res.cancelled) > 0 || res.kept == 0) {
		h.publishRefunded(ctx, checkoutID, refund.ID.String(), refund.Currency, refund.Amount)
	}
	if len(res.cancelled) > 0 && h.publishRefundedV1 != nil {
		ticketIDs := make([]string, 0, len(res.cancelled))
		for _, t := range res.cancelled {
			ticketIDs = append(ticketIDs, t.ID.String())
		}
		h.publishRefundedV1(ctx, ticketIDs, checkoutID, refund.ID.String(), refund.Currency, refund.Amount)
	}
}

// refundUpdatedTarget reads the refund's status from a Stripe
// charge.refund.updated payload (a whole event, its data.object, or a bare
// refund object): "succeeded" for a refund that succeeded, "failed" for one
// that failed or was cancelled (Stripe cancels a refund it held 45 days for
// lack of balance). known is false for any other status (pending,
// requires_action) and for a payload without one: such an update must never
// mark the refund succeeded.
func refundUpdatedTarget(payload json.RawMessage) (target string, known bool) {
	if len(payload) == 0 {
		return "", false
	}
	var p struct {
		Status string `json:"status"`
		Data   struct {
			Object struct {
				Status string `json:"status"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", false
	}
	status := p.Data.Object.Status
	if status == "" {
		status = p.Status
	}
	switch status {
	case "succeeded":
		return "succeeded", true
	case "failed", "canceled":
		return "failed", true
	default:
		return "", false
	}
}
