// promo_codes.go implements the promo code CRUD API and checkout validation
// endpoints (feature #128).
//
// A promo code is a discount voucher scoped to one organization. It can apply
// a fixed amount or percentage discount to an order, with optional restrictions
// on which ticket tiers it applies to, total usage limits, per-customer limits,
// and a validity date window.
//
// Endpoints:
//
//	POST   /v1/organizations/{org_id}/promo-codes        — create (promo.create)
//	GET    /v1/organizations/{org_id}/promo-codes        — list   (promo.read)
//	GET    /v1/organizations/{org_id}/promo-codes/{id}   — get    (promo.read)
//	PATCH  /v1/organizations/{org_id}/promo-codes/{id}   — update (promo.update)
//	DELETE /v1/organizations/{org_id}/promo-codes/{id}   — delete (promo.delete)
//	POST   /v1/checkout/promo-validate                   — validate (promo.validate)
//
// All endpoints are gated by JWT auth + a named permission.
package hcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/promoattempts"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	ticketsdomain "github.com/abhteam/arena_new/apps/backend/internal/domain/tickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// ─────────────────────────────────────────────────────────────────────────────
// Response type
// ─────────────────────────────────────────────────────────────────────────────

// promoCodeResponse is the JSON representation of a single promo code,
// together with its usage so far (uses, discount_total, last_used_at — the
// organizer's report starts here).
type promoCodeResponse struct {
	ID                  string   `json:"id"`
	OrgID               string   `json:"org_id"`
	Code                string   `json:"code"`
	DiscountType        string   `json:"discount_type"`
	DiscountValue       int64    `json:"discount_value"`
	Currency            *string  `json:"currency"`
	AppliesToTierIDs    []string `json:"applies_to_tier_ids"`
	AppliesToSessionIDs []string `json:"applies_to_session_ids"`
	MaxUses             *int32   `json:"max_uses"`
	MaxUsesPerCustomer  *int32   `json:"max_uses_per_customer"`
	ValidFrom           *string  `json:"valid_from"`
	ValidUntil          *string  `json:"valid_until"`
	MinOrderAmount      int64    `json:"min_order_amount"`
	Status              string   `json:"status"`
	Uses                int32    `json:"uses"`
	DiscountTotal       int64    `json:"discount_total"`
	DiscountCurrency    *string  `json:"discount_currency"`
	LastUsedAt          *string  `json:"last_used_at"`
	CreatedAt           string   `json:"created_at"`
	UpdatedAt           string   `json:"updated_at"`
	// Sessions names what AppliesToSessionIDs points at (events, dates, sales
	// end); empty when the code applies to every session.
	Sessions []promoScopeSession `json:"sessions"`
	// Warnings are non-blocking findings about the scope and the window.
	Warnings []promoWarning `json:"warnings"`
}

// promoCodeFromRow converts a PromoCodeRow to a promoCodeResponse. usage is
// the code's tally when the caller has one; nil reads as never used.
// Ensures the id arrays are never nil in JSON output.
func promoCodeFromRow(pc gen.PromoCodeRow, usage *gen.PromoCodeUsageRow) promoCodeResponse {
	tierIDs := pc.AppliesToTierIDs
	if tierIDs == nil {
		tierIDs = []string{}
	}
	sessionIDs := pc.AppliesToSessionIDs
	if sessionIDs == nil {
		sessionIDs = []string{}
	}
	resp := promoCodeResponse{
		ID:                  pc.ID.String(),
		OrgID:               pc.OrgID.String(),
		Code:                pc.Code,
		DiscountType:        pc.DiscountType,
		DiscountValue:       pc.DiscountValue,
		Currency:            pc.Currency,
		AppliesToTierIDs:    tierIDs,
		AppliesToSessionIDs: sessionIDs,
		MaxUses:             pc.MaxUses,
		MaxUsesPerCustomer:  pc.MaxUsesPerCustomer,
		MinOrderAmount:      pc.MinOrderAmount,
		Status:              pc.Status,
		CreatedAt:           pc.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:           pc.UpdatedAt.UTC().Format(time.RFC3339),
		Sessions:            []promoScopeSession{},
		Warnings:            []promoWarning{},
	}
	if pc.ValidFrom != nil {
		s := pc.ValidFrom.UTC().Format(time.RFC3339)
		resp.ValidFrom = &s
	}
	if pc.ValidUntil != nil {
		s := pc.ValidUntil.UTC().Format(time.RFC3339)
		resp.ValidUntil = &s
	}
	if usage != nil {
		resp.Uses = usage.Uses
		resp.DiscountTotal = usage.DiscountTotal
		resp.DiscountCurrency = usage.DiscountCurrency
		if usage.LastUsedAt != nil {
			s := usage.LastUsedAt.UTC().Format(time.RFC3339)
			resp.LastUsedAt = &s
		}
	}
	return resp
}

// promoUsageByID loads the organization's usage tallies keyed by code id.
// A lookup failure is logged and yields an empty map: the list must not fail
// because the report could not be read.
func (h *Handler) promoUsageByID(ctx context.Context, orgID uuid.UUID) map[uuid.UUID]*gen.PromoCodeUsageRow {
	out := map[uuid.UUID]*gen.PromoCodeUsageRow{}
	rows, err := h.promoQueries.ListPromoCodeUsageByOrg(ctx, orgID)
	if err != nil {
		h.logger.Error("promo: usage lookup failed", slog.String("error", err.Error()))
		return out
	}
	for i := range rows {
		out[rows[i].PromoCodeID] = &rows[i]
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Discount math (pure functions — directly testable from package tests)
// ─────────────────────────────────────────────────────────────────────────────

// computeDiscount is a thin forwarder to the pure-domain
// ticketsdomain.ComputeDiscount, kept here so existing in-package call sites
// and tests (promo_128_test.go, pricing_129_test.go, checkout_133_test.go)
// continue to compile unchanged after the feature #186 DDD split. New code
// should call ticketsdomain.ComputeDiscount directly.
func computeDiscount(discountType string, discountValue, orderAmount int64) int64 {
	return ticketsdomain.ComputeDiscount(discountType, discountValue, orderAmount)
}

// TierLine represents one pricing line for promo computation.
// TierID is the UUID string of the ticket tier; Amount is the total for this
// line (unitPrice * qty); SessionID is the UUID string of the event session
// the line sells and Currency its ISO-4217 code. Pass TierID="" for an
// untiered GA line. SessionID and Currency may be empty only where the caller
// genuinely does not know them (the legacy REST checkout, the pre-flight
// validate endpoint) — a session-scoped or currency-bound code then does not
// apply to that line, it is never waved through.
type TierLine struct {
	TierID    string
	Amount    int64
	SessionID string
	Currency  string
}

// ValidatePromoForLines checks whether a promo code is applicable to the
// given order lines and returns the discount limited to the eligible subtotal.
//
// A line is eligible when it passes every restriction the code carries:
//   - applies_to_session_ids (empty = any session of the organization);
//     no eligible line → "promo.session_not_applicable";
//   - currency, for a fixed_amount code that names one (nil = any);
//     no eligible line → "promo.currency_mismatch";
//   - applies_to_tier_ids (empty = any tier);
//     no eligible line → "promo.tier_not_applicable".
//
// The min_order_amount check applies to the eligible subtotal only.
func ValidatePromoForLines(pc gen.PromoCodeRow, lines []TierLine, now time.Time) (int64, string) {
	if pc.Status != "active" {
		return 0, "promo.not_active"
	}
	if pc.ValidFrom != nil && now.Before(*pc.ValidFrom) {
		return 0, "promo.not_yet_valid"
	}
	if pc.ValidUntil != nil && now.After(*pc.ValidUntil) {
		return 0, "promo.expired"
	}

	eligible := lines
	if len(pc.AppliesToSessionIDs) > 0 {
		eligible = linesWhere(eligible, pc.AppliesToSessionIDs, func(l TierLine) string { return l.SessionID })
		if len(eligible) == 0 {
			return 0, "promo.session_not_applicable"
		}
	}
	if pc.DiscountType == "fixed_amount" && pc.Currency != nil && *pc.Currency != "" {
		eligible = linesWhere(eligible, []string{*pc.Currency}, func(l TierLine) string { return l.Currency })
		if len(eligible) == 0 {
			return 0, "promo.currency_mismatch"
		}
	}
	if len(pc.AppliesToTierIDs) > 0 {
		eligible = linesWhere(eligible, pc.AppliesToTierIDs, func(l TierLine) string { return l.TierID })
		if len(eligible) == 0 {
			return 0, "promo.tier_not_applicable"
		}
	}

	var eligibleSubtotal int64
	for _, l := range eligible {
		eligibleSubtotal += l.Amount
	}
	if len(pc.AppliesToTierIDs) > 0 && eligibleSubtotal == 0 {
		// Pre-0108 contract: a tier-restricted code with nothing priced on
		// its tiers is "not applicable", not "below the minimum".
		return 0, "promo.tier_not_applicable"
	}
	if eligibleSubtotal < pc.MinOrderAmount {
		return 0, "promo.invalid_order_amount"
	}
	return computeDiscount(pc.DiscountType, pc.DiscountValue, eligibleSubtotal), ""
}

// PromoAppliesToLine reports whether a line is one the code's discount is
// calculated on: the restrictions ValidatePromoForLines filters by. A discount
// is spread over these lines only.
func PromoAppliesToLine(pc gen.PromoCodeRow, l TierLine) bool {
	in := func(allowed []string, key string) bool {
		return key != "" && slices.Contains(allowed, key)
	}
	if len(pc.AppliesToSessionIDs) > 0 && !in(pc.AppliesToSessionIDs, l.SessionID) {
		return false
	}
	if pc.DiscountType == "fixed_amount" && pc.Currency != nil && *pc.Currency != "" && l.Currency != *pc.Currency {
		return false
	}
	return len(pc.AppliesToTierIDs) == 0 || in(pc.AppliesToTierIDs, l.TierID)
}

// linesWhere keeps the lines whose key is in allowed. A line with an empty
// key never matches: an unknown session or currency cannot satisfy a scope.
func linesWhere(lines []TierLine, allowed []string, key func(TierLine) string) []TierLine {
	set := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		set[a] = struct{}{}
	}
	out := make([]TierLine, 0, len(lines))
	for _, l := range lines {
		if k := key(l); k != "" {
			if _, ok := set[k]; ok {
				out = append(out, l)
			}
		}
	}
	return out
}

// TierLinesFromPricingLines converts priced checkout lines into the
// tier-aware promo input — the ONLY way the confirm/recovery paths may
// feed ValidatePromoForLines (real per-line amounts, never a split).
// The lines carry no session or currency; prefer TierLinesForSession
// wherever the caller knows them.
func TierLinesFromPricingLines(lines []PricingLineInput) []TierLine {
	return TierLinesForSession(lines, "", "")
}

// TierLinesForSession is TierLinesFromPricingLines for lines that all sell
// one event session in one currency — every checkout the platform prices.
func TierLinesForSession(lines []PricingLineInput, sessionID, currency string) []TierLine {
	out := make([]TierLine, 0, len(lines))
	for _, l := range lines {
		out = append(out, TierLine{
			TierID: l.TierID, Amount: l.UnitPrice * int64(l.Quantity),
			SessionID: sessionID, Currency: currency,
		})
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/organizations/{org_id}/promo-codes
// ─────────────────────────────────────────────────────────────────────────────

// createPromoCodeRequest is the request body for POST /v1/organizations/{org_id}/promo-codes.
type createPromoCodeRequest struct {
	Code                string   `json:"code"`
	DiscountType        string   `json:"discount_type"`
	DiscountValue       int64    `json:"discount_value"`
	Currency            string   `json:"currency"`
	AppliesToTierIDs    []string `json:"applies_to_tier_ids"`
	AppliesToSessionIDs []string `json:"applies_to_session_ids"`
	MaxUses             *int32   `json:"max_uses"`
	MaxUsesPerCustomer  *int32   `json:"max_uses_per_customer"`
	ValidFrom           *string  `json:"valid_from"`
	ValidUntil          *string  `json:"valid_until"`
	MinOrderAmount      int64    `json:"min_order_amount"`
	Status              string   `json:"status"`
}

// HandleCreatePromoCode serves POST /v1/organizations/{org_id}/promo-codes.
// Requires JWT + "promo.create" permission.
func (h *Handler) HandleCreatePromoCode(w http.ResponseWriter, r *http.Request) {
	if h.promoQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.empty_body", "request body is required", r))
		return
	}

	var req createPromoCodeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.invalid_json", "request body is not valid JSON", r))
		return
	}

	req.Code = strings.TrimSpace(req.Code)
	if req.Code == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_code", "code is required", r,
			map[string]any{"field": "code"},
		))
		return
	}

	if req.DiscountType != "percent" && req.DiscountType != "fixed_amount" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_discount_type", "discount_type must be 'percent' or 'fixed_amount'", r,
			map[string]any{"field": "discount_type"},
		))
		return
	}
	if req.DiscountValue <= 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_discount_value", "discount_value must be greater than 0", r,
			map[string]any{"field": "discount_value"},
		))
		return
	}
	if req.DiscountType == "percent" && (req.DiscountValue < 1 || req.DiscountValue > 100) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_discount_value", "discount_value for percent type must be between 1 and 100", r,
			map[string]any{"field": "discount_value"},
		))
		return
	}

	if req.AppliesToTierIDs == nil {
		req.AppliesToTierIDs = []string{}
	}
	if req.AppliesToSessionIDs == nil {
		req.AppliesToSessionIDs = []string{}
	}
	req.Status = strings.TrimSpace(req.Status)
	if req.Status == "" {
		req.Status = "active"
	}
	if !validPromoStatus(req.Status) {
		writeInvalidPromoStatus(w, r)
		return
	}

	scope, ok := h.checkPromoScope(ctx, w, r, orgID, promoScopeInput{
		DiscountType: req.DiscountType, Currency: &req.Currency,
		SessionIDs: req.AppliesToSessionIDs, TierIDs: req.AppliesToTierIDs,
	})
	if !ok {
		return
	}

	var validFrom, validUntil *time.Time
	if req.ValidFrom != nil {
		t, err := time.Parse(time.RFC3339, *req.ValidFrom)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"promo.invalid_valid_from", "valid_from must be RFC3339 format", r,
				map[string]any{"field": "valid_from"},
			))
			return
		}
		validFrom = &t
	}
	if req.ValidUntil != nil {
		t, err := time.Parse(time.RFC3339, *req.ValidUntil)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"promo.invalid_valid_until", "valid_until must be RFC3339 format", r,
				map[string]any{"field": "valid_until"},
			))
			return
		}
		validUntil = &t
	}

	pc, err := h.promoQueries.InsertPromoCode(ctx,
		orgID, req.Code, req.DiscountType, req.DiscountValue,
		req.AppliesToTierIDs, req.AppliesToSessionIDs, *scope.Currency,
		req.MaxUses, req.MaxUsesPerCustomer,
		validFrom, validUntil, req.MinOrderAmount, req.Status,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"promo.duplicate",
				"a promo code with that code already exists in this organization",
				r,
			))
			return
		}
		h.logger.Error("promo: insert failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.insert_failed", "failed to create promo code", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"promo_code": h.promoCodeWithScope(pc, nil, h.loadPromoScopeRows(ctx, orgID, []gen.PromoCodeRow{pc}), time.Now().UTC()),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/organizations/{org_id}/promo-codes
// ─────────────────────────────────────────────────────────────────────────────

// HandleListPromoCodes serves GET /v1/organizations/{org_id}/promo-codes.
// Requires JWT + "promo.read" permission.
func (h *Handler) HandleListPromoCodes(w http.ResponseWriter, r *http.Request) {
	if h.promoQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}

	rows, err := h.promoQueries.ListPromoCodesByOrg(ctx, orgID)
	if err != nil {
		h.logger.Error("promo: list failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.list_failed", "failed to list promo codes", r,
		))
		return
	}

	usage := h.promoUsageByID(ctx, orgID)
	scopeRows := h.loadPromoScopeRows(ctx, orgID, rows)
	now := time.Now().UTC()
	result := make([]promoCodeResponse, 0, len(rows))
	for _, pc := range rows {
		result = append(result, h.promoCodeWithScope(pc, usage[pc.ID], scopeRows, now))
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"promo_codes": result})
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /v1/organizations/{org_id}/promo-codes/{id}
// ─────────────────────────────────────────────────────────────────────────────

// HandleGetPromoCode serves GET /v1/organizations/{org_id}/promo-codes/{id}.
// Requires JWT + "promo.read" permission.
func (h *Handler) HandleGetPromoCode(w http.ResponseWriter, r *http.Request) {
	if h.promoQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	pcID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	pc, err := h.promoQueries.GetPromoCodeByID(ctx, pcID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("promo.not_found", "promo code not found", r))
			return
		}
		h.logger.Error("promo: get failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.get_failed", "failed to get promo code", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"promo_code": h.promoCodeWithScope(pc, h.promoUsageByID(ctx, orgID)[pc.ID],
			h.loadPromoScopeRows(ctx, orgID, []gen.PromoCodeRow{pc}), time.Now().UTC()),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// PATCH /v1/organizations/{org_id}/promo-codes/{id}
// ─────────────────────────────────────────────────────────────────────────────

// updatePromoCodeRequest is the request body for PATCH .../promo-codes/{id}.
// All fields are optional; empty/nil values leave the existing value unchanged.
type updatePromoCodeRequest struct {
	DiscountType        string   `json:"discount_type"`
	DiscountValue       *int64   `json:"discount_value"`
	Currency            *string  `json:"currency"`
	AppliesToTierIDs    []string `json:"applies_to_tier_ids"`
	AppliesToSessionIDs []string `json:"applies_to_session_ids"`
	MaxUses             *int32   `json:"max_uses"`
	MaxUsesPerCustomer  *int32   `json:"max_uses_per_customer"`
	ValidFrom           *string  `json:"valid_from"`
	ValidUntil          *string  `json:"valid_until"`
	MinOrderAmount      *int64   `json:"min_order_amount"`
	Status              string   `json:"status"`
}

// HandleUpdatePromoCode serves PATCH /v1/organizations/{org_id}/promo-codes/{id}.
// Requires JWT + "promo.update" permission.
func (h *Handler) HandleUpdatePromoCode(w http.ResponseWriter, r *http.Request) {
	if h.promoQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	pcID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.empty_body", "request body is required", r))
		return
	}

	var req updatePromoCodeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.invalid_json", "request body is not valid JSON", r))
		return
	}

	req.Status = strings.TrimSpace(req.Status)
	if req.Status != "" && !validPromoStatus(req.Status) {
		writeInvalidPromoStatus(w, r)
		return
	}

	req.DiscountType = strings.TrimSpace(req.DiscountType)
	if req.DiscountType != "" && req.DiscountType != "percent" && req.DiscountType != "fixed_amount" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_discount_type", "discount_type must be 'percent' or 'fixed_amount'", r,
			map[string]any{"field": "discount_type"},
		))
		return
	}

	var validFrom, validUntil *time.Time
	if req.ValidFrom != nil {
		t, err := time.Parse(time.RFC3339, *req.ValidFrom)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"promo.invalid_valid_from", "valid_from must be RFC3339 format", r,
				map[string]any{"field": "valid_from"},
			))
			return
		}
		validFrom = &t
	}
	if req.ValidUntil != nil {
		t, err := time.Parse(time.RFC3339, *req.ValidUntil)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"promo.invalid_valid_until", "valid_until must be RFC3339 format", r,
				map[string]any{"field": "valid_until"},
			))
			return
		}
		validUntil = &t
	}

	// The scope check needs the discount type the row will END UP with: a
	// PATCH that turns a percent code into fixed_amount must name a currency.
	current, err := h.promoQueries.GetPromoCodeByID(ctx, pcID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("promo.not_found", "promo code not found", r))
			return
		}
		h.logger.Error("promo: update lookup failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.update_failed", "failed to update promo code", r,
		))
		return
	}
	effectiveType := req.DiscountType
	if effectiveType == "" {
		effectiveType = current.DiscountType
	}
	effectiveCurrency := req.Currency
	if effectiveCurrency == nil && effectiveType != current.DiscountType {
		// Type changed without a currency in the body: judge the stored one.
		stored := ""
		if current.Currency != nil {
			stored = *current.Currency
		}
		effectiveCurrency = &stored
	}
	scope, ok := h.checkPromoScope(ctx, w, r, orgID, promoScopeInput{
		DiscountType: effectiveType, Currency: effectiveCurrency,
		SessionIDs: req.AppliesToSessionIDs, TierIDs: req.AppliesToTierIDs,
	})
	if !ok {
		return
	}

	updated, err := h.promoQueries.UpdatePromoCode(ctx,
		pcID, orgID,
		req.DiscountType, req.DiscountValue, req.AppliesToTierIDs, req.AppliesToSessionIDs, scope.Currency,
		req.MaxUses, req.MaxUsesPerCustomer,
		validFrom, validUntil,
		req.MinOrderAmount, req.Status,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("promo.not_found", "promo code not found", r))
			return
		}
		h.logger.Error("promo: update failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.update_failed", "failed to update promo code", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"promo_code": h.promoCodeWithScope(updated, h.promoUsageByID(ctx, orgID)[updated.ID],
			h.loadPromoScopeRows(ctx, orgID, []gen.PromoCodeRow{updated}), time.Now().UTC()),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// DELETE /v1/organizations/{org_id}/promo-codes/{id}
// ─────────────────────────────────────────────────────────────────────────────

// HandleDeletePromoCode serves DELETE /v1/organizations/{org_id}/promo-codes/{id}.
// Performs a soft-delete (sets deleted_at = now()).
// Requires JWT + "promo.delete" permission.
func (h *Handler) HandleDeletePromoCode(w http.ResponseWriter, r *http.Request) {
	if h.promoQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	pcID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	deleted, err := h.promoQueries.SoftDeletePromoCode(ctx, pcID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("promo.not_found", "promo code not found", r))
			return
		}
		h.logger.Error("promo: soft-delete failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.delete_failed", "failed to delete promo code", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"promo_code": promoCodeFromRow(deleted, nil),
		"deleted":    true,
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /v1/checkout/promo-validate
// ─────────────────────────────────────────────────────────────────────────────

// validatePromoCodeRequest is the request body for POST /v1/checkout/promo-validate.
type validatePromoCodeRequest struct {
	OrgID       string   `json:"org_id"`
	Code        string   `json:"code"`
	OrderAmount int64    `json:"order_amount"`
	UserID      string   `json:"user_id"`
	TierIDs     []string `json:"tier_ids"`   // optional; UUIDs of tiers in cart
	SessionID   string   `json:"session_id"` // optional; the session the cart sells
	Currency    string   `json:"currency"`   // optional; the cart's currency
}

// HandleValidatePromoCode serves POST /v1/checkout/promo-validate.
// Validates a promo code against the given order and computes the discount.
// Requires JWT + "promo.validate" permission.
//
// Validation steps:
//  1. Look up the code via GetPromoCodeByCode (org_id + code)
//  2. Check status, validity window, and min order amount
//  3. Count total redemptions — if max_uses set and exhausted → 409
//  4. Count user redemptions if user_id provided — if per-customer limit exceeded → 409
//  5. Return discount computation result
func (h *Handler) HandleValidatePromoCode(w http.ResponseWriter, r *http.Request) {
	if h.promoQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.empty_body", "request body is required", r))
		return
	}

	var req validatePromoCodeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("promo.invalid_json", "request body is not valid JSON", r))
		return
	}

	req.Code = strings.TrimSpace(req.Code)
	if req.Code == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_code", "code is required", r,
			map[string]any{"field": "code"},
		))
		return
	}

	orgID, err := uuid.Parse(req.OrgID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"promo.invalid_org_id", "org_id must be a valid UUID", r,
			map[string]any{"field": "org_id"},
		))
		return
	}

	if !h.rowOrgAllowed(w, r, orgID, false, "promo.not_found", "promo code not found") {
		return
	}

	// Every verdict below is journaled (migration 0166); the write is
	// asynchronous and never changes the answer.
	journal := func(row *gen.PromoCodeRow, errCode string) {
		a := promoattempts.Attempt{
			OrgID: orgID, Surface: promoattempts.SurfaceOrgValidate, Code: req.Code,
			SessionIDs: []string{strings.TrimSpace(req.SessionID)}, ErrCode: errCode,
			ClientIP: httputil.TrustedClientIP(r, 0), CartKey: "validate:" + strings.TrimSpace(req.UserID),
		}
		if row != nil {
			a.PromoCodeID = row.ID
		}
		h.promoRec.Record(ctx, a)
	}

	// Step 1: look up the promo code.
	pc, err := h.promoQueries.GetPromoCodeByCode(ctx, orgID, req.Code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			journal(nil, "promo.not_found")
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("promo.not_found", "promo code not found", r))
			return
		}
		h.logger.Error("promo: validate lookup failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"promo.lookup_failed", "failed to look up promo code", r,
		))
		return
	}

	// Step 2: validate status, dates, tier applicability, and minimum order amount.
	// The pre-flight endpoint carries ONE order_amount, not per-line
	// amounts. It is treated as a single line: eligible when the code is
	// unrestricted or at least one supplied tier is whitelisted; the
	// discount is computed on order_amount exactly once (pass-7 review:
	// one line per tier multiplied the eligible subtotal). Callers that
	// need per-line accuracy use GET /v1/checkout/quote or the confirm.
	lineTier := ""
	if len(pc.AppliesToTierIDs) > 0 {
		allowed := make(map[string]struct{}, len(pc.AppliesToTierIDs))
		for _, tid := range pc.AppliesToTierIDs {
			allowed[tid] = struct{}{}
		}
		for _, tid := range req.TierIDs {
			if _, ok := allowed[tid]; ok {
				lineTier = tid
				break
			}
		}
		if lineTier == "" {
			// Nothing supplied matches (including an empty tier_ids list —
			// a restricted code is never bypassed by omitting the tiers).
			lineTier = "__no_eligible_tier__"
		}
	}
	discountAmount, errCode := ValidatePromoForLines(pc, []TierLine{{
		TierID: lineTier, Amount: req.OrderAmount,
		SessionID: strings.TrimSpace(req.SessionID), Currency: strings.ToUpper(strings.TrimSpace(req.Currency)),
	}}, time.Now().UTC())
	if errCode != "" {
		journal(&pc, errCode)
		var msg string
		switch errCode {
		case "promo.not_active":
			msg = "promo code is not active"
		case "promo.not_yet_valid":
			msg = "promo code is not yet valid"
		case "promo.expired":
			msg = "promo code has expired"
		case "promo.invalid_order_amount":
			msg = "order amount does not meet the minimum required for this promo code"
		case "promo.tier_not_applicable":
			msg = "promo code is not applicable to the selected ticket tiers"
		case "promo.session_not_applicable":
			msg = "promo code is not valid for this event session"
			if hint := PromoScopeHint(ctx, h.promoQueries, pc, time.Now().UTC()); hint != "" {
				msg += ". The code works on: " + hint
			}
		case "promo.currency_mismatch":
			msg = "promo code is in a different currency than this order"
		default:
			msg = "promo code cannot be applied to this order"
		}
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope(errCode, msg, r))
		return
	}

	// Step 3: check total redemption limit.
	if pc.MaxUses != nil {
		count, err := h.promoQueries.CountPromoCodeRedemptions(ctx, pc.ID)
		if err != nil {
			h.logger.Error("promo: count redemptions failed", slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"promo.count_failed", "failed to count redemptions", r,
			))
			return
		}
		if count >= *pc.MaxUses {
			journal(&pc, "promo.exhausted")
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"promo.exhausted", "this promo code has reached its maximum number of uses", r,
			))
			return
		}
	}

	// Step 4: check per-customer redemption limit.
	if pc.MaxUsesPerCustomer != nil && req.UserID != "" {
		userID, err := uuid.Parse(req.UserID)
		if err == nil {
			// Only enforce if the user_id parses — anonymous users get a pass.
			userCount, err := h.promoQueries.CountUserRedemptions(ctx, pc.ID, userID)
			if err != nil {
				h.logger.Error("promo: count user redemptions failed", slog.String("error", err.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
					"promo.count_failed", "failed to count user redemptions", r,
				))
				return
			}
			if userCount >= *pc.MaxUsesPerCustomer {
				journal(&pc, "promo.per_customer_limit")
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
					"promo.per_customer_limit",
					"you have already used this promo code the maximum number of times",
					r,
				))
				return
			}
		}
	}

	// Step 5: return the validated discount.
	finalAmount := req.OrderAmount - discountAmount
	journal(&pc, "")

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"valid":           true,
		"discount_amount": discountAmount,
		"final_amount":    finalAmount,
		"promo_code":      promoCodeFromRow(pc, nil),
	})
}
