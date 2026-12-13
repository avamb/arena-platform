// ticket_tiers.go implements the ticket tier CRUD API endpoints (feature #127).
package hcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	catalogdomain "github.com/abhteam/arena_new/apps/backend/internal/domain/catalog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/gaquota"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/priceresolve"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
)

// Admission modes the category rules branch on (plan 08_architecture/23).
const (
	admissionGeneralAdmission = "general_admission"
	admissionAssignedSeats    = "assigned_seats"
)

// Refusals of the tier-create transaction, read back by HandleCreateTier.
var (
	// errTierSoldExternally: the session is sold by a partner box office
	// (sessions.sales_mode = 'external', migration 0221), read under the
	// session row lock.
	errTierSoldExternally = errors.New("hcatalog: session is sold by a partner box office")
	// errTierSessionGone: the session row vanished before its lock.
	errTierSessionGone = errors.New("hcatalog: session not found")
)

// ValidPricingModes lists the allowed pricing_mode values.
var ValidPricingModes = map[string]bool{
	string(catalogdomain.PricingModeFixed): true,
	string(catalogdomain.PricingModeFree):  true,
	string(catalogdomain.PricingModePWYW):  true,
}

// ValidatePricingMode enforces pricing-mode invariants. Returns (errorCode,
// errorMessage) on failure, ("", "") on success. Exported so httpserver
// shims and tests can call it without importing the domain layer.
func ValidatePricingMode(mode string, priceAmount int64, pwywMin, pwywMax *int64) (string, string) {
	return catalogdomain.ValidatePricingMode(mode, priceAmount, pwywMin, pwywMax)
}

// ─────────────────────────────────────────────────────────────────────────────
// Response type
// ─────────────────────────────────────────────────────────────────────────────

type tierResponse struct {
	ID              string  `json:"id"`
	SessionID       string  `json:"session_id"`
	Name            string  `json:"name"`
	PricingMode     string  `json:"pricing_mode"`
	PriceAmount     int64   `json:"price_amount"`
	Currency        string  `json:"currency"`
	PwywMin         *int64  `json:"pwyw_min"`
	PwywMax         *int64  `json:"pwyw_max"`
	Capacity        *int32  `json:"capacity"`
	SaleWindowStart *string `json:"sale_window_start"`
	SaleWindowEnd   *string `json:"sale_window_end"`
	SortOrder       int32   `json:"sort_order"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	// AB-48 step 3: inventory bound to this category (list endpoint only):
	// physical seats with this tier and GA units in this tier's pool.
	SeatCount   *int64 `json:"seat_count,omitempty"`
	GAUnitCount *int64 `json:"ga_unit_count,omitempty"`
	// IsOpen is false for a category an operator closed: it accepts no new
	// holds, while places already held or sold are untouched and an order
	// already placed can still be paid (migration 0101, decision 1).
	IsOpen bool `json:"is_open"`
	// Kind is "seated" when the category's places come from the plan
	// geometry (its quantity is read-only) and "ga" when it owns General
	// Admission places. Derived, never stored. List endpoint only.
	Kind *string `json:"kind,omitempty"`
	// Quantity / Held / Sold / Available are the category's own place
	// counters (plan 08_architecture/23 step 5). Quantity is how many
	// places it owns — the quota mechanism keeps ticket_tiers.capacity
	// equal to it. List endpoint only; absent for a category that owns no
	// place at all.
	Quantity  *int32 `json:"quantity,omitempty"`
	Held      *int32 `json:"held,omitempty"`
	Sold      *int32 `json:"sold,omitempty"`
	Available *int32 `json:"available,omitempty"`
	// NextTierID is the category this one hands its free places to when its
	// sale window closes (migration 0112). List endpoint only.
	NextTierID *string `json:"next_tier_id,omitempty"`
	// SellLimit is how many tickets this category sells before its places
	// pass to NextTierID (migration 0114). List endpoint only.
	SellLimit *int32 `json:"sell_limit,omitempty"`
	// CurrentPrice is the price buyers pay NOW: the scheduled window in force
	// (AB-48), else the base price_amount. NextPriceChangeAt is when it next
	// changes, if known. List endpoint only; both were documented in the
	// OpenAPI schema long before the handler filled them.
	CurrentPrice      *int64  `json:"current_price,omitempty"`
	NextPriceChangeAt *string `json:"next_price_change_at,omitempty"`
	// Color is the category's own #rrggbb colour on the seat map (migration
	// 0171); null = use the colour of the geometry category.
	Color *string `json:"color"`
	// IsAddon: an add-on category, sold only together with a main category
	// ticket of the same session; its free places do not keep the session
	// on sale (migration 0197).
	IsAddon bool `json:"is_addon"`
	// Admits is false for a category whose tickets do not admit: goods
	// handed over by the ticket's barcode (migration 0238). Only an add-on
	// category may be one.
	Admits bool `json:"admits"`
}

// TierResponse is the exported alias of tierResponse for use by the httpserver
// shim layer (ticket_tiers_test.go in package httpserver references tierFromRow
// via catalog_shims.go and reads response fields directly).
type TierResponse = tierResponse

// TierFromRow is the exported alias of tierFromRow for use by the httpserver
// shim layer (ticket_tiers_test.go calls tierFromRow via catalog_shims.go).
func TierFromRow(t gen.TicketTierRow) TierResponse { return tierFromRow(t) }

func tierFromRow(t gen.TicketTierRow) tierResponse {
	resp := tierResponse{
		ID:          t.ID.String(),
		SessionID:   t.SessionID.String(),
		Name:        t.Name,
		PricingMode: t.PricingMode,
		PriceAmount: t.PriceAmount,
		Currency:    strings.TrimSpace(t.Currency),
		PwywMin:     t.PwywMin,
		PwywMax:     t.PwywMax,
		Capacity:    t.Capacity,
		SortOrder:   t.SortOrder,
		IsOpen:      t.IsOpen,
		Admits:      true,
		CreatedAt:   t.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:   t.UpdatedAt.UTC().Format(time.RFC3339),
	}
	if t.SaleWindowStart != nil {
		s := t.SaleWindowStart.UTC().Format(time.RFC3339)
		resp.SaleWindowStart = &s
	}
	if t.SaleWindowEnd != nil {
		s := t.SaleWindowEnd.UTC().Format(time.RFC3339)
		resp.SaleWindowEnd = &s
	}
	return resp
}

// ─────────────────────────────────────────────────────────────────────────────
// POST .../sessions/{session_id}/tiers
// ─────────────────────────────────────────────────────────────────────────────

// createTierRequest carries the operator inputs for a new tier. Currency is
// deliberately NOT an input (AB-38): every tier is denominated in its
// session's currency — the handler resolves it server-side, and the
// composite FK ticket_tiers_currency_matches_session would reject anything
// else. A "currency" key sent by an older client is silently ignored.
type createTierRequest struct {
	Name            string  `json:"name"`
	PricingMode     string  `json:"pricing_mode"`
	PriceAmount     int64   `json:"price_amount"`
	PwywMin         *int64  `json:"pwyw_min"`
	PwywMax         *int64  `json:"pwyw_max"`
	Capacity        *int32  `json:"capacity"`
	SaleWindowStart *string `json:"sale_window_start"`
	SaleWindowEnd   *string `json:"sale_window_end"`
	SortOrder       int32   `json:"sort_order"`
	// Color is the category's #rrggbb colour on the seat map; empty = none.
	Color optionalString `json:"color"`
	// IsAddon marks an add-on category (migration 0197).
	IsAddon bool `json:"is_addon"`
	// Admits false makes a category whose tickets do not admit (migration
	// 0238); it needs IsAddon. Absent = admits.
	Admits *bool `json:"admits"`
}

func (h *Handler) HandleCreateTier(w http.ResponseWriter, r *http.Request) {
	if h.tierQueries == nil || h.pool == nil {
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
	_, ok = httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	sessionID, ok := httputil.UUIDPathParam(w, r, "session_id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, h.tierQueries, orgID) {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("tier.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("tier.empty_body", "request body is required", r))
		return
	}

	var req createTierRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("tier.invalid_json", "request body is not valid JSON", r))
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	req.PricingMode = strings.TrimSpace(req.PricingMode)

	if req.Name == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.missing_name", "name is required", r,
			map[string]any{"field": "name"},
		))
		return
	}

	if req.PricingMode == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.missing_pricing_mode", "pricing_mode is required", r,
			map[string]any{"field": "pricing_mode"},
		))
		return
	}
	if !ValidPricingModes[req.PricingMode] {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_pricing_mode", "pricing_mode must be one of: fixed, free, pwyw", r,
			map[string]any{"field": "pricing_mode"},
		))
		return
	}

	if errCode, errMsg := ValidatePricingMode(req.PricingMode, req.PriceAmount, req.PwywMin, req.PwywMax); errCode != "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(errCode, errMsg, r))
		return
	}

	var saleStart *time.Time
	if req.SaleWindowStart != nil {
		trimmed := strings.TrimSpace(*req.SaleWindowStart)
		if trimmed != "" {
			t, parseErr := time.Parse(time.RFC3339, trimmed)
			if parseErr != nil {
				httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
					"tier.invalid_sale_window_start", "sale_window_start must be a valid RFC3339 timestamp", r,
					map[string]any{"field": "sale_window_start"},
				))
				return
			}
			saleStart = &t
		}
	}

	var saleEnd *time.Time
	if req.SaleWindowEnd != nil {
		trimmed := strings.TrimSpace(*req.SaleWindowEnd)
		if trimmed != "" {
			t, parseErr := time.Parse(time.RFC3339, trimmed)
			if parseErr != nil {
				httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
					"tier.invalid_sale_window_end", "sale_window_end must be a valid RFC3339 timestamp", r,
					map[string]any{"field": "sale_window_end"},
				))
				return
			}
			saleEnd = &t
		}
	}

	if saleStart != nil && saleEnd != nil && !saleEnd.After(*saleStart) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_sale_window", "sale_window_end must be after sale_window_start", r,
			map[string]any{"field": "sale_window_end"},
		))
		return
	}

	if req.Capacity != nil && *req.Capacity <= 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_capacity", "capacity must be greater than 0", r,
			map[string]any{"field": "capacity"},
		))
		return
	}

	newColor, setNewColor, ok := parseTierColor(w, r, req.Color)
	if !ok {
		return
	}
	if req.Admits != nil && !*req.Admits && !req.IsAddon {
		writeAdmitsRequiresAddon(w, r)
		return
	}

	// The session must be this organization's (after the cheap 400s above).
	if !h.requireSessionInOrg(w, r, sessionID, orgID) {
		return
	}

	// A session a partner box office sells owns no tiers (migration 0221).
	if _, _, _, salesMode, smErr := h.tierQueries.GetSessionSalesState(ctx, sessionID); smErr == nil && salesMode == gen.SessionSalesModeExternal {
		writeSoldExternally(w, r)
		return
	}

	// Currency follows the session (AB-38). Resolved after every syntactic
	// validation so cheap 400s never cost a DB round trip; resolving it
	// also verifies the session exists before the INSERT.
	sessionCurrency, err := h.tierQueries.GetSessionCurrency(ctx, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"session.not_found", "session not found", r,
			))
			return
		}
		h.logger.Error("tier: session currency lookup failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.insert_failed", "failed to resolve session currency", r,
		))
		return
	}

	// Plan 08_architecture/23 step 3: on a general-admission or hybrid
	// session a category OWNS its places, so creating one is a quota
	// operation — the tier row alone sells nothing.
	quantity, qOK := h.resolveNewCategoryQuantity(w, r, sessionID, req.Capacity)
	if !qOK {
		return
	}

	var tier gen.TicketTierRow
	insert := func(txq *gen.Queries) error {
		// The session row lock FIRST (lock order: sessions first), and the
		// sales mode re-read under it: a concurrent PATCH switching the
		// session to 'external' takes the same row lock, so it either sees
		// this tier (and refuses the switch) or this check sees 'external'.
		mode, lockErr := txq.LockSessionSalesMode(ctx, sessionID)
		if errors.Is(lockErr, pgx.ErrNoRows) {
			return errTierSessionGone
		}
		if lockErr != nil {
			return lockErr
		}
		if mode == gen.SessionSalesModeExternal {
			return errTierSoldExternally
		}
		row, insErr := txq.InsertTicketTier(ctx,
			sessionID,
			req.Name, req.PricingMode,
			req.PriceAmount, sessionCurrency,
			req.PwywMin, req.PwywMax,
			req.Capacity,
			saleStart, saleEnd,
			req.SortOrder,
		)
		if insErr != nil {
			return insErr
		}
		tier = row
		if setNewColor && newColor != nil {
			if _, err := txq.SetTicketTierColor(ctx, row.ID, sessionID, newColor); err != nil {
				return err
			}
		}
		if err := txq.SetTicketTierFlags(ctx, row.ID, newTierAddonFlag(req.IsAddon), req.Admits); err != nil {
			return err
		}
		if quantity <= 0 {
			// No quantity and none derivable: the tier is a pure pricing /
			// geometry-mapping row (a seated session's category before its
			// plan is bound). It owns no place — today's behaviour.
			return nil
		}
		// Same transaction as the INSERT: a category that fails to
		// materialize its places must not survive as an unsellable row.
		// CreateCategory also flips an assigned_seats session to hybrid
		// (decision 10) and recomputes capacity_total + the ledger.
		if err := gaquota.CreateCategory(ctx, txq, sessionID, row.ID, quantity); err != nil {
			return err
		}
		fresh, getErr := txq.GetTicketTierByID(ctx, row.ID, sessionID)
		if getErr != nil {
			return getErr
		}
		tier = fresh
		return nil
	}

	if err := gaquota.InTx(ctx, h.pool, h.tierQueries, insert); err != nil {
		if errors.Is(err, errTierSoldExternally) {
			writeSoldExternally(w, r)
			return
		}
		if errors.Is(err, errTierSessionGone) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"session.not_found", "session not found", r,
			))
			return
		}
		if gen.IsTierAdmitsRequiresAddon(err) {
			writeAdmitsRequiresAddon(w, r)
			return
		}
		h.logger.Error("tier: insert failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.insert_failed", "failed to create ticket tier", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]any{
		"tier": h.withColor(ctx, tierFromRow(tier)),
	})
}

// resolveNewCategoryQuantity decides how many places a category created
// through POST .../tiers should own (plan 08_architecture/23 step 3).
//
//   - an explicit `capacity` is the quantity, on every admission mode — on a
//     seated session it makes the new category a GA one and flips the session
//     to hybrid (decision 10);
//   - without one on a general_admission / hybrid session the request is
//     refused with 400 tier.capacity_required. Decision 3 forbids a General
//     Admission category without a quantity, and since the session capacity
//     is the SUM of the category quantities there is nothing left to derive
//     a default from — the wave-A "remainder of capacity_override" fallback
//     is gone;
//   - without one on an assigned_seats session the result is 0: the tier is
//     created as a pure geometry-mapping row, exactly as before.
//
// Returns ok=false after writing the error envelope.
func (h *Handler) resolveNewCategoryQuantity(
	w http.ResponseWriter, r *http.Request, sessionID uuid.UUID, requested *int32,
) (int32, bool) {
	if requested != nil {
		return *requested, true
	}
	ctx := r.Context()
	sess, err := h.tierQueries.GetSessionAdmissionModeByID(ctx, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"session.not_found", "session not found", r,
			))
			return 0, false
		}
		h.logger.Error("tier: session admission lookup failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.insert_failed", "failed to resolve session admission mode", r,
		))
		return 0, false
	}
	if sess.AdmissionMode == admissionAssignedSeats {
		return 0, true
	}

	httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
		"tier.capacity_required",
		"capacity is required: a general-admission category owns its places, and the "+
			"session capacity is the sum of the category quantities", r,
		map[string]any{
			"field":          "capacity",
			"admission_mode": sess.AdmissionMode,
		},
	))
	return 0, false
}

// ─────────────────────────────────────────────────────────────────────────────
// GET .../sessions/{session_id}/tiers
// ─────────────────────────────────────────────────────────────────────────────

func (h *Handler) HandleListTiers(w http.ResponseWriter, r *http.Request) {
	if h.tierQueries == nil {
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
	_, ok = httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	sessionID, ok := httputil.UUIDPathParam(w, r, "session_id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, h.tierQueries, orgID) {
		return
	}
	if !h.requireSessionInOrg(w, r, sessionID, orgID) {
		return
	}

	rows, err := h.tierQueries.ListTicketTiersBySession(ctx, sessionID)
	if err != nil {
		h.logger.Error("tier: list failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.list_failed", "failed to list ticket tiers", r,
		))
		return
	}

	// AB-48 step 3: seat count / GA capacity beside each category.
	var counts []gen.SessionSeatTierCountRow
	countsOK := false
	if c, cntErr := h.tierQueries.CountSessionSeatsByTier(ctx, sessionID); cntErr != nil {
		h.logger.Warn("tier: seat counts failed (non-fatal)", slog.String("error", cntErr.Error()))
	} else {
		counts, countsOK = c, true
	}
	seatCounts, gaCounts, seatStats := tierInventory(counts)

	// Plan 08_architecture/23 step 5: the admin category table shows what
	// each category owns and what is left of it. Non-fatal — a failure
	// leaves the counters absent rather than failing the list.
	placeStats, statsErr := gaquota.SessionStats(ctx, h.tierQueries, sessionID)
	if statsErr != nil {
		h.logger.Warn("tier: category place counters failed (non-fatal)",
			slog.String("error", statsErr.Error()))
		placeStats = nil
	}

	// Chain links (migration 0112). Non-fatal like the counters above.
	nextTier := map[uuid.UUID]uuid.UUID{}
	sellLimit := map[uuid.UUID]*int32{}
	links, chainErr := h.tierQueries.ListTierChainForSession(ctx, sessionID)
	if chainErr != nil {
		h.logger.Warn("tier: category chain failed (non-fatal)", slog.String("error", chainErr.Error()))
	} else {
		for _, l := range links {
			nextTier[l.TierID] = l.NextTierID
			sellLimit[l.TierID] = l.SellLimit
		}
	}

	// The price in force now, one round trip for the whole list. Non-fatal
	// like the counters: a failure leaves current_price absent.
	effective, effErr := priceresolve.ForTiers(ctx, h.tierQueries, rows, time.Now().UTC())
	if effErr != nil {
		h.logger.Warn("tier: effective prices failed (non-fatal)", slog.String("error", effErr.Error()))
	}

	// Category colours, one round trip for the whole list. Non-fatal: a
	// failure leaves every colour null.
	colors, colorErr := h.tierQueries.ListSessionTierColors(ctx, sessionID)
	if colorErr != nil {
		h.logger.Warn("tier: colours failed (non-fatal)", slog.String("error", colorErr.Error()))
	}
	addons, addonErr := h.tierQueries.ListAddonTierIDsBySessions(ctx, []uuid.UUID{sessionID})
	if addonErr != nil {
		h.logger.Warn("tier: add-on flags failed (non-fatal)", slog.String("error", addonErr.Error()))
	}
	// Unlike the counters, a failed admits read fails the list: a client that
	// edits from it (the bot) would send the wrong "admits" back and let
	// goods admit at the gate again.
	goods, goodsErr := h.tierQueries.ListNonAdmittingTierIDsBySessions(ctx, []uuid.UUID{sessionID})
	if goodsErr != nil {
		h.logger.Error("tier: admits flags failed", slog.String("error", goodsErr.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.list_failed", "failed to list ticket tiers", r,
		))
		return
	}

	result := make([]tierResponse, 0, len(rows))
	for _, t := range rows {
		tr := tierFromRow(t)
		if c, ok := colors[t.ID]; ok {
			cc := c
			tr.Color = &cc
		}
		tr.IsAddon = addons[t.ID]
		tr.Admits = !goods[t.ID]
		if eff, ok := effective[t.ID]; ok && effErr == nil {
			amount := eff.Amount
			tr.CurrentPrice = &amount
			if eff.NextChangeAt != nil {
				next := eff.NextChangeAt.UTC().Format(time.RFC3339)
				tr.NextPriceChangeAt = &next
			}
		}
		if next, ok := nextTier[t.ID]; ok {
			s := next.String()
			tr.NextTierID = &s
			tr.SellLimit = sellLimit[t.ID]
		}
		sc, gc := seatCounts[t.ID], gaCounts[t.ID]
		// A failed count is not "owns nothing": the clients offer to remove
		// a category only when both counters arrive as zero.
		if countsOK {
			tr.SeatCount, tr.GAUnitCount = &sc, &gc
		}

		// A category is SEATED exactly when it owns coordinate-bearing
		// seats — the same rule gaquota.CategoryKind applies, derived here
		// from the counts already in hand rather than re-querying per row.
		kind := string(gaquota.KindGA)
		if sc > 0 {
			kind = string(gaquota.KindSeated)
		}
		tr.Kind = &kind

		st, ok := placeStats[t.ID]
		if !ok && sc > 0 {
			// A seated category owns no GA place, so the quota counters
			// skip it; report its plan seats instead (F-58: the table
			// showed «sold 0, available —» for sold-out seats).
			st, ok = seatStats[t.ID]
		}
		if ok {
			quantity, held, sold, available := st.Quantity, st.Held, st.Sold, st.Available
			tr.Quantity, tr.Held, tr.Sold, tr.Available = &quantity, &held, &sold, &available
		}
		result = append(result, tr)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"tiers":         result,
		"chain_read_ok": chainErr == nil,
	})
}

// tierInventory splits the per-(tier, kind) place counts of a session into
// the seat and GA-unit totals shown beside each category, plus the place
// counters of SEATED categories. The GA quota counters (gaquota.SessionStats)
// cover only ga_unit places, so a seated category would otherwise report
// «sold 0, available —» however many of its seats were sold (F-58). An
// 'unavailable' (blocked) seat is not for sale: it counts in none of the
// counters, and the quantity is what can be sold at all.
func tierInventory(counts []gen.SessionSeatTierCountRow) (seatCounts, gaCounts map[uuid.UUID]int64, seatStats map[uuid.UUID]gaquota.Stats) {
	seatCounts = map[uuid.UUID]int64{}
	gaCounts = map[uuid.UUID]int64{}
	seatStats = map[uuid.UUID]gaquota.Stats{}
	for _, c := range counts {
		if c.Kind == "ga_unit" {
			gaCounts[c.TierID] += c.Count
			continue
		}
		seatCounts[c.TierID] += c.Count
		st := seatStats[c.TierID]
		st.TierID = c.TierID
		st.Held += int32(c.Held)           //nolint:gosec // seat counts per session fit int32
		st.Sold += int32(c.Sold)           //nolint:gosec // seat counts per session fit int32
		st.Available += int32(c.Available) //nolint:gosec // seat counts per session fit int32
		st.Quantity = st.Held + st.Sold + st.Available
		seatStats[c.TierID] = st
	}
	return seatCounts, gaCounts, seatStats
}

// ─────────────────────────────────────────────────────────────────────────────
// GET .../sessions/{session_id}/tiers/{id}
// ─────────────────────────────────────────────────────────────────────────────

func (h *Handler) HandleGetTier(w http.ResponseWriter, r *http.Request) {
	if h.tierQueries == nil {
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
	_, ok = httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	sessionID, ok := httputil.UUIDPathParam(w, r, "session_id")
	if !ok {
		return
	}
	tierID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, h.tierQueries, orgID) {
		return
	}
	if !h.requireSessionInOrg(w, r, sessionID, orgID) {
		return
	}

	tier, err := h.tierQueries.GetTicketTierByID(ctx, tierID, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("tier.not_found", "ticket tier not found", r))
			return
		}
		h.logger.Error("tier: get failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.get_failed", "failed to get ticket tier", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"tier": h.withColor(ctx, tierFromRow(tier)),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// PATCH .../sessions/{session_id}/tiers/{id}
// ─────────────────────────────────────────────────────────────────────────────

// updateTierRequest carries the patchable tier fields. Currency is not
// patchable (AB-38): a tier always carries its session's currency; changing
// the currency happens on the session and cascades to every tier.
//
// The five NULLABLE fields are TRI-STATE (plan 08_architecture/23 step 6):
// an omitted key keeps the stored value, an explicit JSON `null` CLEARS the
// column, and a value sets it. Before wave B a `null` was indistinguishable
// from an omitted key, so a bound or a sale window could never be cleared —
// the admin sent `null` and nothing happened.
type updateTierRequest struct {
	Name            *string        `json:"name"`
	PricingMode     *string        `json:"pricing_mode"`
	PriceAmount     *int64         `json:"price_amount"`
	PwywMin         optionalInt64  `json:"pwyw_min"`
	PwywMax         optionalInt64  `json:"pwyw_max"`
	SaleWindowStart optionalString `json:"sale_window_start"`
	SaleWindowEnd   optionalString `json:"sale_window_end"`
	SortOrder       *int32         `json:"sort_order"`
	// Capacity is the category's QUANTITY: how many places it owns. A
	// value resizes the category through the quota mechanism (minting or
	// removing places in the same transaction); `null` is refused with
	// 400 tier.capacity_required for anything that owns places, because a
	// General Admission category without a quantity is illegal
	// (decision 3). Only a pure geometry-mapping row on an assigned_seats
	// session — one that owns no place at all — can have it cleared.
	Capacity optionalInt32 `json:"capacity"`
	// IsOpen opens or closes the category (migration 0101, decision 1): a
	// closed category accepts no NEW hold while everything already held or
	// sold stays untouched and an order already placed can still be paid.
	// Optional — omitting the key leaves the flag alone.
	IsOpen *bool `json:"is_open"`
	// Color is the category's #rrggbb colour on the seat map: absent keeps
	// it, null or "" clears it, a value sets it (migration 0171).
	Color optionalString `json:"color"`
	// IsAddon marks or unmarks an add-on category (migration 0197);
	// omitting the key leaves the flag alone.
	IsAddon *bool `json:"is_addon"`
	// Admits false makes the category's tickets goods that do not admit,
	// true makes them admit again (migration 0238); omitting the key leaves
	// the flag alone. A category that does not admit must be an add-on.
	Admits *bool `json:"admits"`
}

func (h *Handler) HandleUpdateTier(w http.ResponseWriter, r *http.Request) {
	if h.tierQueries == nil || h.pool == nil {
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
	_, ok = httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	sessionID, ok := httputil.UUIDPathParam(w, r, "session_id")
	if !ok {
		return
	}
	tierID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, h.tierQueries, orgID) {
		return
	}
	if !h.requireSessionInOrg(w, r, sessionID, orgID) {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("tier.invalid_body", "cannot read request body: "+err.Error(), r))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("tier.empty_body", "request body is required", r))
		return
	}

	var req updateTierRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("tier.invalid_json", "request body is not valid JSON", r))
		return
	}

	pricingMode := ""
	if req.PricingMode != nil {
		pricingMode = strings.TrimSpace(*req.PricingMode)
		if pricingMode != "" && !ValidPricingModes[pricingMode] {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"tier.invalid_pricing_mode", "pricing_mode must be one of: fixed, free, pwyw", r,
				map[string]any{"field": "pricing_mode"},
			))
			return
		}
	}

	if req.Capacity.Present && req.Capacity.Value != nil && *req.Capacity.Value <= 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_capacity", "capacity must be greater than 0", r,
			map[string]any{"field": "capacity"},
		))
		return
	}

	newColor, setColor, ok := parseTierColor(w, r, req.Color)
	if !ok {
		return
	}

	// Tri-state sale window: absent = keep, null or "" = clear, value = set.
	saleStart, setSaleStart, ok := parseOptionalTime(
		w, r, req.SaleWindowStart, "sale_window_start", "tier.invalid_sale_window_start")
	if !ok {
		return
	}
	saleEnd, setSaleEnd, ok := parseOptionalTime(
		w, r, req.SaleWindowEnd, "sale_window_end", "tier.invalid_sale_window_end")
	if !ok {
		return
	}

	if saleStart != nil && saleEnd != nil && !saleEnd.After(*saleStart) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_sale_window", "sale_window_end must be after sale_window_start", r,
			map[string]any{"field": "sale_window_end"},
		))
		return
	}

	current, err := h.tierQueries.GetTicketTierByID(ctx, tierID, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("tier.not_found", "ticket tier not found", r))
			return
		}
		h.logger.Error("tier: get for update failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.get_failed", "failed to get ticket tier", r,
		))
		return
	}

	// The window the row will have AFTER this patch: a request that moves only
	// one edge is judged against the stored other edge, otherwise the CHECK
	// ticket_tiers_sale_window_order fails in the UPDATE and answers 500.
	effectiveStart, effectiveEnd := current.SaleWindowStart, current.SaleWindowEnd
	if setSaleStart {
		effectiveStart = saleStart
	}
	if setSaleEnd {
		effectiveEnd = saleEnd
	}
	if effectiveStart != nil && effectiveEnd != nil && !effectiveEnd.After(*effectiveStart) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_sale_window", "sale_window_end must be after sale_window_start", r,
			map[string]any{"field": "sale_window_end"},
		))
		return
	}

	effectiveMode := current.PricingMode
	if pricingMode != "" {
		effectiveMode = pricingMode
	}
	effectivePrice := current.PriceAmount
	if req.PriceAmount != nil {
		effectivePrice = *req.PriceAmount
	}
	effectivePwywMin := current.PwywMin
	if req.PwywMin.Present {
		effectivePwywMin = req.PwywMin.Value
	}
	effectivePwywMax := current.PwywMax
	if req.PwywMax.Present {
		effectivePwywMax = req.PwywMax.Value
	}

	if errCode, errMsg := ValidatePricingMode(effectiveMode, effectivePrice, effectivePwywMin, effectivePwywMax); errCode != "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(errCode, errMsg, r))
		return
	}

	name := ""
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
		if name == "" {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"tier.invalid_name", "name cannot be empty", r,
				map[string]any{"field": "name"},
			))
			return
		}
	}
	admitsBefore := h.tierAdmits(ctx, tierID, req.Admits)
	var updated gen.TicketTierRow
	err = gaquota.InTx(ctx, h.pool, h.tierQueries, func(txq *gen.Queries) error {
		if req.Capacity.Present || req.IsOpen != nil {
			// Quota changes and deletion lock the session before the tier.
			if _, err := txq.LockSessionSalesMode(ctx, sessionID); err != nil {
				return err
			}
		}
		// An explicit `capacity: null` is a request to CLEAR the quantity,
		// which only a row that owns no place at all may do.
		clearCapacity := false
		if req.Capacity.Present && req.Capacity.Value == nil {
			allowed, clearErr := categoryQuantityClearable(ctx, txq, sessionID, tierID)
			if clearErr != nil {
				return clearErr
			}
			if !allowed {
				return errQuantityRequired
			}
			clearCapacity = true
		}

		row, updErr := txq.UpdateTicketTierFields(ctx, tierID, sessionID, gen.TicketTierUpdate{
			Name:        name,
			PricingMode: pricingMode,
			PriceAmount: req.PriceAmount,
			// Currency is never patched here — an empty string means
			// "keep existing", and the existing value already equals the
			// session's currency (composite FK invariant, AB-38).
			Currency:   "",
			PwywMin:    req.PwywMin.Value,
			SetPwywMin: req.PwywMin.Present,
			PwywMax:    req.PwywMax.Value,
			SetPwywMax: req.PwywMax.Present,
			// A non-null capacity is the QUANTITY and belongs to the quota
			// mechanism alone (it has to mint or remove the matching places
			// in the same transaction), so only the clearing case is
			// written straight through.
			Capacity:           nil,
			SetCapacity:        clearCapacity,
			SaleWindowStart:    saleStart,
			SetSaleWindowStart: setSaleStart,
			SaleWindowEnd:      saleEnd,
			SetSaleWindowEnd:   setSaleEnd,
			SortOrder:          req.SortOrder,
		})
		if updErr != nil {
			return updErr
		}
		updated = row
		if req.PriceAmount != nil && *req.PriceAmount != current.PriceAmount {
			// A price typed by hand ends the smart price this category
			// follows: the price stops rising (owner decision В-5, spec 51 §4.2).
			if _, err := txq.OverrideSmartPriceRulesForTier(ctx, gen.SmartOverride{TierID: tierID}); err != nil {
				return err
			}
		}
		if setColor {
			if _, err := txq.SetTicketTierColor(ctx, tierID, sessionID, newColor); err != nil {
				return err
			}
		}
		if err := txq.SetTicketTierFlags(ctx, tierID, req.IsAddon, req.Admits); err != nil {
			return err
		}
		if req.IsOpen != nil && *req.IsOpen != row.IsOpen {
			if err := gaquota.SetOpen(ctx, txq, sessionID, tierID, *req.IsOpen); err != nil {
				return err
			}
		}
		if req.Capacity.Present && req.Capacity.Value != nil {
			if err := applyCategoryQuantity(ctx, txq, sessionID, tierID, *req.Capacity.Value); err != nil {
				return err
			}
		}
		if req.IsOpen != nil || req.Capacity.Present {
			fresh, getErr := txq.GetTicketTierByID(ctx, tierID, sessionID)
			if getErr != nil {
				return getErr
			}
			updated = fresh
		}
		return nil
	})
	if err != nil {
		if writeQuotaError(w, r, err) {
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("tier.not_found", "ticket tier not found", r))
			return
		}
		h.logger.Error("tier: update failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.update_failed", "failed to update ticket tier", r,
		))
		return
	}

	// AB-48 step 6: a price edit is money — audit who changed which
	// category from what to what, when. Post-commit, best-effort (the
	// update itself is already durable; a lost audit row is logged loudly).
	if h.audit != nil && updated.PriceAmount != current.PriceAmount {
		actor, _ := auth.ActorFromContext(ctx)
		ev := audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "user",
			ActorID:      actor.ID,
			Action:       "v1.tier.price.update",
			ResourceType: "ticket_tier",
			ResourceID:   tierID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata: map[string]any{
				"session_id":        sessionID.String(),
				"tier_name":         updated.Name,
				"price_amount_from": current.PriceAmount,
				"price_amount_to":   updated.PriceAmount,
				"currency":          updated.Currency,
			},
		}
		if err := h.audit.Write(ctx, ev); err != nil {
			h.logger.Error("tier: price audit write failed — price change is NOT in the audit log",
				slog.String("tier_id", tierID.String()), slog.String("error", err.Error()))
		}
	}
	if admitsBefore != nil && *admitsBefore != *req.Admits {
		h.auditAdmitsChange(ctx, r, sessionID, updated, *admitsBefore, *req.Admits)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"tier": h.withColor(ctx, tierFromRow(updated)),
	})
}

// applyCategoryQuantity sets a category's quantity to the requested value
// through the quota mechanism (plan 08_architecture/23 step 3).
//
// A category that owns no place yet is CREATED — that is what mints its
// places, assigns its stable per-session number and, on an assigned_seats
// session, flips the session to hybrid (decision 10). One that already owns
// places is RESIZED, which mints or removes the difference. A request that
// changes nothing is a no-op rather than a second mint: CreateCategory adds
// places unconditionally, so re-sending the same capacity must not reach it.
func applyCategoryQuantity(
	ctx context.Context, txq *gen.Queries, sessionID, tierID uuid.UUID, quantity int32,
) error {
	stats, err := gaquota.CategoryStats(ctx, txq, sessionID, tierID)
	if err != nil {
		return err
	}
	if stats.Quantity == quantity {
		return nil
	}
	if stats.Quantity == 0 {
		kind, kErr := gaquota.CategoryKind(ctx, txq, sessionID, tierID)
		if kErr != nil {
			return kErr
		}
		if kind == gaquota.KindSeated {
			// The category's places are the plan geometry; its quantity is
			// read-only (decision 10).
			return gaquota.ErrSeatedCategory
		}
		return gaquota.CreateCategory(ctx, txq, sessionID, tierID, quantity)
	}
	_, err = gaquota.SetQuantity(ctx, txq, sessionID, tierID, quantity)
	return err
}

// errQuantityRequired reports a PATCH that tried to clear the quantity of a
// category that owns places. Mapped to 400 tier.capacity_required.
var errQuantityRequired = errors.New("hcatalog: a category that owns places must keep its quantity")

// categoryQuantityClearable reports whether `capacity: null` may be applied
// to this category. Only a pure geometry-mapping row on an assigned_seats
// session qualifies: it owns no place of any kind, so its capacity is a
// dormant cap rather than a quantity. Everything else — a General Admission
// category, a seated one, any session already in general_admission or
// hybrid mode — must keep a quantity (decision 3).
func categoryQuantityClearable(
	ctx context.Context, txq *gen.Queries, sessionID, tierID uuid.UUID,
) (bool, error) {
	sess, err := txq.GetSessionAdmissionModeByID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if sess.AdmissionMode != admissionAssignedSeats {
		return false, nil
	}
	stats, err := gaquota.CategoryStats(ctx, txq, sessionID, tierID)
	if err != nil {
		return false, err
	}
	if stats.Quantity > 0 {
		return false, nil
	}
	seats, err := txq.CountSeatRowsForTier(ctx, sessionID, tierID)
	if err != nil {
		return false, err
	}
	return seats == 0, nil
}

// parseOptionalTime resolves a tri-state RFC3339 field: absent leaves the
// column alone (set=false), an explicit null or an empty string clears it
// (set=true, value nil), anything else is parsed. Returns ok=false after
// writing the error envelope for an unparseable timestamp.
func parseOptionalTime(
	w http.ResponseWriter, r *http.Request, opt optionalString, field, code string,
) (value *time.Time, set bool, ok bool) {
	if !opt.Present {
		return nil, false, true
	}
	if opt.Value == nil || strings.TrimSpace(*opt.Value) == "" {
		return nil, true, true
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(*opt.Value))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			code, field+" must be a valid RFC3339 timestamp", r,
			map[string]any{"field": field},
		))
		return nil, false, false
	}
	return &t, true, true
}

// writeQuotaError maps the typed errors of the quota mechanism onto the
// ticket-tier error envelope. Returns true when it wrote a response.
func writeQuotaError(w http.ResponseWriter, r *http.Request, err error) bool {
	var belowUsed *gaquota.BelowUsedError
	switch {
	case gen.IsTierAdmitsRequiresAddon(err):
		writeAdmitsRequiresAddon(w, r)
		return true
	case errors.Is(err, errQuantityRequired):
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.capacity_required",
			"capacity cannot be cleared: a category that owns places must keep a quantity, "+
				"and the session capacity is the sum of the category quantities", r,
			map[string]any{"field": "capacity"},
		))
		return true
	case errors.As(err, &belowUsed):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"tier.quantity_below_used",
			"the requested quantity is below the places this category cannot give up", r,
			map[string]any{
				"field": "capacity",
				"used":  belowUsed.Used,
				"floor": belowUsed.Floor(),
			},
		))
		return true
	case errors.Is(err, gaquota.ErrSeatedCategory):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"tier.seated_category",
			"this category's places come from the seating plan; its quantity is read-only "+
				"and it cannot be deleted", r,
			map[string]any{"field": "capacity"},
		))
		return true
	case errors.Is(err, gaquota.ErrCategoryInUse):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"tier.in_use",
			"this category still holds or has sold places; close it instead of deleting it", r,
		))
		return true
	case errors.Is(err, gaquota.ErrInvalidQuantity):
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"tier.invalid_capacity", "capacity must be greater than 0", r,
			map[string]any{"field": "capacity"},
		))
		return true
	case errors.Is(err, gaquota.ErrCategoryNotFound):
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"tier.not_found", "ticket tier not found", r,
		))
		return true
	case errors.Is(err, gaquota.ErrSessionNotFound):
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"session.not_found", "session not found", r,
		))
		return true
	}
	return false
}

// ─────────────────────────────────────────────────────────────────────────────
// DELETE .../sessions/{session_id}/tiers/{id}
// ─────────────────────────────────────────────────────────────────────────────

func (h *Handler) HandleDeleteTier(w http.ResponseWriter, r *http.Request) {
	if h.tierQueries == nil || h.pool == nil {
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
	_, ok = httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	sessionID, ok := httputil.UUIDPathParam(w, r, "session_id")
	if !ok {
		return
	}
	tierID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	if !h.requireOrgMembership(w, r, h.tierQueries, orgID) {
		return
	}
	if !h.requireSessionInOrg(w, r, sessionID, orgID) {
		return
	}

	query, err := url.ParseQuery(r.URL.RawQuery)
	emptyOnly := query["empty_only"]
	if err != nil || len(emptyOnly) > 1 || (len(emptyOnly) == 1 && emptyOnly[0] != "true" && emptyOnly[0] != "false") {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"tier.invalid_empty_only", "empty_only must be true or false", r,
		))
		return
	}
	deleteCategory := gaquota.DeleteCategory
	if query.Get("empty_only") == "true" {
		deleteCategory = gaquota.DeleteEmptyCategory
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "failed to begin transaction", r,
		))
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := h.tierQueries.WithTx(tx)

	// Plan 08_architecture/23 step 3: deleting a category also removes the
	// places it owns and recomputes the session capacity + ledger, and is
	// refused outright for a seated category or one that still holds or has
	// sold a place (decision 2). A tier with no place at all — a legacy row
	// or a pure plan-mapping one — still just soft-deletes.
	//
	// The response row is read BEFORE the delete: the soft delete only sets
	// deleted_at/updated_at, neither of which the envelope carries.
	deleted, err := qtx.GetTicketTierByID(ctx, tierID, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("tier.not_found", "ticket tier not found", r))
			return
		}
		h.logger.Error("tier: get for delete failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.delete_failed", "failed to delete ticket tier", r,
		))
		return
	}
	if err := deleteCategory(ctx, qtx, sessionID, tierID); err != nil {
		if errors.Is(err, gaquota.ErrCategoryNotEmpty) {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
				"tier.not_empty", "this category has places or belongs to a category chain", r,
			))
			return
		}
		if writeQuotaError(w, r, err) {
			return
		}
		h.logger.Error("tier: soft-delete failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.delete_failed", "failed to delete ticket tier", r,
		))
		return
	}

	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		auditEv := audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    "user",
			ActorID:      actor.ID,
			Action:       "v1.tier.delete",
			ResourceType: "ticket_tier",
			ResourceID:   tierID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			IP:           httputil.ExtractClientIP(r),
			Metadata: map[string]any{
				"session_id":   sessionID.String(),
				"pricing_mode": deleted.PricingMode,
			},
		}
		if err := h.audit.WriteTx(ctx, tx, auditEv); err != nil {
			h.logger.Error("tier: audit write failed", slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"tier.audit_failed", "failed to write audit event", r,
			))
			return
		}
	}

	if err := tx.Commit(ctx); err != nil {
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"tier.commit_failed", "failed to commit transaction", r,
		))
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"tier":    h.withColor(ctx, tierFromRow(deleted)),
		"deleted": true,
	})
}
