// payment_intents.go implements the payment intent state machine HTTP API (feature #137).
//
// A payment intent wraps a provider payment operation into a stateful object
// that tracks the full lifecycle including SCA/3DS challenges.
//
// State machine:
//
//	created → requires_action|processing
//	requires_action → processing|failed
//	processing → authorized|succeeded|failed|manual_review
//	authorized → succeeded|failed
//	manual_review → succeeded|failed
//	succeeded|failed → (terminal)
//
// Endpoints:
//
//	POST /v1/payment-intents            — create intent (payment_intent.create)
//	GET  /v1/payment-intents/{id}       — read intent   (payment_intent.read)
//	POST /v1/payment-intents/{id}/transition — advance state (payment_intent.update)
//	POST /v1/payment-intents/webhook    — provider webhook (no JWT auth)
//
// Webhook idempotency: the webhook endpoint records each (provider_payment_id,
// event_type) pair in payment_intent_events. Duplicate deliveries from the
// provider return 204 without reprocessing.
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentreceipts"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// queueReceiptArchive queues payment.receipt_archive for a payment that has
// just succeeded, inside its own SAVEPOINT of the webhook transaction.
func (h *Handler) queueReceiptArchive(ctx context.Context, tx pgx.Tx, paymentIntentID uuid.UUID, provider string, configID *uuid.UUID) {
	if !paymentreceipts.Archivable(provider) {
		return
	}
	sp, err := tx.Begin(ctx)
	if err == nil {
		if err = paymentreceipts.EnqueueTx(ctx, sp, paymentIntentID, provider, configID); err != nil {
			_ = sp.Rollback(ctx)
		} else {
			err = sp.Commit(ctx)
		}
	}
	if err != nil {
		h.logger.Warn("webhook: receipt archive not queued",
			slog.String("payment_intent_id", paymentIntentID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// queueReceiptArchiveAfterTransition queues the archive of a payment an
// operator moved to succeeded by hand (POST .../transition): such a payment
// was usually parked for review, which makes its receipt the most likely
// evidence of a dispute. It runs in its own short transaction after the
// transition, best effort.
func (h *Handler) queueReceiptArchiveAfterTransition(ctx context.Context, from string, updated gen.PaymentIntentRow) {
	if h.pool == nil || updated.State != "succeeded" || from == "succeeded" || !paymentreceipts.Archivable(updated.Provider) {
		return
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err == nil {
		h.queueReceiptArchive(ctx, tx, updated.ID, updated.Provider, nil)
		err = tx.Commit(ctx)
	}
	if err != nil {
		h.logger.Warn("payment_intent: receipt archive not queued",
			slog.String("payment_intent_id", updated.ID.String()),
			slog.String("error", err.Error()),
		)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// State transition table
// ─────────────────────────────────────────────────────────────────────────────

// validPaymentIntentTransitions defines the valid state transitions for the
// payment intent state machine. Terminal states (succeeded, failed) map to
// empty sets — no further transitions are allowed.
var validPaymentIntentTransitions = map[string]map[string]bool{
	"created": {
		"requires_action": true,
		"processing":      true,
	},
	"requires_action": {
		"processing": true,
		"failed":     true,
	},
	"processing": {
		"authorized":    true,
		"succeeded":     true,
		"failed":        true,
		"manual_review": true,
	},
	"authorized": {
		"succeeded": true,
		"failed":    true,
	},
	"manual_review": {
		"succeeded": true,
		"failed":    true,
	},
	"succeeded": {},
	"failed":    {},
}

// ValidPaymentIntentTransitions is the exported form of validPaymentIntentTransitions,
// for use by the httpserver shim layer (payment_intents_137_test.go and
// openapi_payment_intents_271_test.go reference validPaymentIntentTransitions from
// package httpserver via checkout_shims.go).
var ValidPaymentIntentTransitions = validPaymentIntentTransitions

// isTerminalPaymentIntentState returns true for states that admit no further
// transitions (succeeded and failed).
func isTerminalPaymentIntentState(state string) bool {
	_, exists := validPaymentIntentTransitions[state]
	return exists && len(validPaymentIntentTransitions[state]) == 0
}

// IsTerminalPaymentIntentState is the exported form of isTerminalPaymentIntentState,
// for use by the httpserver shim layer (payment_intents_137_test.go references
// isTerminalPaymentIntentState from package httpserver via checkout_shims.go).
func IsTerminalPaymentIntentState(state string) bool {
	return isTerminalPaymentIntentState(state)
}

// validWebhookTransitions is the transition table used ONLY by
// HandlePaymentIntentWebhook (the unauthenticated provider callback). It is
// strictly more permissive than validPaymentIntentTransitions for the
// non-terminal source states: a real provider (Stripe in particular)
// routinely delivers `succeeded` / `failed` / `authorized` directly from
// `created` or `requires_action` without an intermediate `processing` event
// ever reaching us. Before this table existed, such a webhook was answered
// 200 `processed:false` ("state transition not valid from current state")
// and the payment was silently dropped — the order stayed unpaid and no
// tickets were issued despite money having been captured.
//
// The authenticated POST /v1/payment-intents/{id}/transition endpoint keeps
// enforcing the strict validPaymentIntentTransitions chain unchanged — this
// table widens ONLY what the webhook will accept. Terminal states
// (succeeded, failed) still admit no further transitions from either table.
//
// Note on the audit trail: payment_intent_events records exactly one row per
// delivered event (keyed by (provider_payment_id, event_type)) carrying the
// event's own target_state; it is not a hop-by-hop state history table, so a
// webhook-driven created→succeeded jump does not need (and does not write) a
// synthetic intermediate `processing` row.
var validWebhookTransitions = map[string]map[string]bool{
	"created": {
		"requires_action": true,
		"processing":      true,
		"succeeded":       true,
		"authorized":      true,
		"failed":          true,
		// A paid event whose amount or currency disagrees with the intent
		// (payment_amount_guard.go).
		"manual_review": true,
	},
	"requires_action": {
		"processing":    true,
		"succeeded":     true,
		"authorized":    true,
		"failed":        true,
		"manual_review": true,
	},
	"processing": {
		"authorized":    true,
		"succeeded":     true,
		"failed":        true,
		"manual_review": true,
	},
	"authorized": {
		"succeeded": true,
		"failed":    true,
		// A paid event whose money the provider already refunded
		// (refunds.TakeEarlyRefundTx, money-checks 2026-12, D2) is parked.
		"manual_review": true,
	},
	"manual_review": {
		"succeeded": true,
		"failed":    true,
	},
	"succeeded": {},
	// A paid event for an intent an earlier event failed (Stripe does not
	// guarantee event order) parks it for an operator instead of being
	// dropped: the money is captured (money-checks 2026-12, D3). Only the
	// webhook table allows it; the strict one keeps failed terminal.
	"failed": {
		"manual_review": true,
	},
}

// ValidWebhookTransitions is the exported form of validWebhookTransitions,
// for use by the httpserver shim layer and tests.
var ValidWebhookTransitions = validWebhookTransitions

// validWebhookTransition reports whether target is reachable from current
// via a webhook-delivered event. Used ONLY by HandlePaymentIntentWebhook.
func validWebhookTransition(current, target string) bool {
	targets, ok := validWebhookTransitions[current]
	return ok && targets[target]
}

// ─────────────────────────────────────────────────────────────────────────────
// Response type
// ─────────────────────────────────────────────────────────────────────────────

// paymentIntentResponse is the JSON representation of a payment_intents row.
type paymentIntentResponse struct {
	ID                string  `json:"id"`
	CheckoutSessionID *string `json:"checkout_session_id"`
	OrgID             string  `json:"org_id"`
	Provider          string  `json:"provider"`
	ProviderPaymentID *string `json:"provider_payment_id"`
	Amount            int64   `json:"amount"`
	Currency          string  `json:"currency"`
	State             string  `json:"state"`
	ScaRedirectURL    *string `json:"sca_redirect_url"`
	ClientSecret      *string `json:"client_secret"`
	FailureCode       *string `json:"failure_code"`
	FailureMessage    *string `json:"failure_message"`
	AuthorizedAt      *string `json:"authorized_at"`
	SucceededAt       *string `json:"succeeded_at"`
	FailedAt          *string `json:"failed_at"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
}

// paymentIntentFromRow converts a PaymentIntentRow to a paymentIntentResponse.
func paymentIntentFromRow(pi gen.PaymentIntentRow) paymentIntentResponse {
	resp := paymentIntentResponse{
		ID:                pi.ID.String(),
		OrgID:             pi.OrgID.String(),
		Provider:          pi.Provider,
		ProviderPaymentID: pi.ProviderPaymentID,
		Amount:            pi.Amount,
		Currency:          pi.Currency,
		State:             pi.State,
		ScaRedirectURL:    pi.ScaRedirectURL,
		ClientSecret:      pi.ClientSecret,
		FailureCode:       pi.FailureCode,
		FailureMessage:    pi.FailureMessage,
		CreatedAt:         pi.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:         pi.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if pi.CheckoutSessionID != nil {
		s := pi.CheckoutSessionID.String()
		resp.CheckoutSessionID = &s
	}
	if pi.AuthorizedAt != nil {
		s := pi.AuthorizedAt.UTC().Format(time.RFC3339)
		resp.AuthorizedAt = &s
	}
	if pi.SucceededAt != nil {
		s := pi.SucceededAt.UTC().Format(time.RFC3339)
		resp.SucceededAt = &s
	}
	if pi.FailedAt != nil {
		s := pi.FailedAt.UTC().Format(time.RFC3339)
		resp.FailedAt = &s
	}
	return resp
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/payment-intents
// ─────────────────────────────────────────────────────────────────────────────

// createPaymentIntentRequest is the request body for POST /v1/payment-intents.
type createPaymentIntentRequest struct {
	CheckoutSessionID *string `json:"checkout_session_id"` // optional
	OrgID             string  `json:"org_id"`
	Provider          string  `json:"provider"`
	ProviderPaymentID *string `json:"provider_payment_id"` // optional; may be set later
	Amount            int64   `json:"amount"`
	Currency          string  `json:"currency"`
	// InitialState defaults to "created". Pass "requires_action" to create an
	// intent that immediately requires an SCA challenge (e.g. Stripe's 3DS).
	InitialState   string  `json:"initial_state"`
	ScaRedirectURL *string `json:"sca_redirect_url"` // optional; set for requires_action
	ClientSecret   *string `json:"client_secret"`    // optional; for SDK-based SCA
}

// HandleCreatePaymentIntent serves POST /v1/payment-intents.
// Creates a new payment intent linked to an optional checkout session.
// Requires JWT + "payment_intent.create" permission.
func (h *Handler) HandleCreatePaymentIntent(w http.ResponseWriter, r *http.Request) {
	if h.paymentIntentQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.empty_body", "request body is required", r))
		return
	}

	var req createPaymentIntentRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.invalid_json", "request body is not valid JSON", r))
		return
	}

	// Validate required fields.
	orgID, err := uuid.Parse(req.OrgID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.invalid_org_id", "org_id must be a valid UUID", r,
			map[string]any{"field": "org_id"},
		))
		return
	}
	if req.Provider == "" && req.CheckoutSessionID == nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.missing_provider", "provider is required", r,
			map[string]any{"field": "provider"},
		))
		return
	}
	if req.Amount < 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.invalid_amount", "amount must be a non-negative integer", r,
			map[string]any{"field": "amount"},
		))
		return
	}
	if req.Currency == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.missing_currency", "currency is required", r,
			map[string]any{"field": "currency"},
		))
		return
	}

	// Validate initial state when provided.
	if req.InitialState != "" {
		if _, ok := validPaymentIntentTransitions[req.InitialState]; !ok {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"payment_intent.invalid_initial_state",
				"initial_state must be one of: created, requires_action, processing",
				r,
				map[string]any{"field": "initial_state"},
			))
			return
		}
		// Only non-terminal initial states are valid for creation.
		if isTerminalPaymentIntentState(req.InitialState) {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"payment_intent.invalid_initial_state",
				"cannot create a payment intent in a terminal state",
				r,
				map[string]any{"field": "initial_state"},
			))
			return
		}
	}

	// Validate optional checkout_session_id.
	var checkoutSessionID *uuid.UUID
	if req.CheckoutSessionID != nil {
		parsed, err := uuid.Parse(*req.CheckoutSessionID)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"payment_intent.invalid_checkout_session_id",
				"checkout_session_id must be a valid UUID when provided", r,
				map[string]any{"field": "checkout_session_id"},
			))
			return
		}
		checkoutSessionID = &parsed
	}

	// The caller may only open a payment of its own organization (PAY-00).
	// After the body validation, so a malformed request still answers 400,
	// and before any row is read or written.
	if !h.rowOrgAllowed(w, r, orgID, true, "payment_intent.org_not_found", "organization not found") {
		return
	}

	// AB-41: the client does not choose the provider. With a checkout
	// session the sales channel decides WHICH provider; a contradicting
	// client value is rejected. Either way the org must hold an active,
	// configured payment_provider_configs row for it — never a silent
	// fall-through to a default.
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if checkoutSessionID != nil && h.checkoutQueries != nil {
		cs, csErr := h.checkoutQueries.GetCheckoutSessionByID(ctx, *checkoutSessionID)
		if csErr != nil {
			if errors.Is(csErr, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
					"payment_intent.checkout_not_found", "checkout session not found", r,
				))
				return
			}
			h.logger.Error("payment_intent: checkout lookup failed", slog.String("error", csErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"payment_intent.create_failed", "failed to load checkout session", r,
			))
			return
		}
		if cs.OrgID != orgID {
			httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope(
				"payment_intent.checkout_org_mismatch", "checkout session belongs to another organization", r,
			))
			return
		}
		channelProvider, chErr := h.channelProviderForCheckout(ctx, cs)
		if chErr != nil {
			h.logger.Error("payment_intent: channel lookup failed", slog.String("error", chErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"payment_intent.create_failed", "failed to resolve the sales channel provider", r,
			))
			return
		}
		if provider != "" && provider != strings.ToLower(channelProvider) {
			httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
				ErrCodeProviderMismatch,
				"provider does not match the checkout session's sales channel", r,
				map[string]any{"requested": provider, "channel_provider": channelProvider},
			))
			return
		}
		provider = strings.ToLower(channelProvider)
	}
	if h.orgQueries != nil {
		if _, cfgErr := ResolveProviderConfig(ctx, h.orgQueries, orgID, provider); cfgErr != nil {
			httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
				cfgErr.Code, cfgErr.Message, r, cfgErr.Details,
			))
			return
		}
	}

	pi, err := h.paymentIntentQueries.InsertPaymentIntent(ctx,
		checkoutSessionID, orgID, provider, req.ProviderPaymentID,
		req.Amount, req.Currency, req.InitialState,
		req.ScaRedirectURL, req.ClientSecret,
	)
	if err != nil {
		h.logger.Error("payment_intent: create failed",
			slog.String("org_id", orgID.String()),
			slog.String("provider", req.Provider),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"payment_intent.create_failed", "failed to create payment intent", r,
		))
		return
	}

	h.logger.Info("payment_intent: created",
		slog.String("id", pi.ID.String()),
		slog.String("provider", pi.Provider),
		slog.String("state", pi.State),
		slog.Int64("amount", pi.Amount),
	)

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"payment_intent": paymentIntentFromRow(pi),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/payment-intents/{id}
// ─────────────────────────────────────────────────────────────────────────────

// HandleGetPaymentIntent serves GET /v1/payment-intents/{id}.
// Returns the current state of a payment intent.
// Requires JWT + "payment_intent.read" permission.
func (h *Handler) HandleGetPaymentIntent(w http.ResponseWriter, r *http.Request) {
	if h.paymentIntentQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.invalid_id", "payment intent id must be a valid UUID", r))
		return
	}

	pi, err := h.paymentIntentQueries.GetPaymentIntentByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("payment_intent.not_found", "payment intent not found", r))
			return
		}
		h.logger.Error("payment_intent: get failed",
			slog.String("id", id.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.get_failed", "failed to retrieve payment intent", r))
		return
	}
	if !h.rowOrgAllowed(w, r, pi.OrgID, false, "payment_intent.not_found", "payment intent not found") {
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"payment_intent": paymentIntentFromRow(pi),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/payment-intents/{id}/transition
// ─────────────────────────────────────────────────────────────────────────────

// transitionPaymentIntentRequest is the request body for POST /v1/payment-intents/{id}/transition.
type transitionPaymentIntentRequest struct {
	// State is the target state (required).
	State string `json:"state"`
	// ScaRedirectURL is the 3DS redirect URL (set when transitioning to requires_action).
	ScaRedirectURL *string `json:"sca_redirect_url"`
	// ClientSecret is the provider's client secret (set when transitioning to requires_action).
	ClientSecret *string `json:"client_secret"`
	// FailureCode is a structured error code (set when transitioning to failed).
	FailureCode *string `json:"failure_code"`
	// FailureMessage is a human-readable error message (set when transitioning to failed).
	FailureMessage *string `json:"failure_message"`
	// ProviderPaymentID can be set on the first callback if not known at creation time.
	ProviderPaymentID *string `json:"provider_payment_id"`
}

// HandleTransitionPaymentIntent serves POST /v1/payment-intents/{id}/transition.
// Validates the requested state transition against the state machine, then
// persists the new state.
// Returns 409 when the transition is not valid from the current state.
// Returns 409 when the intent is already in a terminal state.
// Requires JWT + "payment_intent.update" permission.
func (h *Handler) HandleTransitionPaymentIntent(w http.ResponseWriter, r *http.Request) {
	if h.paymentIntentQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.invalid_id", "payment intent id must be a valid UUID", r))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.empty_body", "request body is required", r))
		return
	}

	var req transitionPaymentIntentRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("payment_intent.invalid_json", "request body is not valid JSON", r))
		return
	}

	if req.State == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.missing_state", "state is required", r,
			map[string]any{"field": "state"},
		))
		return
	}

	// Fetch current state to validate the transition.
	current, err := h.paymentIntentQueries.GetPaymentIntentByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("payment_intent.not_found", "payment intent not found", r))
			return
		}
		h.logger.Error("payment_intent: transition fetch failed",
			slog.String("id", id.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.fetch_failed", "failed to retrieve payment intent", r))
		return
	}
	if !h.rowOrgAllowed(w, r, current.OrgID, true, "payment_intent.not_found", "payment intent not found") {
		return
	}

	if current.CheckoutSessionID != nil && (req.State == "succeeded" || req.State == "failed") &&
		(current.State == "manual_review" || current.State == req.State) {
		updated, changed, decisionErr := h.transitionLinkedPurchase(ctx, id, req.State)
		switch {
		case errors.Is(decisionErr, errNotLinkedPurchase) && updated.State == current.State:
			// Keep the ordinary transition and terminal guard below.
		case errors.Is(decisionErr, errLinkedDecisionConflict), errors.Is(decisionErr, errNotLinkedPurchase):
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope("payment_intent.invalid_transition", "check the linked purchase before deciding", r))
			return
		case decisionErr != nil:
			h.logger.Error("linked purchase decision failed", slog.String("id", id.String()), slog.Any("error", decisionErr))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.transition_failed", "failed to transition payment intent", r))
			return
		default:
			if changed {
				h.queueReceiptArchiveAfterTransition(ctx, "manual_review", updated)
			}
			httputil.WriteJSON(w, http.StatusOK, map[string]any{"payment_intent": paymentIntentFromRow(updated)})
			return
		}
	}

	// Guard: reject transitions from terminal states.
	if isTerminalPaymentIntentState(current.State) {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.terminal_state",
			"payment intent is in a terminal state and cannot be transitioned",
			r,
			map[string]any{
				"current_state":   current.State,
				"requested_state": req.State,
			},
		))
		return
	}

	// Guard: validate the transition.
	validTargets, ok := validPaymentIntentTransitions[current.State]
	if !ok || !validTargets[req.State] {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.invalid_transition",
			"requested state transition is not valid from the current state",
			r,
			map[string]any{
				"current_state":   current.State,
				"requested_state": req.State,
			},
		))
		return
	}

	// Validate SCA fields when transitioning to requires_action.
	if req.State == "requires_action" && req.ScaRedirectURL == nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"payment_intent.missing_sca_redirect_url",
			"sca_redirect_url is required when transitioning to requires_action",
			r,
			map[string]any{"field": "sca_redirect_url"},
		))
		return
	}

	// Persist the transition. A payment of a shop order (no checkout session)
	// advances the order on the same transaction, exactly as the provider's
	// webhook does (SB-04): an operator who settles a payment parked in
	// manual_review as succeeded or failed must not leave the order behind.
	var updated gen.PaymentIntentRow
	if h.shopPayments != nil && current.CheckoutSessionID == nil {
		updated, err = h.transitionShopPayment(ctx, id, current, req)
	} else {
		updated, err = h.paymentIntentQueries.UpdatePaymentIntentState(ctx,
			id, req.State,
			req.ScaRedirectURL, req.ClientSecret,
			req.FailureCode, req.FailureMessage,
			req.ProviderPaymentID,
			nil, // provider_charge_ref is learned from provider webhooks only
		)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("payment_intent.not_found", "payment intent not found", r))
			return
		}
		h.logger.Error("payment_intent: transition failed",
			slog.String("id", id.String()),
			slog.String("target_state", req.State),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.transition_failed", "failed to transition payment intent", r))
		return
	}

	h.logger.Info("payment_intent: state transitioned",
		slog.String("id", id.String()),
		slog.String("from", current.State),
		slog.String("to", updated.State),
	)
	h.queueReceiptArchiveAfterTransition(ctx, current.State, updated)

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"payment_intent": paymentIntentFromRow(updated),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/payment-intents/webhook
// ─────────────────────────────────────────────────────────────────────────────

// webhookPaymentIntentRequest is the normalized body for POST /v1/payment-intents/webhook.
// Real deployments should verify provider-specific HMAC/signature before parsing.
type webhookPaymentIntentRequest struct {
	// ProviderPaymentID identifies the payment intent at the provider side.
	ProviderPaymentID string `json:"provider_payment_id"`
	// EventType is the provider event type string
	// (e.g. "payment_intent.succeeded", "payment_intent.requires_action").
	EventType string `json:"event_type"`
	// TargetState is the desired new state to transition to.
	// The webhook handler maps EventType → TargetState automatically, but
	// callers may override by supplying this field directly (mock provider tests).
	TargetState string `json:"target_state"`
	// Optional supplemental fields forwarded to UpdatePaymentIntentState.
	ScaRedirectURL *string `json:"sca_redirect_url"`
	ClientSecret   *string `json:"client_secret"`
	FailureCode    *string `json:"failure_code"`
	FailureMessage *string `json:"failure_message"`
	// EventPayload is the raw provider webhook payload (stored for audit).
	EventPayload json.RawMessage `json:"event_payload"`
	// PaymentStatus is Stripe's checkout.session `payment_status`
	// ("paid" / "unpaid" / "no_payment_required"). A
	// checkout.session.completed whose payment_status is not "paid" means
	// the buyer finished the hosted page but the money has NOT settled (an
	// async method, or a session with nothing to pay) — it must NOT be
	// treated as a successful payment. Empty for every non-session event.
	PaymentStatus string `json:"payment_status"`
	// HostedPaymentID is `data.object.payment_intent` on a checkout.session
	// event: the pi_… Stripe mints behind the hosted session. It is learned
	// here and stored in payment_intents.provider_charge_ref, because a
	// refund is driven through the pi_…, never through the cs_… id.
	HostedPaymentID string `json:"-"`
	// PaidAmountMinor and PaidCurrency are what a Stripe envelope says was
	// charged: data.object.amount_total on a checkout.session event,
	// data.object.amount_received on a payment_intent event. Nil when the
	// event names no amount (the flat mock shape, a non-payment event).
	PaidAmountMinor *int64 `json:"-"`
	PaidCurrency    string `json:"-"`
	// StripeEnvelope is set when the body was a Stripe event envelope, which
	// always names what was charged on a payment event: a paid one that
	// names no amount is not trusted (D-01). The flat mock shape has none.
	StripeEnvelope bool `json:"-"`
	// BuyerEmail is the e-mail address a Stripe checkout.session event says
	// the buyer paid with (customer_details.email, else customer_email). It
	// fills the order of a prepared checkout that never got its buyer
	// (spec 65 early order); an order with an address keeps it.
	BuyerEmail string `json:"-"`
}

// providerChargeRef returns the pi_… this event carries, or nil when it
// carries none (every non-hosted-checkout event).
func providerChargeRef(req webhookPaymentIntentRequest) *string {
	if strings.TrimSpace(req.HostedPaymentID) == "" {
		return nil
	}
	ref := req.HostedPaymentID
	return &ref
}

// stripeEventEnvelope is Stripe's standard webhook event envelope shape:
//
//	{"id":"evt_...","type":"payment_intent.succeeded",
//	 "data":{"object":{"id":"pi_...","status":"succeeded",
//	 "last_payment_error":{"code":"...","message":"..."}}}}
//
// This is what Stripe (and this repo's own internal/adapters/stripebilling/adapter.go,
// see HandleBillingWebhook) actually send — as opposed to the flat, normalised
// webhookPaymentIntentRequest shape used by the mock provider. (Flitt and
// AllPay never reach this parser: their modules normalize their own bodies on
// the per-config route.)
type stripeEventEnvelope struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		Object struct {
			ID               string `json:"id"`
			Status           string `json:"status"`
			LastPaymentError *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"last_payment_error"`
			// checkout.session.* only: whether the money actually settled,
			// and the pi_… Stripe created behind the hosted session.
			PaymentStatus string `json:"payment_status"`
			PaymentIntent string `json:"payment_intent"`
			// What was charged, in minor units of Currency: amount_total on
			// a checkout.session, amount_received on a payment_intent.
			AmountTotal    *int64 `json:"amount_total"`
			AmountReceived *int64 `json:"amount_received"`
			Currency       string `json:"currency"`
			// checkout.session.* only: the e-mail address Stripe collected
			// (customer_details.email), or the one the session was created
			// with (customer_email).
			CustomerEmail   string `json:"customer_email"`
			CustomerDetails *struct {
				Email string `json:"email"`
			} `json:"customer_details"`
		} `json:"object"`
	} `json:"data"`
}

// parseWebhookPaymentIntentRequest accepts BOTH bodies
// POST /v1/payment-intents/webhook supports:
//
//   - The flat, normalised shape (webhookPaymentIntentRequest) used by the
//     mock provider and every pre-existing test/integration fixture.
//   - A genuine Stripe event envelope (stripeEventEnvelope). Before this fix
//     a real Stripe payment_intent.succeeded webhook — which Stripe always
//     sends as an envelope, never as the flat shape — failed parsing with
//     webhook.missing_provider_payment_id because the decoder only ever
//     looked for a top-level provider_payment_id field.
//
// Detection: a top-level "type" string together with a top-level "data"
// object signals the envelope; the flat shape has neither key. When the
// envelope is detected, data.object.id maps to ProviderPaymentID, type maps
// to EventType, data.object.last_payment_error.code/message map to
// FailureCode/FailureMessage, and the raw body is kept as EventPayload for
// the audit trail either way.
//
// A body of a provider whose callbacks only the per-config route can verify
// (Capabilities.WebhookConfigRouteOnly) never reaches this parser: that route
// hands processPaymentWebhook the module's own NormalizedEvent
// (webhookRequestFromEvent), and every other route refuses such a body.
func parseWebhookPaymentIntentRequest(body []byte) (webhookPaymentIntentRequest, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return webhookPaymentIntentRequest{}, err
	}
	_, hasType := probe["type"]
	_, hasData := probe["data"]
	if !hasType || !hasData {
		var req webhookPaymentIntentRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return webhookPaymentIntentRequest{}, err
		}
		return req, nil
	}

	var env stripeEventEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return webhookPaymentIntentRequest{}, err
	}
	req := webhookPaymentIntentRequest{
		ProviderPaymentID: env.Data.Object.ID,
		EventType:         env.Type,
		EventPayload:      json.RawMessage(body),
		PaymentStatus:     env.Data.Object.PaymentStatus,
		HostedPaymentID:   env.Data.Object.PaymentIntent,
		PaidCurrency:      env.Data.Object.Currency,
		StripeEnvelope:    true,
		BuyerEmail:        strings.TrimSpace(env.Data.Object.CustomerEmail),
	}
	if d := env.Data.Object.CustomerDetails; d != nil && strings.TrimSpace(d.Email) != "" {
		req.BuyerEmail = strings.TrimSpace(d.Email)
	}
	switch {
	case env.Data.Object.AmountTotal != nil:
		req.PaidAmountMinor = env.Data.Object.AmountTotal
	case env.Data.Object.AmountReceived != nil:
		req.PaidAmountMinor = env.Data.Object.AmountReceived
	}
	if env.Data.Object.LastPaymentError != nil {
		if code := env.Data.Object.LastPaymentError.Code; code != "" {
			req.FailureCode = &code
		}
		if msg := env.Data.Object.LastPaymentError.Message; msg != "" {
			req.FailureMessage = &msg
		}
	}
	return req, nil
}

// eventKindToState maps a module's normalized event kind onto the payment
// intent state it moves the intent to. A kind absent here moves nothing: it
// is acknowledged without a transition (a declined attempt that leaves the
// provider's order open for another card, a refund, a dispute, an
// intermediate status).
var eventKindToState = map[payments.EventKind]string{
	payments.EventPaymentRequiresAction: "requires_action",
	payments.EventPaymentProcessing:     "processing",
	payments.EventPaymentAuthorized:     "authorized",
	payments.EventPaymentSucceeded:      "succeeded",
	payments.EventPaymentFailed:         "failed",
	payments.EventPaymentExpired:        "failed",
	payments.EventPaymentManualReview:   "manual_review",
}

// webhookRequestFromEvent turns a module's VERIFIED NormalizedEvent into the
// request the shared state machine runs on. Used by the per-config route for
// a provider whose module owns the whole normalization
// (Capabilities.WebhookConfigRouteOnly: Flitt):
//
//   - ProviderPaymentID is what arena stored as provider_payment_id (for
//     Flitt our own order id, the checkout session UUID);
//   - EventType is the provider's event name (the idempotency key half);
//   - ProviderChargeRef becomes the charge reference (refunds, audit);
//   - the target state comes from the event KIND, so a kind the core does
//     not map (Flitt "declined") is acknowledged without a transition.
func webhookRequestFromEvent(ev payments.NormalizedEvent) webhookPaymentIntentRequest {
	req := webhookPaymentIntentRequest{
		ProviderPaymentID: ev.ProviderPaymentID,
		EventType:         ev.Type,
		TargetState:       eventKindToState[ev.Kind],
		EventPayload:      ev.Raw,
		HostedPaymentID:   ev.ProviderChargeRef,
	}
	if ev.FailureCode != "" {
		code := ev.FailureCode
		req.FailureCode = &code
	}
	if ev.FailureMessage != "" {
		msg := ev.FailureMessage
		req.FailureMessage = &msg
	}
	return req
}

// webhookEventTypeToState maps normalized provider event types to payment intent states.
// This covers the common Stripe-compatible event type strings; real deployments
// should extend or override this map per-provider.
var webhookEventTypeToState = map[string]string{
	"payment_intent.requires_action":           "requires_action",
	"payment_intent.processing":                "processing",
	"payment_intent.amount_capturable":         "authorized",
	"payment_intent.amount_capturable_updated": "authorized", // real Stripe event type name
	"payment_intent.succeeded":                 "succeeded",
	"payment_intent.payment_failed":            "failed",
	"payment_intent.manual_review":             "manual_review",
	// Stripe-hosted Checkout Session — the widget's redirect flow. The
	// payment_intents row for such a checkout is keyed by the cs_… session
	// id, so these events find it through GetPaymentIntentByProviderID like
	// any other event.
	//
	// checkout.session.completed maps to `succeeded` here, but the handler
	// ALSO requires data.object.payment_status == "paid" before acting on
	// it: Stripe fires `completed` for async payment methods the moment the
	// buyer finishes the page, potentially days before the money settles.
	"checkout.session.completed":               "succeeded",
	"checkout.session.async_payment_succeeded": "succeeded",
	"checkout.session.async_payment_failed":    "failed",
	// The hosted session hit its own expires_at without being paid. Failing
	// the intent here is what lets the buyer's widget stop showing a
	// "continue to payment" button for a dead Stripe page.
	"checkout.session.expired": "failed",
	// Flitt's order statuses are NOT here: the Flitt module normalizes its
	// callback into an event kind (adapters/flitt NormalizeCallback, where
	// the "declined is not a failure" rule lives) and the per-config route
	// maps the kind through eventKindToState.
	// Shorthand aliases used by mock provider tests.
	"mock.requires_action": "requires_action",
	"mock.processing":      "processing",
	"mock.authorized":      "authorized",
	"mock.succeeded":       "succeeded",
	"mock.failed":          "failed",
	"mock.manual_review":   "manual_review",
}

// Hosted Checkout Session event names and the one payment_status value that
// means the money actually moved.
const (
	eventCheckoutSessionCompleted = "checkout.session.completed"
	eventCheckoutSessionExpired   = "checkout.session.expired"
	// checkoutSessionPaid is Stripe's `payment_status` for settled funds.
	// "unpaid" and "no_payment_required" are NOT a payment.
	checkoutSessionPaid = "paid"
	// failureCodeSessionExpired is stamped on payment_intents.failure_code
	// when a hosted session died unpaid.
	failureCodeSessionExpired = "session_expired"
)

// Webhook outcome label values for arena_payment_webhook_events_total.
const (
	// webhookOutcomeProcessed — the event moved the payment intent.
	webhookOutcomeProcessed = "processed"
	// webhookOutcomeIgnored — understood, deliberately not acted on
	// (unknown type, already terminal, unreachable transition, an unpaid
	// checkout.session.completed).
	webhookOutcomeIgnored = "ignored"
	// webhookOutcomeNotOurs — a verified event for a payment arena did not
	// create. EXPECTED traffic on a shared provider account, not a fault.
	webhookOutcomeNotOurs = "not_ours"
	// webhookOutcomeRejected — the request never got past authentication or
	// parsing.
	webhookOutcomeRejected = "rejected"
	// webhookOutcomeError — arena failed to process an event it should have.
	webhookOutcomeError = "error"
)

// WebhookEventTypeToState is the exported form of webhookEventTypeToState, for
// use by the httpserver shim layer (payment_intents_137_test.go references
// webhookEventTypeToState from package httpserver via checkout_shims.go).
var WebhookEventTypeToState = webhookEventTypeToState

// HandlePaymentIntentWebhook serves POST /v1/payment-intents/webhook.
//
// This endpoint is intentionally unauthenticated via JWT — payment providers
// deliver webhooks from their own infrastructure. Authentication is performed
// via the Stripe-Signature HMAC (or, on the per-config route, the module of
// the config in the URL) before the body is parsed or any database state is
// mutated.
//
// # Atomicity (feature #363, PR2-07)
//
// The idempotency event INSERT (InsertPaymentIntentEvent), the state transition
// UPDATE (UpdatePaymentIntentState), and the ticket-issuance job enqueue
// (INSERT worker_jobs "checkout.issue_tickets") are committed in a single
// PostgreSQL transaction. If the process crashes at any point before the
// commit, none of the three writes are visible. Provider redelivery finds no
// idempotency row and processes the event from scratch.
//
// Duplicate deliveries: if the event row is already committed (i.e. a prior
// invocation succeeded), InsertPaymentIntentEvent returns pgx.ErrNoRows
// (ON CONFLICT DO NOTHING). The handler rolls back the empty transaction and
// returns 204 without reprocessing.
func (h *Handler) HandlePaymentIntentWebhook(w http.ResponseWriter, r *http.Request) {
	// Read body first so the HMAC can be verified over the raw bytes.
	// The body is intentionally read BEFORE the DB nil guard so that forged
	// requests are rejected with 401 without leaking service availability.
	body, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("webhook.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("webhook.empty_body", "request body is required", r))
		return
	}

	// Verify provider HMAC signature before processing the body. This prevents
	// anyone who knows a provider_payment_id from forging payment.succeeded to
	// mint tickets or cancel them. Returns nil in dev/mock mode (no secrets
	// configured); production requires at least one secret (config validation).
	signer, sigErr := h.verifyLegacyWebhookSigner(r, body, legacyWebhookPayment)
	if sigErr != nil {
		if h.logger != nil {
			h.logger.Warn("webhook: invalid signature; rejecting request",
				slog.String("error", sigErr.Error()),
				slog.String("remote_addr", r.RemoteAddr),
			)
		}
		h.recordSignatureFailure(observability.RouteKindLegacy)
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope(
			"webhook.invalid_signature", "webhook signature verification failed", r,
		))
		return
	}

	route := webhookRoute{Kind: observability.RouteKindLegacy}
	if signer.OrgID != nil {
		// An organization's own secret verified the body: the delivery speaks
		// for that organization's provider account only. It must be the
		// provider's own event envelope (the flat shape and a body-supplied
		// target_state are for the mock provider in dev), and it can move
		// only a payment of that organization and provider.
		if !legacyOrgSignedBodyShapeOK(body) {
			h.recordWebhookEvent(observability.PaymentWebhookEventOther, webhookOutcomeRejected)
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"webhook.envelope_required",
				"a webhook verified with an organization secret must be the provider's event envelope", r,
			))
			return
		}
		route.ExpectedOrgID = signer.OrgID
		route.SignerProvider = signer.Provider
	}

	h.processPaymentWebhook(w, r, body, route)
}

// legacyOrgSignedBodyShapeOK reports whether a legacy-route body verified with
// an ORGANIZATION secret has the provider event envelope shape: top-level
// "type" and "data", and no "target_state".
func legacyOrgSignedBodyShapeOK(body []byte) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return false
	}
	_, hasType := probe["type"]
	_, hasData := probe["data"]
	_, hasTarget := probe["target_state"]
	return hasType && hasData && !hasTarget
}

// webhookRoute carries the differences between the two webhook entry points
// into the shared processing body. The state machine itself is identical —
// only what a mismatch MEANS differs.
type webhookRoute struct {
	// Kind is the metrics label: legacy or config.
	Kind string
	// ExpectedOrgID, when set, is the organization the config in the URL
	// belongs to. A payment intent owned by any OTHER org is not ours, even
	// though the id resolved: the signature proved the delivery came from
	// that organizer's provider account, not that the payment is theirs.
	ExpectedOrgID *uuid.UUID
	// ForeignEventIsOK turns "no arena payment intent for this provider id"
	// from a 404 into an acknowledged no-op.
	//
	// It is true ONLY on the per-config route, and the difference matters a
	// great deal: an organizer's provider account is shared with their other
	// sites, so our endpoint legitimately receives events for payments arena
	// never created. Answering 404 makes the provider retry for days and mail
	// the account owner that our endpoint is broken. On the legacy route a
	// miss stays a 404, because that route has no proof the delivery came
	// from a known account at all.
	ForeignEventIsOK bool
	// ExpectedProvider, when set, is the provider whose config the URL names;
	// an intent recorded under another provider is "not ours". Set for a
	// provider with Capabilities.WebhookConfigRouteOnly (Flitt): its
	// callbacks are matched by OUR order id (a UUID), so a Flitt signature
	// must never be able to move a Stripe intent of the same org.
	ExpectedProvider string
	// ConfigID is the payment configuration whose URL and secret verified
	// the delivery (per-config route only). A refund event is read back with
	// THIS configuration, not the organization's preferred one.
	ConfigID *uuid.UUID
	// Event, when set, is the module's own normalization of the VERIFIED
	// body (per-config route, Capabilities.WebhookConfigRouteOnly). The
	// state machine then runs on it instead of parsing the body.
	Event *payments.NormalizedEvent
	// Provider is the provider whose config verified the delivery (per-config
	// route only); a refund event is matched inside it.
	Provider string
	// SignerProvider, when set, is the provider whose ORGANIZATION secret
	// verified a legacy-route delivery; an intent recorded under another
	// provider is "not ours". Unlike ExpectedProvider it changes nothing else
	// in the processing (amount guard, duplicate answer).
	SignerProvider string
}

// processPaymentWebhook is the shared body of both webhook entry points. The
// caller has already read the request body and — this is the whole contract —
// VERIFIED ITS SIGNATURE. Nothing below re-checks authentication.
func (h *Handler) processPaymentWebhook(w http.ResponseWriter, r *http.Request, body []byte, route webhookRoute) {
	if h.paymentIntentQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	// The WHOLE body must be one JSON value on every route, also when a
	// module already parsed it into route.Event: a module's streaming
	// decoder stops after the first value, so a genuinely signed callback
	// with bytes appended would otherwise be processed (and its raw payload
	// could not be stored as jsonb).
	if !json.Valid(body) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("webhook.invalid_json", "request body is not valid JSON", r))
		return
	}

	var req webhookPaymentIntentRequest
	if route.Event != nil {
		req = webhookRequestFromEvent(*route.Event)
		if route.ExpectedProvider == "" {
			// A Stripe event on its config route: the module normalizes
			// the kind, the envelope still names what was charged (D-01).
			// Its signature was checked with a Stripe secret, and Stripe
			// always sends an envelope: the amount is required whatever
			// the body's shape.
			req.StripeEnvelope = true
			if env, err := parseWebhookPaymentIntentRequest(body); err == nil {
				req.PaidAmountMinor, req.PaidCurrency = env.PaidAmountMinor, env.PaidCurrency
				req.BuyerEmail = env.BuyerEmail
			}
		}
	} else {
		if d, configOnly := configRouteOnlyProvider(body); configOnly {
			// A body of a provider that signs its callbacks with the key of
			// the config named in the URL (Flitt). Nothing on this route can
			// vouch for it: refuse rather than guess.
			h.recordWebhookEvent(observability.PaymentWebhookEventOther, webhookOutcomeRejected)
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"webhook."+d.Name+"_requires_config_route",
				d.Title+" callbacks must be delivered to /v1/payment-intents/webhook/{config_id}", r))
			return
		}
		parsed, parseErr := parseWebhookPaymentIntentRequest(body)
		if parseErr != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("webhook.invalid_json", "request body is not valid JSON", r))
			return
		}
		req = parsed
	}

	if route.Event != nil && route.Event.Kind == payments.EventRefundUpdated {
		h.processRefundWebhook(w, r, route)
		return
	}
	if isDisputeEvent(route.Event) {
		h.processDisputeWebhook(w, r, route)
		return
	}

	// A module's event is decided by its KIND alone (spec 36, warning M1): a
	// kind the core does not map — a refund, a dispute, an unpaid completed
	// session, an event type the module does not know — is acknowledged
	// without a transition, with no fallback to the event-type table and
	// before any payment id is demanded (a refund event names no payment).
	if route.Event != nil && req.TargetState == "" {
		h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "unknown event type; no state transition performed",
		})
		return
	}

	if req.ProviderPaymentID == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("webhook.missing_provider_payment_id", "provider_payment_id is required", r))
		return
	}
	if req.EventType == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("webhook.missing_event_type", "event_type is required", r))
		return
	}

	// Resolve target state.
	targetState := req.TargetState
	if targetState == "" {
		mapped, ok := webhookEventTypeToState[req.EventType]
		if !ok {
			// Unknown event type — acknowledge without processing (common for
			// provider events we don't handle, e.g. "payment_intent.created").
			h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
			httputil.WriteJSON(w, http.StatusOK, map[string]any{
				"acknowledged": true,
				"event_type":   req.EventType,
				"processed":    false,
				"reason":       "unknown event type; no state transition performed",
			})
			return
		}
		targetState = mapped
	}

	// Hosted Checkout Session gate. Stripe fires checkout.session.completed
	// as soon as the buyer finishes the hosted page — for an async payment
	// method that happens long BEFORE the money settles, and for a
	// zero-amount session no money moves at all. Only payment_status "paid"
	// means the funds are captured; anything else is acknowledged and left
	// for the matching async_payment_succeeded / _failed event.
	//
	// Note this deliberately runs BEFORE the idempotency insert: an
	// acknowledged-but-unprocessed event must NOT consume the
	// (provider_payment_id, event_type) key, or the later real event for the
	// same pair would be swallowed as a duplicate.
	if route.Event == nil && req.EventType == eventCheckoutSessionCompleted && req.PaymentStatus != checkoutSessionPaid {
		h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "checkout session completed but payment_status is not paid",
		})
		return
	}

	// A hosted session that expired unpaid fails the intent with a specific,
	// machine-readable code so the order-status surface can tell "the buyer
	// walked away" from "the card was declined".
	if req.EventType == eventCheckoutSessionExpired && req.FailureCode == nil {
		code := failureCodeSessionExpired
		msg := "the hosted checkout session expired before it was paid"
		req.FailureCode = &code
		req.FailureMessage = &msg
	}

	// Look up the payment intent by provider ID (outside the transaction so
	// we know the current state before acquiring a lock).
	pi, err := h.paymentIntentQueries.GetPaymentIntentByProviderID(ctx, req.ProviderPaymentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if route.ForeignEventIsOK {
				// Expected traffic, not an error: the organizer's provider
				// account is shared with their other sites, so events for
				// payments arena never created arrive constantly. A 404 here
				// would make the provider retry for days and warn the account
				// owner that our endpoint is failing.
				h.writeNotOurPayment(w, r, req.EventType)
				return
			}
			h.recordWebhookEvent(req.EventType, webhookOutcomeNotOurs)
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("webhook.intent_not_found", "no payment intent found for provider_payment_id", r))
			return
		}
		h.logger.Error("webhook: intent lookup failed",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("error", err.Error()),
		)
		h.recordWebhookEvent(req.EventType, webhookOutcomeError)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.lookup_failed", "failed to locate payment intent", r))
		return
	}

	// Tenant check. The signature proved the delivery came from the provider
	// account behind THIS config — it did not prove the payment belongs to
	// that organizer. Without this, organizer A could replay a genuine event
	// of their own account against a provider id belonging to organizer B and
	// move B's order. Treated as "not ours" rather than 403: the answer must
	// not tell the caller whether the id exists at all.
	if route.ExpectedProvider != "" && !strings.EqualFold(pi.Provider, route.ExpectedProvider) {
		h.logger.Warn("webhook: payment intent belongs to a different provider than the config in the URL",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("config_provider", route.ExpectedProvider),
			slog.String("intent_provider", pi.Provider),
		)
		h.writeNotOurPayment(w, r, req.EventType)
		return
	}
	if route.SignerProvider != "" && !strings.EqualFold(pi.Provider, route.SignerProvider) {
		h.logger.Warn("webhook: payment intent belongs to a different provider than the secret that verified the delivery",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("signer_provider", route.SignerProvider),
			slog.String("intent_provider", pi.Provider),
		)
		h.writeNotOurPayment(w, r, req.EventType)
		return
	}
	if route.ExpectedOrgID != nil && pi.OrgID != *route.ExpectedOrgID {
		h.logger.Warn("webhook: payment intent belongs to a different organization than the config in the URL",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("config_org_id", route.ExpectedOrgID.String()),
			slog.String("intent_org_id", pi.OrgID.String()),
		)
		h.writeNotOurPayment(w, r, req.EventType)
		return
	}

	// Explicit rule (spec 65 §3.6): a payment_intents row created from a
	// Checkout Session (hosted OR embedded, keyed by its cs_… id) is moved
	// ONLY by checkout.session.completed / .expired / .async_payment_*. A
	// payment_intent.* event never changes it — above all a
	// payment_intent.payment_failed: a declined card leaves the session open
	// for another card, and a terminal intent would swallow the later
	// checkout.session.completed (a paid order lost). Today such an event
	// carries the pi_… and finds no row by provider_payment_id anyway; this
	// guard keeps it so if a lookup by pi_… is ever added.
	if paymentIntentEventOnCheckoutSession(req.EventType, pi) {
		h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "payment_intent events never move a checkout session payment",
		})
		return
	}

	// Apply state transition if the target state is reachable from the current state.
	currentState := pi.State
	// A paid event for an intent an earlier event already failed (D3,
	// money-checks 2026-12): Stripe does not guarantee event order, and the
	// money is captured. It is not dropped: it parks the payment, the
	// checkout and the order in manual_review below, and issues nothing.
	paidAfterFailure := currentState == "failed" && targetState == "succeeded"
	// The original verdict of the event, before any guard below parks it.
	paidEvent := targetState == "succeeded"
	if isTerminalPaymentIntentState(currentState) && !paidAfterFailure {
		// Already terminal — acknowledge without transitioning.
		h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "payment intent is already in a terminal state",
		})
		return
	}
	// A payment parked because its money was refunded before its success, or
	// paid after it had failed, waits for an operator: no later event moves
	// it — a paid one (async_payment_succeeded after completed) would release
	// it into a paid order with tickets, a failing one (expired, async
	// failure) would end the review and its alert without anyone deciding.
	if parkedUntilOperator(pi) {
		h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "payment is parked for manual review",
		})
		return
	}
	// D2 and D3 also park the ticket checkout. For a linked shop payment,
	// the checkout follows the intent into review for an amount mismatch too.
	parkCheckout := false

	// A paid event must name the amount arena asked for
	// (payment_amount_guard.go). A disagreement parks the payment for a
	// human instead of shipping tickets. A module's event is checked on its
	// config route. A Stripe event is checked on both routes, and one that
	// names no amount is a disagreement too: Stripe states amount_total or
	// amount_received on every payment event. Only the flat mock shape on
	// the legacy route carries no amount and is not checked.
	if targetState == "succeeded" {
		why := ""
		switch {
		case route.Event != nil && route.ExpectedProvider != "":
			why = paidAmountMismatch(*route.Event, pi.Amount, pi.Currency)
		case route.ExpectedProvider == "" && req.StripeEnvelope && req.PaidAmountMinor == nil:
			why = "the provider reports a payment without an amount"
		case route.ExpectedProvider == "" && req.PaidAmountMinor != nil:
			why = paidAmountMismatch(payments.NormalizedEvent{
				AmountMinor: *req.PaidAmountMinor,
				Currency:    req.PaidCurrency,
			}, pi.Amount, pi.Currency)
		}
		if why != "" {
			h.logger.Error("PAYMENT AMOUNT MISMATCH: payment intent parked in manual_review",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("provider", pi.Provider),
				slog.String("reason", why),
			)
			targetState = "manual_review"
			code := failureCodeAmountMismatch
			req.FailureCode, req.FailureMessage = &code, &why
		}
	}
	if paidAfterFailure {
		parkCheckout = true
		if targetState == "succeeded" {
			h.logger.Error("PAYMENT AFTER FAILURE: a paid event arrived for a failed payment intent; parked in manual_review",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("provider", pi.Provider),
				slog.String("event_type", req.EventType),
			)
			targetState = "manual_review"
			code := failureCodePaidAfterFailure
			msg := "the provider reports this payment paid after an earlier event had failed it; check the provider dashboard, then issue the tickets or refund by hand"
			req.FailureCode, req.FailureMessage = &code, &msg
		}
	}

	if !validWebhookTransition(currentState, targetState) {
		// Transition not valid — acknowledge without transitioning.
		h.recordWebhookEvent(req.EventType, webhookOutcomeIgnored)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"acknowledged": true,
			"event_type":   req.EventType,
			"processed":    false,
			"reason":       "state transition not valid from current state",
		})
		return
	}

	// ── Atomic transaction (feature #363) ────────────────────────────────────
	// Three operations committed atomically:
	//   1. InsertPaymentIntentEvent — idempotency guard (ON CONFLICT DO NOTHING)
	//   2. UpdatePaymentIntentState — advance the state machine
	//   3. INSERT worker_jobs "checkout.issue_tickets" — durable ticket issuance
	//
	// A crash before the commit leaves no idempotency row; provider redelivery
	// processes the event from scratch (step 3 of feature #363 acceptance criteria).
	tx, txErr := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if txErr != nil {
		h.logger.Error("webhook: begin tx failed",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("error", txErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.tx_begin_failed", "failed to begin transaction", r))
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	txQ := gen.New(tx)

	// Serialize checkout events on the attempt before either the event row
	// or a matched early refund can take a foreign-key lock on the intent.
	var lockedIntent gen.PaymentIntentRow
	// A zero-priced product can also be linked to a paid checkout: such a
	// payment is rechecked after the lock too.
	lockIntent := pi.ShopAmount > 0 || (paidEvent && pi.CheckoutSessionID != nil)
	if pi.CheckoutSessionID != nil || pi.ShopAmount > 0 {
		var err error
		lockedIntent, err = txQ.GetPaymentIntentByIDForUpdate(ctx, pi.ID)
		if err != nil {
			h.logger.Error("webhook: lock checkout intent failed", slog.Any("error", err))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.state_update_failed", "retry payment settlement", r))
			return
		}
	}

	// Step 0 (D2, money-checks 2026-12): was this payment refunded at the
	// provider before its success reached arena? The refund event named the
	// charge reference this event is the first to carry, matched nothing and
	// was remembered (refunds.RememberEarlyRefund). Checked under the lock the
	// refund side takes too, so the two cannot pass each other. Such money is
	// already back: park everything for an operator, issue nothing.
	if paidEvent {
		if ref := providerChargeRef(req); ref != nil {
			early, earlyErr := refunds.TakeEarlyRefundTx(ctx, tx, pi.OrgID, pi.Provider, *ref, pi.ID)
			if earlyErr != nil {
				h.logger.Error("webhook: early refund lookup failed",
					slog.String("payment_intent_id", pi.ID.String()),
					slog.String("error", earlyErr.Error()),
				)
				h.recordWebhookEvent(req.EventType, webhookOutcomeError)
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.lookup_failed", "failed to check the payment's refunds", r))
				return
			}
			// The parked states: every source state a paid event may come
			// from lists manual_review in validWebhookTransitions, except
			// manual_review itself (an intent parked by the amount guard),
			// which simply stays parked with the new reason.
			if len(early) > 0 {
				h.logger.Error("PAYMENT REFUNDED BEFORE ITS SUCCESS: the provider refunded this payment before arena processed it; parked in manual_review",
					slog.String("payment_intent_id", pi.ID.String()),
					slog.String("provider", pi.Provider),
					slog.String("provider_refund_id", early[0].ProviderRefundID),
				)
				targetState = "manual_review"
				parkCheckout = true
				code := failureCodeRefundedBeforePayment
				msg := "the provider refunded this payment before arena processed its success; no tickets were issued — check the provider dashboard"
				req.FailureCode, req.FailureMessage = &code, &msg
			}
		}
	}

	// Step 1: Idempotency check within the transaction.
	// InsertPaymentIntentEvent uses ON CONFLICT (provider_payment_id, event_type)
	// DO NOTHING. If the event was already committed by a prior successful run,
	// pgx.ErrNoRows is returned and the caller must return 204.
	// The raw body is stored for audit WITHOUT any client_secret: an
	// embedded (ui_mode=elements) checkout.session.* event carries the
	// session's client secret, which is never stored (spec 65 §3.7).
	var eventPayload []byte
	if req.EventPayload != nil {
		eventPayload, _ = json.Marshal(stripClientSecrets(req.EventPayload))
	}
	_, evtErr := txQ.InsertPaymentIntentEvent(ctx,
		pi.ID, req.ProviderPaymentID, req.EventType, eventPayload, &targetState,
	)
	if errors.Is(evtErr, pgx.ErrNoRows) {
		// Duplicate event delivery — the event was already processed in a prior
		// successful invocation. Roll back (no-op on empty tx) and return 204.
		h.logger.Info("webhook: duplicate event; skipping",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("event_type", req.EventType),
		)
		_ = tx.Rollback(ctx)
		if route.ExpectedProvider != "" {
			// A config-route-only provider (Flitt, AllPay) retries until it
			// sees 200; a 204 is not documented as success there.
			httputil.WriteJSON(w, http.StatusOK, map[string]any{
				"acknowledged": true,
				"event_type":   req.EventType,
				"processed":    false,
				"reason":       "duplicate event delivery",
			})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if evtErr != nil {
		h.logger.Error("webhook: event record failed",
			slog.String("provider_payment_id", req.ProviderPaymentID),
			slog.String("event_type", req.EventType),
			slog.String("error", evtErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.event_record_failed", "failed to record webhook event", r))
		return
	}
	if lockIntent && (lockedIntent.State != currentState || parkedUntilOperator(lockedIntent)) {
		// Reconciliation or holdclose may have confirmed a page closed after
		// the initial read. Reclassify on redelivery instead of fulfilling
		// with the stale open state after the stock could have been released.
		h.logger.Warn("webhook: checkout payment intent changed before settlement", slog.String("payment_intent_id", pi.ID.String()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.state_update_failed", "retry payment settlement", r))
		return
	}

	// Step 2: Advance the state machine within the same transaction.
	updated, stateErr := txQ.UpdatePaymentIntentState(ctx,
		pi.ID, targetState,
		req.ScaRedirectURL, req.ClientSecret,
		req.FailureCode, req.FailureMessage,
		nil, // provider_payment_id already set
		// The pi_… behind a hosted Checkout Session (migration 0103). It is
		// null on the session until the buyer actually pays, so
		// checkout.session.completed is the first event that carries it —
		// and refunds need it, the cs_… id cannot be refunded.
		providerChargeRef(req),
	)
	if stateErr != nil {
		h.logger.Error("webhook: state update failed",
			slog.String("id", pi.ID.String()),
			slog.String("target_state", targetState),
			slog.String("error", stateErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.state_update_failed", "failed to update payment intent state", r))
		return
	}
	linkedShop, linkedErr := h.hasLinkedShopPayment(ctx, tx, updated)
	if linkedErr != nil {
		h.logger.Error("webhook: check linked shop order", slog.Any("error", linkedErr))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"webhook.shop_order_failed", "failed to find the shop order of this payment", r))
		return
	}
	outcome := ticketsUnchanged
	if updated.State == "failed" {
		outcome = ticketsFailed
	}
	reviewCheckout := updated.State == "manual_review" && (parkCheckout || linkedShop)
	var lockedCheckout gen.CheckoutSessionRow
	var lockedHold gen.HoldCheckoutRow
	if updated.CheckoutSessionID != nil && (updated.State == "succeeded" || reviewCheckout) {
		var lockErr error
		lockedCheckout, lockErr = txQ.LockCheckoutSessionForPayment(ctx, *updated.CheckoutSessionID)
		if lockErr == nil {
			lockedHold, lockErr = txQ.LockHoldAfterCheckout(ctx, lockedCheckout.ReservationID)
		}
		if lockErr != nil {
			h.logger.Error("webhook: lock checkout and reservation failed", slog.String("error", lockErr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.checkout_completion_failed", "failed to lock the checkout and its reservation", r))
			return
		}
	}
	if reviewCheckout && updated.CheckoutSessionID != nil {
		outcome = ticketsManualReview
		if linkedShop && lockedCheckout.State == "completed" && completedByAnotherPayment(lockedCheckout, pi.ID) {
			outcome = ticketsSecondPayment
		} else if parkErr := parkPaidCheckoutForReviewTx(ctx, tx, *updated.CheckoutSessionID, derefStr(updated.FailureCode)); parkErr != nil {
			h.logger.Error("webhook: parking the checkout of a payment for review failed; rolling back so the provider redelivers",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("error", parkErr.Error()),
			)
			h.recordWebhookEvent(req.EventType, webhookOutcomeError)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"webhook.state_update_failed", "failed to update payment intent state", r))
			return
		}
	}

	// Step 2a: a payment intent without a checkout session may pay for a
	// merchandise shop order (spec 47 section 3). The shop's writes run on
	// THIS transaction, so the order is paid exactly when the intent is;
	// a failure answers 500 and the provider redelivers.
	shopOrderHandled, shopErr := h.applyShopPayment(ctx, tx, pi.ID, updated, req)
	if shopErr != nil {
		h.logger.Error("webhook: shop order update failed; rolling back so the provider redelivers",
			slog.String("payment_intent_id", pi.ID.String()),
			slog.String("target_state", updated.State),
			slog.String("error", shopErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"webhook.shop_order_failed", "failed to update the shop order of this payment", r))
		return
	}

	// Step 2a': a prepared widget order whose buyer was never attached (spec
	// 65 early order, a tampered client) takes the e-mail address the
	// provider collected, before anything below reads the order's address
	// (the ticket letter, a late-payment notice). Behind a SAVEPOINT: it
	// must never cost the payment.
	if updated.State == "succeeded" && updated.CheckoutSessionID != nil {
		h.fillMissingBuyerEmailTx(ctx, tx, *updated.CheckoutSessionID, req.BuyerEmail)
	}

	// Step 2b (HIGH-severity fix, 2026-09-13): complete the linked checkout
	// session in the SAME transaction as the intent's succeeded transition.
	// Before this fix checkout_sessions.state never left 'pricing_confirmed'
	// on the widget/public purchase path — POST .../checkout/start → payment
	// → GET /v1/public/checkout/{token} answered "pending" forever even
	// though the order was marked paid and tickets were issued underneath
	// (proven live: a 251-purchase load test showed 251/251 orders paid with
	// tickets issued while checkout_sessions.state stayed pricing_confirmed).
	// See AGENTS.md.
	//
	// Idempotent: a replayed event for a session that is already 'completed'
	// is treated as success (checkoutCompleted=true) without re-running
	// CompleteCheckoutSession — everything gated on checkoutCompleted below
	// (ticket issuance, order mark-paid, reservation conversion) is itself
	// idempotent, so replaying them for an already-completed session is safe.
	//
	// A session that can no longer reach 'completed' for any OTHER reason
	// (its hold TTL'd out and the reservation/checkout expired before the
	// provider's webhook arrived, or it is already parked in manual_review)
	// is NOT silently force-completed — money has been captured but the hold
	// may be gone, so the session (and the order, when one exists) are
	// parked in 'manual_review' for an operator instead, mirroring hbil24's
	// payParkManualReview (PAY_ORDER, spec §7.9). Ticket issuance, the order
	// mark-paid step, and reservation conversion are all gated on
	// checkoutCompleted so a parked session never silently ships tickets for
	// seats that may no longer be held.
	//
	// A checkout still in 'pricing_confirmed' whose ORDER was cancelled
	// (orderClosedForPayment) is not completed either: completing it would
	// end in MarkPaid refusing cancelled → paid, a 500 the provider retries
	// forever. It takes the late-payment path below (full refund) — except
	// an order superseded by the same buyer's new checkout whose hold is
	// still active, which completes and is revived by the fulfilment tail.
	checkoutCompleted := false
	var late lateSettlement
	if updated.State == "succeeded" && updated.CheckoutSessionID != nil {
		csID := *updated.CheckoutSessionID
		closed, closedErr := orderClosedForPayment(ctx, txQ, lockedCheckout, lockedHold)
		if closedErr != nil {
			h.logger.Error("webhook: order state check before checkout completion failed",
				slog.String("checkout_session_id", csID.String()),
				slog.String("error", closedErr.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.checkout_completion_failed", "failed to complete checkout session", r))
			return
		}
		var compErr error
		if closed {
			// Same branch as a guard miss: the checkout is re-read and the
			// late-payment classification sees the cancelled order.
			compErr = pgx.ErrNoRows
		} else {
			_, compErr = txQ.CompleteCheckoutSession(ctx, csID, pi.ID.String(), pi.Provider)
		}
		switch {
		case compErr == nil:
			checkoutCompleted = true
		case errors.Is(compErr, pgx.ErrNoRows):
			cur, curErr := txQ.GetCheckoutSessionByID(ctx, csID)
			switch {
			case curErr != nil:
				h.logger.Error("webhook: checkout session reload failed after complete guard miss",
					slog.String("checkout_session_id", csID.String()),
					slog.String("error", curErr.Error()),
				)
				if linkedShop {
					httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
						"webhook.checkout_completion_failed", "failed to reload the checkout session", r))
					return
				}
			case cur.State == "completed" && completedByAnotherPayment(cur, pi.ID):
				// A SECOND payment for one checkout (spec 65 §3.5): the buyer
				// paid on two provider sessions of the same hold (an embedded
				// session and its hosted fallback). The order was paid once by
				// the other intent; this money is parked for an operator to
				// return (no automatic refund yet), and nothing is fulfilled a
				// second time. manual_review is what the ops watchdog alerts
				// on (opswatchdog checkManualReview), with this failure code.
				parked, parkErr := parkDoublePaymentTx(ctx, txQ, pi.ID)
				if parkErr != nil {
					h.logger.Error("webhook: parking a double payment failed; rolling back so the provider redelivers",
						slog.String("payment_intent_id", pi.ID.String()),
						slog.String("checkout_session_id", csID.String()),
						slog.String("error", parkErr.Error()),
					)
					httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
						"webhook.state_update_failed", "failed to update payment intent state", r))
					return
				}
				updated = parked
				outcome = ticketsSecondPayment
				h.logger.Error("DOUBLE PAYMENT: a checkout was paid twice; the second payment is parked in manual_review for a manual refund",
					slog.String("payment_intent_id", pi.ID.String()),
					slog.String("checkout_session_id", csID.String()),
					slog.String("paid_by_payment_intent_id", derefStr(cur.PaymentIntentID)),
					slog.Int64("amount", pi.Amount),
					slog.String("currency", pi.Currency),
				)
			case cur.State == "completed":
				// Replayed event, or a completion that raced this one home
				// first — already done, nothing to redo.
				checkoutCompleted = true
			default:
				// Money captured but the session can no longer transition to
				// 'completed' normally. A buyer's cancel or an expired hold is
				// a LATE PAYMENT (spec 62 П-15, late_payment.go): the places
				// are taken again or the money goes back, and the buyer is
				// told. Any other state (manual_review, created,
				// payment_started) is parked for an operator as before.
				// Best-effort writes inside the money transaction MUST sit behind a
				// SAVEPOINT (AGENTS.md): a failing statement would otherwise abort
				// the whole tx and the COMMIT would silently roll back the
				// succeeded payment intent.
				var paidAt *time.Time
				if route.Event != nil {
					paidAt = route.Event.PaidAt
				}
				var lateErr error
				late, lateErr = h.settleLatePaymentTx(ctx, tx, txQ, updated, cur, paidAt, linkedShop)
				if lateErr != nil {
					if linkedShop {
						h.logger.Error("webhook: linked checkout late payment failed", slog.Any("error", lateErr))
						httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
							"webhook.checkout_completion_failed", "failed to settle the late payment", r))
						return
					}
					h.logger.Error("webhook: late payment handling failed; parking for manual review",
						slog.String("checkout_session_id", csID.String()),
						slog.String("error", lateErr.Error()),
					)
				}
				if late.handled {
					checkoutCompleted = late.completed
					switch late.outcome {
					case latepayment.OutcomeReacquired:
						outcome = ticketsReacquired
					case latepayment.OutcomeRefundRequested:
						outcome = ticketsLateRefundAll
					case latepayment.OutcomeOperatorReview:
						outcome = ticketsLateNoProviderRefund
					}
					break
				}
				if linkedShop {
					var parkErr error
					updated, parkErr = parkUncompletedLinkedPaymentTx(ctx, tx, txQ, updated)
					if parkErr != nil {
						h.logger.Error("webhook: park linked checkout", slog.Any("error", parkErr))
						httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
							"webhook.state_update_failed", "failed to park the linked payment for review", r))
						return
					}
					outcome = ticketsManualReview
					break
				}
				if spErr := h.parkCheckoutForManualReview(ctx, tx, csID); spErr != nil {
					h.logger.Error("webhook: park checkout for manual_review failed; payment state kept",
						slog.String("checkout_session_id", csID.String()),
						slog.String("error", spErr.Error()),
					)
				}
				h.logger.Warn("webhook: payment succeeded but checkout session could not be completed; parked for manual review",
					slog.String("payment_intent_id", pi.ID.String()),
					slog.String("checkout_session_id", csID.String()),
					slog.String("session_state_before", cur.State),
				)
			}
		default:
			// The statement failed and aborted the transaction: nothing after
			// it can commit. Answer 500 so the provider redelivers the event.
			h.logger.Error("webhook: complete checkout session failed",
				slog.String("checkout_session_id", csID.String()),
				slog.String("error", compErr.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.checkout_completion_failed", "failed to complete checkout session", r))
			return
		}
	}

	// Steps 3 / 3b / 4: the shared fulfilment tail — enqueue
	// checkout.issue_tickets, mark the order aggregate paid, enqueue
	// checkout.convert_reservation — all in THIS transaction.
	//
	// Gated on checkoutCompleted (Step 2b) so a manual_review-parked session
	// never gets tickets issued for seats that may no longer be held.
	//
	// It lives in fulfillment.go because the zero-total public checkout path
	// (hfeed) must do exactly the same four writes and the two must not drift
	// apart.
	//
	// Any failure rolls the whole transaction back and answers 500 so the
	// provider redelivers. This is NOT the old "log the mark-paid failure and
	// carry on": a statement that fails inside a pgx transaction aborts it,
	// so the later COMMIT came back 25P02 and the payment vanished anyway —
	// the swallow only hid which statement did it.
	if checkoutCompleted {
		if _, fulErr := FulfillCompletedCheckoutTx(ctx, tx, txQ, *updated.CheckoutSessionID, map[string]any{
			"payment_intent_id":   pi.ID.String(),
			"provider_payment_id": req.ProviderPaymentID,
			"event_type":          req.EventType,
		}); fulErr != nil {
			h.logger.Error("webhook: fulfilment writes failed; rolling back so the provider redelivers",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("checkout_session_id", updated.CheckoutSessionID.String()),
				slog.String("error", fulErr.Error()),
			)
			_ = tx.Rollback(ctx)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"webhook.enqueue_failed", "failed to enqueue ticket issuance job", r,
			))
			return
		}
		if outcome != ticketsReacquired {
			outcome = ticketsCompleted
		}
	}

	if linkedShop {
		if shopErr := h.applyLinkedShopTx(ctx, tx, updated, outcome, late); shopErr != nil {
			h.logger.Error("webhook: linked shop settlement failed",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.Any("error", shopErr),
			)
			h.recordWebhookEvent(req.EventType, webhookOutcomeError)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"webhook.shop_order_failed", "failed to settle the linked shop order", r))
			return
		}
	}

	// Step 5: queue the archive of the provider's own receipt (spec 51
	// section 2). Best effort behind a SAVEPOINT: a failed enqueue must never
	// roll back a paid payment, it only leaves the receipt unarchived.
	if updated.State == "succeeded" && currentState != "succeeded" {
		h.queueReceiptArchive(ctx, tx, pi.ID, pi.Provider, route.ConfigID)
	}

	// Commit: event row + state change + checkout completion + job enqueue
	// are now durable.
	if commitErr := tx.Commit(ctx); commitErr != nil {
		h.logger.Error("webhook: commit failed",
			slog.String("id", pi.ID.String()),
			slog.String("error", commitErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("webhook.commit_failed", "failed to commit webhook transaction", r))
		return
	}

	h.logger.Info("webhook: state transitioned",
		slog.String("id", pi.ID.String()),
		slog.String("provider_payment_id", req.ProviderPaymentID),
		slog.String("event_type", req.EventType),
		slog.String("from", currentState),
		slog.String("to", updated.State),
	)

	// Convert the reservation inline (non-fatal, has its own transaction).
	// convertReservationTx moves held seats → sold, capacity_held → capacity_sold,
	// and sets reservation.state = 'converted' so the TTL worker cannot release
	// the seats (feature #360). This is idempotent: already-converted reservations
	// are silently skipped. If this call fails, the checkout.issue_tickets worker
	// job will still issue tickets; operators can re-trigger conversion manually.
	// Gated on checkoutCompleted (Step 2b) for the same reason as Step 3.
	if checkoutCompleted && h.checkoutQueries != nil {
		cs, csErr := h.checkoutQueries.GetCheckoutSessionByID(ctx, *updated.CheckoutSessionID)
		if csErr != nil {
			h.logger.Error("webhook: checkout lookup failed after payment succeeded (convert skipped)",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("checkout_session_id", updated.CheckoutSessionID.String()),
				slog.String("error", csErr.Error()),
			)
		} else if convErr := h.convertReservationTx(ctx, cs.ReservationID); convErr != nil {
			h.logger.Error("webhook: convert reservation failed after payment succeeded (non-fatal)",
				slog.String("payment_intent_id", pi.ID.String()),
				slog.String("checkout_session_id", cs.ID.String()),
				slog.String("reservation_id", cs.ReservationID.String()),
				slog.String("error", convErr.Error()),
			)
		}
	}
	// The checkout is paid: any OTHER page of the same hold that is still
	// open (an embedded session and its hosted fallback, spec 65 §3.5) is
	// closed at once, so the buyer cannot pay a second time. Best effort and
	// after the commit; a second payment that still lands is parked above.
	if checkoutCompleted {
		h.expireOtherPaymentPages(ctx, *updated.CheckoutSessionID, pi.ID)
	}
	// NOTE: Ticket issuance is now handled exclusively by the checkout.issue_tickets
	// worker job enqueued atomically above (feature #363). The inline h.issueTickets
	// call was removed from this webhook handler to prevent a partial failure from
	// poisoning the idempotency table. IssueTicketsForCheckout is idempotent
	// (feature #366) — if the job runs multiple times, only the first issues new
	// tickets; subsequent runs detect the complete set and return them unchanged.
	// Delivery jobs are enqueued inside IssueTicketsForCheckout (feature #367).

	h.recordWebhookEvent(req.EventType, webhookOutcomeProcessed)
	resp := map[string]any{
		"acknowledged":       true,
		"event_type":         req.EventType,
		"processed":          true,
		"payment_intent":     paymentIntentFromRow(updated),
		"checkout_completed": checkoutCompleted,
	}
	if shopOrderHandled {
		resp["shop_order_updated"] = true
	}
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// writeNotOurPayment answers a verified event that does not belong to arena:
// either the provider id matches no payment intent, or the one it matches
// belongs to a different organization than the config the event arrived on.
//
// Both cases are answered IDENTICALLY and with 200, on purpose. 200 stops the
// provider's multi-day retry schedule and the "your endpoint is failing"
// mail; identical wording means the response cannot be used to probe whether
// a given provider id exists in arena.
func (h *Handler) writeNotOurPayment(w http.ResponseWriter, _ *http.Request, eventType string) {
	h.recordWebhookEvent(eventType, webhookOutcomeNotOurs)
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"acknowledged": true,
		"event_type":   eventType,
		"processed":    false,
		"reason":       "not an arena payment",
	})
}

// orderClosedForPayment reports whether a succeeded payment must NOT complete
// checkout csID because its order was already cancelled while the checkout
// itself stayed open ('pricing_confirmed'). The caller holds the checkout
// and reservation locks. The order stays locked through fulfilment.
//
// One cancelled order is still payable: the newest cancelled event says
// ordering.ReasonSupersededByNewCheckout and the checkout's reservation is
// still live ('draft' or 'active') — the buyer started a new checkout but paid on the old page,
// and the places are still theirs (orders closed that way before the
// supersede fix, and races). Such an order is completed as usual and revived
// by FulfillCompletedCheckoutTx.
//
// Every other state answers false and leaves the decision to the existing
// completion logic. A read error is returned: the transaction is aborted and
// the caller answers 500 so the provider redelivers.
func orderClosedForPayment(ctx context.Context, txQ *gen.Queries, cs gen.CheckoutSessionRow, hold gen.HoldCheckoutRow) (bool, error) {
	ord, err := txQ.GetOrderByCheckoutSession(ctx, cs.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("order lookup: %w", err)
	}
	ord, err = txQ.LockOrderForUpdate(ctx, ord.ID, ord.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock order: %w", err)
	}
	if cs.State != "pricing_confirmed" || ord.Status != ordering.StatusCancelled {
		return false, nil
	}
	events, err := txQ.ListOrderEventsByOrder(ctx, ord.ID)
	if err != nil {
		return false, fmt.Errorf("order events lookup: %w", err)
	}
	if ordering.LastCancelReason(events) != ordering.ReasonSupersededByNewCheckout {
		return true, nil
	}
	// A live hold is 'draft' (a widget hold never leaves it before the sale)
	// or 'active' — the same pair every hold query treats as live.
	return hold.State != "draft" && hold.State != "active", nil
}

// parkCheckoutForManualReview moves a checkout session (and its order, when
// one exists) to manual_review inside a SAVEPOINT of the webhook transaction,
// so a failure here rolls back only these writes and never the payment
// intent's succeeded state.
func (h *Handler) parkCheckoutForManualReview(ctx context.Context, tx pgx.Tx, csID uuid.UUID) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin savepoint: %w", err)
	}
	defer func() { _ = sp.Rollback(ctx) }()
	q := gen.New(sp)

	if _, err := q.MarkCheckoutSessionManualReview(ctx, csID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("mark checkout session manual_review: %w", err)
	}
	ord, err := q.GetOrderByCheckoutSession(ctx, csID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("order lookup: %w", err)
	default:
		if _, err := q.UpdateOrderStatus(ctx, ord.ID, ord.OrgID, "manual_review", nil, nil); err != nil {
			return fmt.Errorf("mark order manual_review: %w", err)
		}
	}
	return sp.Commit(ctx)
}
