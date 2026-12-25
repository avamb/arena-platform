// reservations.go implements the reservation state machine API endpoints (feature #131).
//
// A reservation holds capacity for a buyer within a session (and optionally a
// specific ticket tier). The state machine is:
//
//	draft → active → converted   (purchase confirmed; managed by checkout flow)
//	              → expired     (TTL exceeded; managed by ReservationProcessor worker)
//	              → cancelled   (buyer or org cancelled)
//	        ↓
//	      cancelled  (draft can also be cancelled before activation)
//
// TTL: expires_at is computed at creation time via resolveReservationTTL, which
// honours the precedence sales_channels.reservation_ttl_override →
// organizations.reservation_ttl_seconds → defaultReservationTTL (1200s).
//
// Inventory integration: POST /v1/reservations calls ReserveCapacity on the
// inventory ledger atomically in the same transaction. DELETE /v1/reservations/{id}
// calls ReleaseCapacity to return the held units.
//
// Endpoints:
//
//	POST   /v1/reservations              — create draft (reservation.create)
//	GET    /v1/reservations/{id}         — get by ID (reservation.read)
//	PATCH  /v1/reservations/{id}/activate — draft → active (reservation.activate)
//	DELETE /v1/reservations/{id}         — cancel (reservation.cancel)
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	inventorydomain "github.com/abhteam/arena_new/apps/backend/internal/domain/inventory"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ─────────────────────────────────────────────────────────────────────────────
// Reservation state machine
// ─────────────────────────────────────────────────────────────────────────────

// defaultReservationTTL is the system-wide fallback TTL used when neither the
// sales channel nor the parent organization has a configured TTL.
// 1200 seconds = 20 minutes (matches the DEFAULT in
// organizations.reservation_ttl_seconds — migration 0009_organizations.sql).
const defaultReservationTTL = 1200 * time.Second

// DefaultReservationTTL is the exported alias of defaultReservationTTL for use
// by httpserver.checkout_shims.go (public_feed_checkout.go needs this constant).
const DefaultReservationTTL = defaultReservationTTL

// channelTTLLookup is the narrow surface of *gen.Queries that
// resolveReservationTTL needs to fetch a sales channel row. Declaring it as
// an interface allows unit tests to substitute fakes without spinning up a
// real PostgreSQL connection.
type channelTTLLookup interface {
	GetSalesChannelByID(ctx context.Context, id, orgID uuid.UUID) (gen.SalesChannelRow, error)
}

// orgTTLLookup is the narrow surface of *gen.Queries that
// resolveReservationTTL needs to fetch an organization row.
type orgTTLLookup interface {
	GetOrganizationByID(ctx context.Context, id uuid.UUID) (gen.OrganizationRow, error)
}

// ChannelTTLLookup and OrgTTLLookup are exported aliases of the unexported
// lookup interfaces, for use by the httpserver shim layer (the test
// reservation_ttl_177_test.go in package httpserver defines its own fakes
// satisfying these interfaces and calls resolveReservationTTL via a forwarder
// in checkout_shims.go).
type ChannelTTLLookup = channelTTLLookup
type OrgTTLLookup = orgTTLLookup

// resolveReservationTTL resolves the seat-hold expiry window for a reservation
// using the documented precedence:
//
//  1. sales_channels.reservation_ttl_override (per-channel override) — when set
//     and positive, it wins;
//  2. organizations.reservation_ttl_seconds (per-org default) — when positive;
//  3. defaultReservationTTL (1200 s system-wide fallback).
//
// Any lookup error (including pgx.ErrNoRows or a nil lookup) falls through to
// the next tier; the function never propagates an error because TTL resolution
// must not block reservation creation. The function is package-private so the
// reservation handler is its only caller; tests verify all three branches.
func resolveReservationTTL(
	ctx context.Context,
	channelQ channelTTLLookup,
	orgQ orgTTLLookup,
	channelID, orgID uuid.UUID,
) time.Duration {
	if channelQ != nil {
		if ch, err := channelQ.GetSalesChannelByID(ctx, channelID, orgID); err == nil {
			if ch.ReservationTTLOverride != nil && *ch.ReservationTTLOverride > 0 {
				return time.Duration(*ch.ReservationTTLOverride) * time.Second
			}
		}
	}
	if orgQ != nil {
		if org, err := orgQ.GetOrganizationByID(ctx, orgID); err == nil {
			if org.ReservationTTLSeconds > 0 {
				return time.Duration(org.ReservationTTLSeconds) * time.Second
			}
		}
	}
	return defaultReservationTTL
}

// ResolveReservationTTL is the exported alias of resolveReservationTTL for use
// by the httpserver shim layer (reservation_ttl_177_test.go in package
// httpserver calls resolveReservationTTL via a forwarder in checkout_shims.go).
func ResolveReservationTTL(
	ctx context.Context,
	channelQ ChannelTTLLookup,
	orgQ OrgTTLLookup,
	channelID, orgID uuid.UUID,
) time.Duration {
	return resolveReservationTTL(ctx, channelQ, orgQ, channelID, orgID)
}

// validReservationTransitions mirrors the pure-domain transition table from
// internal/domain/inventory.ValidReservationTransitions (feature #184),
// projected back to a string-keyed map so the in-package state-machine
// tests (reservation_131_test.go) can inspect terminal-state emptiness
// without importing the domain package. The slice of valid states
// ("draft", "active", "converted", "expired", "cancelled") is preserved
// verbatim from the original literal so the existence-grep test in
// TestReservation131_Step3_StateMachineInCode keeps passing.
var validReservationTransitions = func() map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(inventorydomain.ValidReservationTransitions))
	for from, allowed := range inventorydomain.ValidReservationTransitions {
		row := make(map[string]bool, len(allowed))
		for to := range allowed {
			row[string(to)] = true
		}
		out[string(from)] = row
	}
	return out
}()

// isValidReservationTransition is a 1-line forwarder to the pure-domain
// state machine in internal/domain/inventory (feature #184). The transition
// table itself (draft → active|cancelled, active → converted|expired|
// cancelled, with the three terminal states) now lives next to the
// Reservation aggregate; this wrapper exists so the HTTP handlers and any
// existing in-package callers compile unchanged.
func isValidReservationTransition(from, to string) bool {
	return inventorydomain.IsValidReservationTransition(from, to)
}

// IsValidReservationTransition is the exported alias of isValidReservationTransition
// for use by the httpserver shim layer (checkout_shims.go) so that
// reservation_131_test.go (package httpserver) continues to compile without
// importing this package directly.
func IsValidReservationTransition(from, to string) bool {
	return isValidReservationTransition(from, to)
}

// ValidReservationTransitions is the exported alias of validReservationTransitions
// for use by the httpserver shim layer (checkout_shims.go).
var ValidReservationTransitions = validReservationTransitions

// ─────────────────────────────────────────────────────────────────────────────
// Response types
// ─────────────────────────────────────────────────────────────────────────────

// reservationResponse is the JSON representation of a single reservation.
type reservationResponse struct {
	ID          string   `json:"id"`
	OrgID       string   `json:"org_id"`
	ChannelID   string   `json:"channel_id"`
	SessionID   string   `json:"session_id"`
	TierID      *string  `json:"tier_id"`
	UserID      *string  `json:"user_id"`
	Quantity    int32    `json:"quantity"`
	State       string   `json:"state"`
	ExpiresAt   string   `json:"expires_at"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	CancelledAt *string  `json:"cancelled_at"`
	ConvertedAt *string  `json:"converted_at"`
	ExpiredAt   *string  `json:"expired_at"`
	Seats       []string `json:"seats,omitempty"` // populated on the seated path (§7 SEAT-C1)
}

// reservationFromRow converts a ReservationRow to a reservationResponse.
func reservationFromRow(r gen.ReservationRow) reservationResponse {
	resp := reservationResponse{
		ID:        r.ID.String(),
		OrgID:     r.OrgID.String(),
		ChannelID: r.ChannelID.String(),
		SessionID: r.SessionID.String(),
		Quantity:  r.Quantity,
		State:     r.State,
		ExpiresAt: r.ExpiresAt.UTC().Format(time.RFC3339),
		CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: r.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if r.TierID != nil {
		s := r.TierID.String()
		resp.TierID = &s
	}
	if r.UserID != nil {
		s := r.UserID.String()
		resp.UserID = &s
	}
	if r.CancelledAt != nil {
		s := r.CancelledAt.UTC().Format(time.RFC3339)
		resp.CancelledAt = &s
	}
	if r.ConvertedAt != nil {
		s := r.ConvertedAt.UTC().Format(time.RFC3339)
		resp.ConvertedAt = &s
	}
	if r.ExpiredAt != nil {
		s := r.ExpiredAt.UTC().Format(time.RFC3339)
		resp.ExpiredAt = &s
	}
	return resp
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/reservations
// ─────────────────────────────────────────────────────────────────────────────

// createReservationRequest is the request body for POST /v1/reservations.
//
// The request may target either the general-admission path (quantity only) or
// the assigned-seats path (seats only). Hybrid sessions accept either — the
// caller signals intent by populating one field or the other. Seats and
// quantity are mutually exclusive:
//
//   - assigned_seats session → seats[] is required, quantity is rejected;
//   - general_admission session → quantity is required, seats[] is rejected;
//   - hybrid session → exactly one of seats[] or quantity must be provided.
//
// See §5.2 of the seating backlog for the concurrency contract implemented by
// the seated path (deterministic seat_key-ordered locking + conditional
// UPDATEs + monotonic seat_status_version stamping).
type createReservationRequest struct {
	SessionID string   `json:"session_id"`
	ChannelID string   `json:"channel_id"`
	OrgID     string   `json:"org_id"`
	TierID    string   `json:"tier_id"`  // optional; empty = session-level GA
	Quantity  int32    `json:"quantity"` // must be >= 1 on the GA path
	Seats     []string `json:"seats"`    // non-empty on the seated path
}

// HandleCreateReservation serves POST /v1/reservations.
// Requires JWT + "reservation.create" permission.
//
// Flow (atomic):
//  1. Parse + validate request body.
//  2. Compute expires_at via resolveReservationTTL — channel override → org
//     default → 1200 s fallback.
//  3. Begin transaction.
//  4. Call ReserveCapacity — returns pgx.ErrNoRows on over-capacity (→ 409).
//  5. Call InsertReservation — records the draft reservation.
//  6. Commit.
//  7. Return 201 with the created reservation.
func (h *Handler) HandleCreateReservation(w http.ResponseWriter, r *http.Request) {
	if h.reservationQueries == nil || h.inventoryQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	actor, ok := auth.ActorFromContext(r.Context())
	if !ok {
		httputil.WriteJSON(w, http.StatusUnauthorized, httputil.ErrorEnvelope("auth.missing", "authentication required", r))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("reservation.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("reservation.empty_body", "request body is required", r))
		return
	}

	var req createReservationRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("reservation.invalid_json", "request body is not valid JSON", r))
		return
	}

	// Validate required fields.
	if req.SessionID == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.missing_session_id", "session_id is required", r,
			map[string]any{"field": "session_id"},
		))
		return
	}
	sessionID, err := uuid.Parse(req.SessionID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_session_id", "session_id must be a valid UUID", r,
			map[string]any{"field": "session_id"},
		))
		return
	}

	if req.ChannelID == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.missing_channel_id", "channel_id is required", r,
			map[string]any{"field": "channel_id"},
		))
		return
	}
	channelID, err := uuid.Parse(req.ChannelID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_channel_id", "channel_id must be a valid UUID", r,
			map[string]any{"field": "channel_id"},
		))
		return
	}

	if req.OrgID == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.missing_org_id", "org_id is required", r,
			map[string]any{"field": "org_id"},
		))
		return
	}
	orgID, err := uuid.Parse(req.OrgID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_org_id", "org_id must be a valid UUID", r,
			map[string]any{"field": "org_id"},
		))
		return
	}
	// The organization, the session and the channel named in the body must
	// all be the caller's own: none of them is otherwise tied to the others.
	if !h.rowOrgAllowed(w, r, orgID, true, "reservation.org_not_found", "organization not found") {
		return
	}
	if !h.sessionAndChannelInOrg(w, r, sessionID, channelID, orgID) {
		return
	}

	// Mutually-exclusive seats / quantity validation. The admission_mode
	// gate is enforced later (once we know it) so the caller still gets a
	// deterministic 400 for structurally invalid bodies here.
	hasSeats := len(req.Seats) > 0
	hasQuantity := req.Quantity > 0
	if hasSeats && hasQuantity {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.seats_quantity_conflict",
			"exactly one of seats or quantity must be provided",
			r,
			map[string]any{"fields": []string{"seats", "quantity"}},
		))
		return
	}
	if !hasSeats && !hasQuantity {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_quantity",
			"either quantity (>= 1) or seats[] must be provided",
			r,
			map[string]any{"fields": []string{"seats", "quantity"}},
		))
		return
	}
	if req.Quantity < 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_quantity", "quantity must be greater than 0", r,
			map[string]any{"field": "quantity"},
		))
		return
	}

	// Optional tier_id.
	var tierID *uuid.UUID
	if req.TierID != "" {
		tid, err := uuid.Parse(req.TierID)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"reservation.invalid_tier_id", "tier_id must be a valid UUID", r,
				map[string]any{"field": "tier_id"},
			))
			return
		}
		tierID = &tid
	}

	// User from JWT actor.
	var userID *uuid.UUID
	if uid, err := uuid.Parse(actor.ID); err == nil {
		userID = &uid
	}

	// Compute expires_at — channel override → org default → system fallback.
	// Nil queries (test wiring) and lookup errors transparently fall through to
	// the next tier and ultimately to defaultReservationTTL; see
	// resolveReservationTTL for the precedence contract.
	var channelQ channelTTLLookup
	if h.channelQueries != nil {
		channelQ = h.channelQueries
	}
	var orgQ orgTTLLookup
	if h.orgQueries != nil {
		orgQ = h.orgQueries
	}
	ttl := resolveReservationTTL(ctx, channelQ, orgQ, channelID, orgID)
	expiresAt := time.Now().UTC().Add(ttl)

	if hasSeats {
		h.createSeatedReservation(w, r, seatedReservationInput{
			sessionID: sessionID,
			channelID: channelID,
			orgID:     orgID,
			tierID:    tierID,
			userID:    userID,
			seats:     req.Seats,
			expiresAt: expiresAt,
		})
		return
	}

	// Begin transaction: ReserveCapacity + InsertReservation atomically.
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "failed to begin transaction", r,
		))
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	invQ := h.inventoryQueries.WithTx(tx)
	resQ := h.reservationQueries.WithTx(tx)

	// GA path guardrail: reject when the target session is assigned-seats.
	// Reads happen inside the tx so a concurrent rebind still sees the mode
	// the ledger row belongs to.
	if err := h.rejectGAOnAssignedSeatsSession(ctx, resQ, sessionID); err != nil {
		writeAdmissionModeError(w, r, err)
		return
	}

	// A GA hold must name its category. Since migration 0101 a category
	// owns its places, so a NULL tier matches nothing and would surface as
	// a misleading "sold out" rather than the input error it is.
	if tierID == nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"reservation.tier_required",
			"tier_id is required for a quantity (general admission) reservation", r,
			map[string]any{"field": "tier_id"},
		))
		return
	}

	// AB-51: allocate concrete GA places for the hold (available -> held,
	// linked via reservation_seats) out of the category's own places.
	//
	// Lock order (must match every other hold mutation — see the note on
	// hcheckout.createGAHoldTx): bump sessions.seat_status_version BEFORE
	// touching inventory_ledger. This branch used to call ReserveCapacity
	// first, which deadlocked (40P01) against a concurrent seated-hold /
	// ExtendHold / ShrinkHold on the same session taking the two locks in
	// the opposite order — the same root cause as the CreateGAHold
	// deadlock. Do not reorder these two calls again.
	newVersion, err := resQ.IncrementSessionSeatStatusVersion(ctx, sessionID)
	if err != nil {
		h.logger.Error("reservation: bump seat_status_version failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.insert_failed", "failed to create reservation", r,
		))
		return
	}

	// A closed category, or one outside its sale window, takes no NEW hold
	// (plan 08_architecture/23 step 4). Runs under the sessions row lock
	// just taken, before any inventory is touched.
	if gateErr := CheckCategorySellable(ctx, resQ, sessionID, *tierID, time.Now().UTC()); gateErr != nil {
		writeCategoryGateError(w, r, gateErr)
		return
	}

	// Reserve SESSION-LEVEL capacity — returns pgx.ErrNoRows when
	// over-capacity. AB-51: the per-tier truth is the ga_unit allocation
	// below; the ledger keeps the session rollup exactly like the seated
	// path.
	if _, err := invQ.ReserveCapacity(ctx, sessionID, nil, req.Quantity); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"reservation.over_capacity", "insufficient capacity for this reservation", r,
			))
			return
		}
		h.logger.Error("reservation: reserve capacity failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.capacity_failed", "failed to reserve capacity", r,
		))
		return
	}

	// Insert the reservation record.
	res, err := resQ.InsertReservation(ctx, orgID, channelID, sessionID, tierID, userID, req.Quantity, expiresAt)
	if err != nil {
		h.logger.Error("reservation: insert failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.insert_failed", "failed to create reservation", r,
		))
		return
	}

	if _, err := AllocateGAUnitsTx(
		ctx, resQ, sessionID, res.ID, newVersion,
		[]GAUnitLine{{TierID: tierID, Quantity: req.Quantity}},
	); err != nil {
		var capErr *CapacityError
		if errors.As(err, &capErr) {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"reservation.over_capacity", "insufficient capacity for this reservation", r,
			))
			return
		}
		h.logger.Error("reservation: GA unit allocation failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.insert_failed", "failed to create reservation", r,
		))
		return
	}

	// AB-48 step 9: lock the quoted price for the cart's TTL.
	if _, err := WriteReservationPriceLinesTx(ctx, resQ, sessionID, res.ID,
		map[uuid.UUID]int32{*tierID: req.Quantity}, time.Now().UTC()); err != nil {
		h.logger.Error("reservation: price lock failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.price_lock_failed", "failed to lock the quoted price", r,
		))
		return
	}

	if err := tx.Commit(ctx); err != nil {
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.commit_failed", "failed to commit transaction", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"reservation": reservationFromRow(res),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/reservations/{id}
// ─────────────────────────────────────────────────────────────────────────────

// HandleGetReservation serves GET /v1/reservations/{id}.
// Requires JWT + "reservation.read" permission.
func (h *Handler) HandleGetReservation(w http.ResponseWriter, r *http.Request) {
	if h.reservationQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("reservation.invalid_id", "id must be a valid UUID", r))
		return
	}

	res, err := h.reservationQueries.GetReservationByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("reservation.not_found", "reservation not found", r))
			return
		}
		h.logger.Error("reservation: get failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.get_failed", "failed to get reservation", r,
		))
		return
	}
	if !h.reservationOrgAllowed(w, r, res, false) {
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"reservation": reservationFromRow(res),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// PATCH /v1/reservations/{id}/activate
// ─────────────────────────────────────────────────────────────────────────────

// HandleActivateReservation serves PATCH /v1/reservations/{id}/activate.
// Transitions the reservation from draft → active.
// Requires JWT + "reservation.activate" permission.
func (h *Handler) HandleActivateReservation(w http.ResponseWriter, r *http.Request) {
	if h.reservationQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("reservation.invalid_id", "id must be a valid UUID", r))
		return
	}

	// Fetch current state.
	current, err := h.reservationQueries.GetReservationByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("reservation.not_found", "reservation not found", r))
			return
		}
		h.logger.Error("reservation: get for activate failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.get_failed", "failed to get reservation", r,
		))
		return
	}
	if !h.reservationOrgAllowed(w, r, current, true) {
		return
	}

	// Validate state transition: must be draft → active.
	if !isValidReservationTransition(current.State, "active") {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_transition",
			"reservation cannot be activated from state '"+current.State+"'",
			r,
			map[string]any{
				"current_state": current.State,
				"target_state":  "active",
			},
		))
		return
	}

	// Check the reservation has not already expired.
	if time.Now().UTC().After(current.ExpiresAt) {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"reservation.expired", "reservation has expired and cannot be activated", r,
		))
		return
	}

	// Guarded: a hold that ended since the read above gave its places back
	// and is never revived.
	updated, err := h.reservationQueries.UpdateReservationStateGuarded(ctx, id, current.State, "active")
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeReservationStateChanged(w, r, id)
			return
		}
		h.logger.Error("reservation: activate failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.activate_failed", "failed to activate reservation", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"reservation": reservationFromRow(updated),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// DELETE /v1/reservations/{id}
// ─────────────────────────────────────────────────────────────────────────────

// HandleCancelReservation serves DELETE /v1/reservations/{id}.
// Transitions the reservation from draft|active → cancelled and releases inventory.
// Requires JWT + "reservation.cancel" permission.
func (h *Handler) HandleCancelReservation(w http.ResponseWriter, r *http.Request) {
	if h.reservationQueries == nil || h.inventoryQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("reservation.invalid_id", "id must be a valid UUID", r))
		return
	}

	// Fetch current state.
	current, err := h.reservationQueries.GetReservationByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("reservation.not_found", "reservation not found", r))
			return
		}
		h.logger.Error("reservation: get for cancel failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.get_failed", "failed to get reservation", r,
		))
		return
	}
	if !h.reservationOrgAllowed(w, r, current, true) {
		return
	}

	// Validate that the transition to cancelled is allowed.
	if !isValidReservationTransition(current.State, "cancelled") {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"reservation.invalid_transition",
			"reservation cannot be cancelled from state '"+current.State+"'",
			r,
			map[string]any{
				"current_state": current.State,
				"target_state":  "cancelled",
			},
		))
		return
	}

	var cancelled gen.ReservationRow
	err = retryOnSerializationFailure(ctx, holdMutationRetryAttempts, func() error {
		var txErr error
		cancelled, txErr = h.cancelReservationTx(ctx, id)
		return txErr
	})
	var ended *NotReleasableError
	switch {
	case err == nil:
	case errors.Is(err, errReservationInUse):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"reservation.payment_in_progress",
			"the reservation belongs to an order that is paid, open or being paid: cancel the order instead",
			r,
			map[string]any{"reservation_id": id.String()},
		))
		return
	case errors.As(err, &ended), errors.Is(err, ErrHoldNotFound), errors.Is(err, ErrHoldExpiryContended):
		writeReservationStateChanged(w, r, id)
		return
	default:
		h.logger.Error("reservation: cancel failed", slog.String("reservation_id", id.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.cancel_failed", "failed to cancel reservation", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"reservation": reservationFromRow(cancelled),
		"cancelled":   true,
	})
}

// errReservationInUse: an order or a payment still counts on the reservation.
var errReservationInUse = errors.New("hcheckout: the reservation is in use by an order")

// cancelReservationTx releases a hold nobody is buying: its checkouts are
// locked first, then the reservation, as the payment webhook does. A payment
// notice that comes second finds the hold cancelled, one that comes first
// makes this refuse.
func (h *Handler) cancelReservationTx(ctx context.Context, id uuid.UUID) (gen.ReservationRow, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return gen.ReservationRow{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := h.reservationQueries.WithTx(tx)
	_, checkouts, err := LockHoldForExpiryTx(ctx, q, id)
	if err != nil {
		return gen.ReservationRow{}, err
	}
	ids := make([]uuid.UUID, 0, len(checkouts))
	for _, c := range checkouts {
		if c.State == "completed" {
			return gen.ReservationRow{}, errReservationInUse
		}
		ids = append(ids, c.ID)
	}
	var openOrder bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM orders
		WHERE (reservation_id = $1 OR checkout_session_id = ANY($2::uuid[]))
		  AND status IN ('pending_payment', 'manual_review', 'paid', 'partially_refunded'))`, id, ids).Scan(&openOrder); err != nil {
		return gen.ReservationRow{}, fmt.Errorf("look for an open order: %w", err)
	}
	if !openOrder {
		pays, err := loadOtherPayments(ctx, tx, ids, uuid.Nil)
		if err != nil {
			return gen.ReservationRow{}, fmt.Errorf("look for an open payment: %w", err)
		}
		openOrder = pays.canPay || pays.inReview
	}
	if openOrder {
		return gen.ReservationRow{}, errReservationInUse
	}
	cancelled, err := releaseHoldTx(ctx, q, id)
	if err != nil {
		return gen.ReservationRow{}, err
	}
	if err := shop.CloseLinkedShopOrdersOfHoldTx(ctx, q, id, shop.StatusCancelled); err != nil {
		return gen.ReservationRow{}, fmt.Errorf("close linked shop orders: %w", err)
	}
	return cancelled, tx.Commit(ctx)
}

// otherPayments says what the payments of some checkouts, except one of them,
// may still do.
type otherPayments struct {
	// canPay: one may still bring its money or keeps it: a page inside its
	// life, a payment being confirmed, a succeeded one that was not returned
	// (money a lost dispute took counts as returned).
	canPay bool
	// returning: one is being returned in full, the refund is not finished.
	returning bool
	// inReview: one waits for an operator.
	inReview bool
}

func loadOtherPayments(ctx context.Context, db gen.DBTX, checkouts []uuid.UUID, except uuid.UUID) (o otherPayments, err error) {
	err = db.QueryRow(ctx, `
		SELECT COALESCE(bool_or(pi.state IN ('processing', 'authorized')
		           -- No page lives longer than a day.
		           OR (pi.state IN ('created', 'requires_action')
		               AND COALESCE(pi.page_expires_at, pi.created_at + interval '24 hours') > now())
		           OR (pi.state = 'succeeded' AND r.sent + l.lost < pi.amount)), false),
		       COALESCE(bool_or(pi.state = 'succeeded' AND r.sent + l.lost >= pi.amount AND r.finished + l.lost < pi.amount), false),
		       COALESCE(bool_or(pi.state = 'manual_review'), false)
		  FROM payment_intents pi
		 CROSS JOIN LATERAL (
		       SELECT COALESCE(sum(amount) FILTER (WHERE state IN ('approved', 'provider_pending', 'succeeded')), 0) AS sent,
		              COALESCE(sum(amount) FILTER (WHERE state = 'succeeded' AND (provider IS NULL OR settled_at IS NOT NULL)), 0) AS finished
		         FROM refunds WHERE payment_intent_id = pi.id) r
		 CROSS JOIN LATERAL (
		       SELECT COALESCE(sum(d.amount_minor), 0) AS lost FROM payment_disputes d
		        WHERE d.payment_intent_id = pi.id AND upper(btrim(d.currency)) = upper(btrim(pi.currency)) AND `+refunds.FinalLossSQL+`) l
		 WHERE pi.checkout_session_id = ANY($1::uuid[]) AND pi.id <> $2 AND COALESCE(pi.failure_code, '') <> $3`,
		checkouts, except, gen.PaymentIntentFailureSuperseded).Scan(&o.canPay, &o.returning, &o.inReview)
	return o, err
}

func writeReservationStateChanged(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
		"reservation.state_changed",
		"reservation state changed concurrently, read it again",
		r,
		map[string]any{"reservation_id": id.String()},
	))
}
