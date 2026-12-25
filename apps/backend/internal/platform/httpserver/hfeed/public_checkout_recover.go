// public_checkout_recover.go — WID-0c hold-expiry recovery endpoint (feature #320).
//
// POST /v1/public/checkout/{checkout_token}/recover
//
// No JWT required.  The checkout_token in the path is the credential.
// Rate-limited via the shared publicFeedRL limiter.
//
// The endpoint re-captures the SAME cart that was originally reserved under
// the given checkout session — the seats (reservation_seats) AND the
// general-admission lines (reservation_ga_items, migration 0063) — in one
// transaction with one shared TTL.  This is intended to recover a dead-end
// widget state where the buyer's hold expired while they were filling in
// payment details (design note §4.4).
//
// Pricing: the recovered checkout is RE-PRICED through the platform pricing
// pipeline (ComputePricingLines) using the current tier prices — the stale
// snapshot from the original confirmation is never reused.  A promo code
// stamped on the original session is re-validated against the fresh
// subtotal and silently dropped when no longer applicable.
//
// On success (200):
//
//	{
//	  "checkout_session": { ... },    // updated session with fresh reservation
//	  "checkout_token":   "<64-char hex>",
//	  "expires_at":       "2024-06-01T15:04:05Z",
//	  "pricing":          { ... }     // fresh platform-computed breakdown
//	}
//
// On seat conflict (409):
//
//	{
//	  "error":   "reservation.seats_conflict",
//	  "message": "...",
//	  "details": {"conflicts": [{"seat_key":"...", "status":"..."}]}
//	}
//
// A hold that had numbered seats is not taken again once it has ended: the
// answer is the same 409 with an empty conflicts list, nothing is written, and
// the buyer chooses the seats again. A cart of seats and general admission is
// refused as a whole.
//
// On GA over-capacity (409):
//
//	{
//	  "error":   "reservation.over_capacity",
//	  "message": "...",
//	  "details": {"tier_id": "...", "tier_name": "...", "requested": N}
//	}
//
// Error codes:
//
//	400 — checkout is in a terminal/non-recoverable state (completed/abandoned,
//	      or a payment of it was already received)
//	404 — checkout_token not found
//	409 — one or more original seats/zones no longer available
//	429 — rate limited
//	500 — internal error
//	503 — database not available
package hfeed

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// HandlePublicCheckoutRecover serves
// POST /v1/public/checkout/{checkout_token}/recover.
//
// It attempts to re-hold the same seats AND re-reserve the same GA capacity
// that were originally captured under the checkout session identified by
// checkout_token.  If the whole cart is still available a new reservation is
// created (one transaction, one TTL), the checkout session is reset to
// 'created' state with the new reservation ID, and the session is
// immediately re-confirmed with a FRESH pricing-pipeline snapshot.  A fresh
// expires_at is returned so the widget can restart its countdown timer.
func (h *Handler) HandlePublicCheckoutRecover(w http.ResponseWriter, r *http.Request) {
	if h.checkoutQueries == nil || h.reservationQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}

	checkoutToken := chi.URLParam(r, "checkout_token")

	// ── 1. Rate limiting: per-checkout-token + per-IP, both always evaluated. ──
	if !h.enforceRateLimit(w, r, "checkout.rate_limited", h.rl.CheckCheckoutToken, checkoutToken) {
		return
	}

	ctx := r.Context()

	// ── 2. Load checkout session by token ─────────────────────────────────────
	cs, err := h.checkoutQueries.GetCheckoutSessionByToken(ctx, checkoutToken)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"checkout.not_found", "We cannot find this checkout. Open the ticket page again.", r,
			))
			return
		}
		h.logger.Error("public_checkout_recover: checkout lookup failed",
			slog.String("checkout_token", checkoutToken),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
		))
		return
	}
	// Reprice with the channel's own service charge (see channelPricingRules),
	// read here on the pool, before the transaction below.
	pricingRules := h.channelPricingRules(ctx, cs.OrgID, cs.ChannelID)

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	csTxQ := h.checkoutQueries.WithTx(tx)
	resQ := h.reservationQueries.WithTx(tx)

	// Match a direct mixed start: promo usage, existing checkout, then
	// session inventory. Later promo validation still uses the fresh subtotal.
	lockedPromo := cs.PromoCodeID
	if lockedPromo != nil && h.promoQueries != nil {
		if err := csTxQ.LockPromoCodeUses(ctx, *lockedPromo); err != nil {
			h.logger.Error("public_checkout_recover: lock promo usage failed", "error", err)
			httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
				"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
			))
			return
		}
	}
	cs, err = csTxQ.LockLinkedShopCheckout(ctx, cs.ID)
	if err != nil {
		h.logger.Error("public_checkout_recover: lock checkout failed", "error", err)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
		))
		return
	}

	// ── 3. Guard: non-recoverable terminal states ─────────────────────────────
	switch cs.State {
	case "completed":
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.already_completed", "This checkout is already paid. Check your e-mail for the tickets.", r,
		))
		return
	case "abandoned":
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.abandoned", "This checkout has ended. Choose the tickets again.", r,
		))
		return
	}

	// ── 4. Load original reservation ─────────────────────────────────────────
	origRes, err := resQ.GetReservationByID(ctx, cs.ReservationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.reservation_failed", "We cannot restore your hold. Choose the tickets again.", r,
			))
			return
		}
		h.logger.Error("public_checkout_recover: reservation lookup failed",
			slog.String("reservation_id", cs.ReservationID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"checkout.reservation_failed", "We could not load your hold. Try again in a minute.", r,
		))
		return
	}

	// ── 5. Idempotency: return a live hold, including a draft from checkout/start ─
	if (origRes.State == "draft" || origRes.State == "active") && origRes.ExpiresAt.After(time.Now().UTC()) {
		ticketPart, shopPart, err := hcheckout.PayableTotal(ctx, tx, cs)
		if err != nil {
			h.refuseShopItems(w, r, err)
			return
		}
		updatedCS, err := csTxQ.ConfirmCheckoutSession(
			ctx, cs.ID,
			derefInt64(cs.Subtotal), derefInt64(cs.Discount),
			derefInt64(cs.PlatformFee), derefInt64(cs.ProviderFee),
			derefInt64(cs.Tax), derefInt64(cs.Total),
			derefString(cs.Currency), cs.PromoCodeID,
		)
		if err != nil {
			// ConfirmCheckoutSession fails when state != 'created' — in that case
			// cs is already confirmed, so just return the existing session.
			updatedCS = cs
		} else if err := tx.Commit(ctx); err != nil {
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.confirm_failed", "We could not confirm the checkout. Try again in a minute.", r,
			))
			return
		}
		h.logger.Info("public_checkout_recover: idempotent — reservation still active",
			slog.String("checkout_token", checkoutToken),
			slog.String("reservation_id", origRes.ID.String()),
		)
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"checkout_session": recoverCheckoutSession(updatedCS, ticketPart, shopPart),
			"checkout_token":   checkoutToken,
			"expires_at":       origRes.ExpiresAt.Format(time.RFC3339),
		})
		return
	}

	// ── 6. Load the original cart: seats + GA lines ───────────────────────────
	if h.inventoryQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}

	// A confirmation can stamp a code while recovery waits for the checkout.
	// Retrying lets recovery take that code before the checkout as well.
	if h.promoQueries != nil && cs.PromoCodeID != nil && (lockedPromo == nil || *lockedPromo != *cs.PromoCodeID) {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
		))
		return
	}

	// A payment of this checkout has been received already: its money went back
	// or waits for an operator. The order must not take a second payment.
	var paidBefore bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents
		WHERE checkout_session_id = $1 AND state IN ('succeeded', 'manual_review'))`, cs.ID).Scan(&paidBefore); err != nil {
		h.logger.Error("public_checkout_recover: payment lookup failed",
			slog.String("checkout_session_id", cs.ID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
		))
		return
	}
	if paidBefore {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.abandoned", "This checkout has ended. Choose the tickets again.", r,
		))
		return
	}

	// The order this checkout wrote, locked before the session's places like
	// every order change of a checkout: it names the places of the old hold
	// (below), a recovered hold takes over its use of the code, and the order
	// follows the checkout onto the new hold (step 11).
	openOrder, orderErr := csTxQ.GetOrderByCheckoutSession(ctx, cs.ID)
	hasOrder := orderErr == nil
	if hasOrder {
		openOrder, orderErr = csTxQ.LockOrderForUpdate(ctx, openOrder.ID, openOrder.OrgID)
	}
	if orderErr != nil && (hasOrder || !errors.Is(orderErr, pgx.ErrNoRows)) {
		h.logger.Error("public_checkout_recover: order lookup failed",
			slog.String("checkout_session_id", cs.ID.String()),
			slog.String("error", orderErr.Error()),
		)
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
		))
		return
	}

	origSeats, err := resQ.ListReservationSeats(ctx, origRes.ID)
	if err != nil {
		h.logger.Error("public_checkout_recover: list reservation seats failed",
			slog.String("reservation_id", origRes.ID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"checkout.reservation_failed", "We could not load your hold. Try again in a minute.", r,
		))
		return
	}

	origGA, err := resQ.ListReservationGAItems(ctx, origRes.ID)
	if err != nil {
		h.logger.Error("public_checkout_recover: list reservation GA lines failed",
			slog.String("reservation_id", origRes.ID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"checkout.reservation_failed", "We could not load your hold. Try again in a minute.", r,
		))
		return
	}

	hasSeats := len(origSeats) > 0
	hasGA := len(origGA) > 0
	expiresAt := time.Now().UTC().Add(hcheckout.DefaultReservationTTL)

	// Legacy fallback: reservations created before migration 0063 have no GA
	// lines. A GA-only legacy reservation is re-captured from origRes.TierID +
	// origRes.Quantity like the original WID-0c implementation did.
	legacyGA := !hasSeats && !hasGA

	// Ending a hold deletes its seat links, so "no links" is not yet "no
	// seats": what the hold was made of comes from the order (held_units.go).
	if !hasSeats {
		var orderID *uuid.UUID
		if hasOrder {
			orderID = &openOrder.ID
		}
		units, uerr := hcheckout.LoadHeldUnits(ctx, resQ, origRes, orderID)
		if uerr != nil {
			h.logger.Error("public_checkout_recover: reading the units of the hold failed",
				slog.String("reservation_id", origRes.ID.String()),
				slog.String("error", uerr.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.reservation_failed", "We could not load your hold. Try again in a minute.", r,
			))
			return
		}
		if units.MayHaveSeats(origGA, origRes.Quantity) {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
				"reservation.seats_conflict",
				"Your seats are not held any more. Choose the seats again.",
				r,
				map[string]any{"conflicts": []map[string]string{}},
			))
			return
		}
	}
	if legacyGA && hasOrder && openOrder.Status == ordering.StatusExpired {
		// Without lines the expired order cannot be opened again, and a
		// payable checkout must not stand on an expired order.
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"reservation.over_capacity", "We cannot restore your hold. Choose the tickets again.", r,
		))
		return
	}

	// ── 7. Re-capture the WHOLE cart in ONE transaction (one TTL) ─────────────
	invQ := h.inventoryQueries.WithTx(tx)
	// Re-pricing reads tiers and price windows after the places are locked:
	// through this connection, never the pool (public_feed_checkout.go 9b).
	var tierQ *gen.Queries
	if h.tierQueries != nil {
		tierQ = h.tierQueries.WithTx(tx)
	}

	var (
		locked     []gen.SessionSeatRow
		newVersion int64
		seatQty    int32
	)

	if hasSeats {
		// ── 7a. Seated portion: lock + conflict-check the original seats ──────
		seatKeys := make([]string, len(origSeats))
		for i, s := range origSeats {
			seatKeys[i] = s.SeatKey
		}
		normalizedSeats, _, normErr := hcheckout.NormalizeSeatKeys(seatKeys)
		if normErr != nil || len(normalizedSeats) == 0 {
			// Seat keys came from the DB, so this should never fire in practice.
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.reservation_failed", "We cannot restore your hold. Choose the tickets again.", r,
			))
			return
		}
		seatQty = int32(len(normalizedSeats)) //nolint:gosec

		// Bump seat_status_version.
		newVersion, err = resQ.IncrementSessionSeatStatusVersion(ctx, origRes.SessionID)
		if err != nil {
			h.logger.Error("public_checkout_recover: increment seat_status_version failed",
				slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.status_version_failed", "We could not hold the tickets. Try again in a minute.", r,
			))
			return
		}

		// Lock seats FOR UPDATE in seat_key order.
		locked, err = resQ.LockSessionSeatsForHold(ctx, origRes.SessionID, normalizedSeats)
		if err != nil {
			h.logger.Error("public_checkout_recover: lock seats failed",
				slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.lock_seats_failed", "We could not check the seats. Try again in a minute.", r,
			))
			return
		}

		// Check conflicts (per-seat availability map on failure).
		conflicts := hcheckout.SeatConflicts(normalizedSeats, locked)
		if len(conflicts) > 0 {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
				"reservation.seats_conflict",
				"Some of your seats are no longer free. Choose other seats.",
				r,
				map[string]any{"conflicts": conflicts},
			))
			return
		}

		// Recovery mints a BRAND-NEW hold, so the category gate applies:
		// a category closed (or out of its sale window) since the original
		// checkout started does not take the seats again.
		if gateErr := hcheckout.CheckSeatCategoriesSellable(ctx, resQ, origRes.SessionID, locked, time.Now().UTC()); gateErr != nil {
			hcheckout.WriteCategoryGateError(w, r, gateErr)
			return
		}

		// Reserve session-level capacity for the seats (nil tier).
		if _, err := invQ.ReserveCapacity(ctx, origRes.SessionID, nil, seatQty); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
					"reservation.over_capacity", "There are not enough free places to restore your hold. Choose the tickets again.", r,
				))
				return
			}
			h.logger.Error("public_checkout_recover: reserve seat capacity failed",
				slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.capacity_failed", "We could not hold the tickets. Try again in a minute.", r,
			))
			return
		}
	}

	// ── 7b. GA portion: re-reserve session-level capacity (AB-51 — the
	// per-tier truth is the ga_unit allocation done in 7e-bis below).
	var gaQty int32
	for i := range origGA {
		gaQty += origGA[i].Quantity
	}
	// Lock order (AGENTS.md): sessions.seat_status_version FIRST, then
	// inventory_ledger, then the places. A pure-GA recovery has not bumped
	// it in the seated block above, so do it here rather than just before
	// the allocation in 7e-bis.
	if newVersion == 0 && (gaQty > 0 || legacyGA) {
		newVersion, err = resQ.IncrementSessionSeatStatusVersion(ctx, origRes.SessionID)
		if err != nil {
			h.logger.Error("public_checkout_recover: increment seat_status_version failed",
				slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.status_version_failed", "We could not hold the tickets. Try again in a minute.", r,
			))
			return
		}
	}
	if gaQty > 0 {
		gaGateLines := make([]hcheckout.GALine, 0, len(origGA))
		for i := range origGA {
			gaGateLines = append(gaGateLines, hcheckout.GALine{TierID: origGA[i].TierID, Quantity: origGA[i].Quantity})
		}
		if gateErr := hcheckout.CheckGALinesSellable(ctx, resQ, origRes.SessionID, gaGateLines, time.Now().UTC()); gateErr != nil {
			hcheckout.WriteCategoryGateError(w, r, gateErr)
			return
		}
		if _, err := invQ.ReserveCapacity(ctx, origRes.SessionID, nil, gaQty); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
					"reservation.over_capacity", "There are not enough free places to restore your hold. Choose the tickets again.", r,
				))
				return
			}
			h.logger.Error("public_checkout_recover: reserve GA capacity failed",
				slog.String("session_id", origRes.SessionID.String()),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.capacity_failed", "We could not hold the tickets. Try again in a minute.", r,
			))
			return
		}
	}

	// ── 7c. Legacy GA fallback (pre-0063 reservation without GA lines) ────────
	if legacyGA {
		gaQty = origRes.Quantity
		if gaQty <= 0 {
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.reservation_failed", "We cannot restore your hold. Choose the tickets again.", r,
			))
			return
		}
		if _, err := invQ.ReserveCapacity(ctx, origRes.SessionID, origRes.TierID, gaQty); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				details := map[string]any{"requested": gaQty}
				if origRes.TierID != nil {
					details["tier_id"] = origRes.TierID.String()
				}
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
					"reservation.over_capacity",
					"There are not enough free places to restore your hold. Choose the tickets again.",
					r,
					details,
				))
				return
			}
			h.logger.Error("public_checkout_recover: reserve GA capacity failed",
				slog.String("session_id", origRes.SessionID.String()),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.capacity_failed", "We could not hold the tickets. Try again in a minute.", r,
			))
			return
		}
	}

	// ── 7d. Insert the replacement reservation ────────────────────────────────
	// Tier pointer convention mirrors checkout/start: single-tier pure-GA holds
	// keep the reservation.tier_id column populated; mixed and multi-tier holds
	// leave it NULL and rely on the seat links / GA lines.
	var tierIDPtr *uuid.UUID
	switch {
	case legacyGA:
		tierIDPtr = origRes.TierID
	case !hasSeats && len(origGA) == 1:
		tid := origGA[0].TierID
		tierIDPtr = &tid
	}

	newRes, err := resQ.InsertReservation(
		ctx, origRes.OrgID, origRes.ChannelID, origRes.SessionID,
		tierIDPtr, nil, seatQty+gaQty, expiresAt,
	)
	if err != nil {
		h.logger.Error("public_checkout_recover: insert reservation failed",
			slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.insert_failed", "We could not hold the tickets. Try again in a minute.", r,
		))
		return
	}

	// ── 7e. Hold + link each seat ─────────────────────────────────────────────
	for _, s := range locked {
		if _, err := resQ.HoldSessionSeat(ctx, s.ID, newRes.ID, newVersion); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
					"reservation.seats_conflict",
					"Seat "+s.SeatKey+" is no longer free. Choose another seat.",
					r,
					map[string]any{"conflicts": []map[string]string{{"seat_key": s.SeatKey, "status": "unavailable"}}},
				))
				return
			}
			h.logger.Error("public_checkout_recover: hold seat failed",
				slog.String("seat_key", s.SeatKey), slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.hold_failed", "We could not hold the seat. Try again in a minute.", r,
			))
			return
		}
		if err := resQ.InsertReservationSeat(ctx, newRes.ID, s.ID); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation {
				httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
					"reservation.seats_conflict",
					"Seat "+s.SeatKey+" is held for another buyer. Choose another seat.",
					r,
					map[string]any{"conflicts": []map[string]string{{"seat_key": s.SeatKey, "status": "unavailable"}}},
				))
				return
			}
			h.logger.Error("public_checkout_recover: reservation_seats insert failed",
				slog.String("seat_key", s.SeatKey), slog.String("error", err.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.seats_link_failed", "We could not hold the seat. Try again in a minute.", r,
			))
			return
		}
	}

	// ── 7e-bis. Allocate concrete GA units for the replacement hold ───────────
	// (AB-51). Legacy pre-0063 reservations have no GA lines and keep the
	// counter-only accounting from 7c.
	if len(origGA) > 0 {
		gaVersion := newVersion
		for i := range origGA {
			g := origGA[i]
			tierID := g.TierID
			if _, uErr := hcheckout.AllocateGAUnitsTx(
				ctx, resQ, origRes.SessionID, newRes.ID, gaVersion,
				[]hcheckout.GAUnitLine{{TierID: &tierID, Quantity: g.Quantity}},
			); uErr != nil {
				var capErr *hcheckout.CapacityError
				if errors.As(uErr, &capErr) {
					httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
						"reservation.over_capacity",
						"There are not enough free places to restore your hold. Choose the tickets again.",
						r,
						map[string]any{
							"tier_id":   tierID.String(),
							"tier_name": g.TierName,
							"requested": g.Quantity,
						},
					))
					return
				}
				h.logger.Error("public_checkout_recover: GA unit allocation failed",
					slog.String("tier_id", tierID.String()), slog.String("error", uErr.Error()))
				httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
					"reservation.capacity_failed", "We could not hold the tickets. Try again in a minute.", r,
				))
				return
			}
		}
	}

	// ── 8. Re-price the whole cart through the platform pipeline ──────────────
	// Fresh tier prices — the stale snapshot on the checkout session is never
	// reused. Runs inside the tx so a pricing failure rolls the holds back.
	var lines []hcheckout.PricingLineInput
	currency := ""

	if hasSeats {
		seatLines, seatCurrency, errCode := h.seatPricingLines(ctx, tierQ, origRes.SessionID, locked)
		if errCode != "" {
			h.writePricingError(w, r, errCode)
			return
		}
		lines = append(lines, seatLines...)
		currency = seatCurrency
	}

	// GA lines: fresh price per tier, falling back to the stored snapshot when
	// the tier cannot be re-priced (defensive — e.g. pricing mode changed).
	gaUnitPrices := make([]int64, len(origGA))
	for i := range origGA {
		g := origGA[i]
		unit := g.UnitPrice
		if tierQ != nil {
			if tier, terr := tierQ.GetTicketTierByID(ctx, g.TierID, origRes.SessionID); terr == nil {
				if fresh, errCode := h.publicTierUnitPrice(ctx, tierQ, tier); errCode == "" {
					unit = fresh
				}
				if currency == "" {
					currency = tier.Currency
				}
			}
		}
		if currency == "" {
			currency = g.Currency
		}
		gaUnitPrices[i] = unit
		lines = append(lines, hcheckout.PricingLineInput{
			TierID:    g.TierID.String(),
			Quantity:  g.Quantity,
			UnitPrice: unit,
		})
	}

	if legacyGA {
		// Reprice from the tier when known; otherwise fall back to the original
		// per-unit snapshot derived from the confirmed subtotal.
		unit := int64(0)
		if cs.Subtotal != nil && origRes.Quantity > 0 {
			unit = *cs.Subtotal / int64(origRes.Quantity)
		}
		tierIDStr := ""
		if origRes.TierID != nil {
			tierIDStr = origRes.TierID.String()
			if tierQ != nil {
				if tier, terr := tierQ.GetTicketTierByID(ctx, *origRes.TierID, origRes.SessionID); terr == nil {
					if fresh, errCode := h.publicTierUnitPrice(ctx, tierQ, tier); errCode == "" {
						unit = fresh
					}
					if currency == "" {
						currency = tier.Currency
					}
				}
			}
		}
		lines = append(lines, hcheckout.PricingLineInput{
			TierID:    tierIDStr,
			Quantity:  origRes.Quantity,
			UnitPrice: unit,
		})
	}

	if currency == "" {
		currency = derefStringOrDefault(cs.Currency, "EUR")
	}

	// Re-validate the original promo against the fresh subtotal; drop it
	// silently when it no longer applies (expired, min-amount, exhausted).
	var subtotal int64
	for _, l := range lines {
		subtotal += l.UnitPrice * int64(l.Quantity)
	}
	var discount int64
	promoCodeID := (*uuid.UUID)(nil)
	if cs.PromoCodeID != nil && h.promoQueries != nil {
		if promo, perr := h.promoQueries.WithTx(tx).GetPromoCodeByID(ctx, *cs.PromoCodeID, cs.OrgID); perr == nil {
			// AB-45b: tier-restricted codes apply to eligible lines only —
			// same helper as confirm / public checkout (pass-7 review).
			d, errCode := hcheckout.ValidatePromoForLines(promo, hcheckout.TierLinesForSession(lines, newRes.SessionID.String(), currency), time.Now().UTC())
			if errCode == "" {
				// The limits are taken under the code's lock, as when the
				// order was first written (P0-1 defect D-02): this checkout's
				// own use ended with its hold, so a code used up meanwhile
				// is dropped like any other code that no longer applies.
				use := hcheckout.PromoUse{
					PromoCodeID: promo.ID, OrgID: cs.OrgID,
					SessionID: &newRes.SessionID, ReservationID: &newRes.ID,
				}
				if hasOrder {
					use.CustomerID, use.BuyerEmail = openOrder.CustomerID, derefString(openOrder.BuyerEmail)
				}
				refusal, rerr := hcheckout.ReservePromoUseTx(ctx, csTxQ, use)
				if rerr != nil {
					h.logger.Error("public_checkout_recover: reserve promo code use failed",
						slog.String("checkout_session_id", cs.ID.String()),
						slog.String("error", rerr.Error()),
					)
					httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
						"checkout.confirm_failed", "We could not confirm the checkout. Try again in a minute.", r,
					))
					return
				}
				errCode = refusal
			}
			if errCode == "" {
				discount = d
				promoCodeID = cs.PromoCodeID
			} else {
				h.logger.Info("public_checkout_recover: promo no longer applicable — dropped",
					slog.String("promo_code_id", cs.PromoCodeID.String()),
					slog.String("reason", errCode),
				)
			}
		}
	}

	bd := hcheckout.ComputePricingLines(lines, discount, currency, pricingRules)

	// ── 9. Persist the fresh GA lines for the replacement reservation ─────────
	for i := range origGA {
		g := origGA[i]
		if err := resQ.InsertReservationGAItem(ctx, newRes.ID, g.TierID, g.Quantity, gaUnitPrices[i]); err != nil {
			h.logger.Error("public_checkout_recover: insert GA line failed",
				slog.String("tier_id", g.TierID.String()),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.insert_failed", "We could not hold the tickets. Try again in a minute.", r,
			))
			return
		}
	}

	// ── 10. Reset checkout session to point to the new reservation ────────────
	// Steps 10-11 run on the hold's transaction, so the code's lock taken
	// above lasts until the order carries the recovered use.
	updatedCS, err := csTxQ.UpdateCheckoutSessionReservationAndReset(
		ctx, cs.ID, newRes.ID,
	)
	if err != nil {
		h.logger.Error("public_checkout_recover: update checkout session failed",
			slog.String("checkout_session_id", cs.ID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"checkout.update_failed", "We could not update the checkout. Try again in a minute.", r,
		))
		return
	}

	// ── 11. Re-confirm with the FRESH pricing-pipeline snapshot ───────────────
	updatedCS, err = csTxQ.ConfirmCheckoutSession(
		ctx, updatedCS.ID,
		bd.Subtotal, bd.Discount, bd.PlatformFee, bd.ProviderFee, bd.Tax, bd.Total,
		bd.Currency, promoCodeID,
	)
	if err != nil {
		h.logger.Error("public_checkout_recover: confirm checkout session failed",
			slog.String("checkout_session_id", cs.ID.String()),
			slog.String("error", err.Error()),
		)
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"checkout.confirm_failed", "We could not confirm the checkout. Try again in a minute.", r,
		))
		return
	}

	// An order that expired with the hold waits for payment again: the
	// checkout is payable, and a payment must find an order it can pay.
	if hasOrder && openOrder.Status == ordering.StatusExpired {
		if err := reopenRecoveredOrderTx(ctx, tx, openOrder, newRes.ID); err != nil {
			h.logger.Error("public_checkout_recover: re-opening the order failed",
				slog.String("order_id", openOrder.ID.String()),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.update_failed", "We could not update the checkout. Try again in a minute.", r,
			))
			return
		}
		openOrder.Status = ordering.StatusPendingPayment
	}

	// An order still waiting for its payment follows the checkout onto the
	// new hold: its reservation, expiry, money and code. Without this the
	// recovered use of the code sat on an order whose hold had ended, so no
	// later checkout counted it, and the paid order kept the old discount.
	// A legacy GA hold has no lines to re-price the order from.
	if hasOrder && openOrder.Status == ordering.StatusPendingPayment && !legacyGA {
		tierPrices := make(map[uuid.UUID]int64, len(lines))
		for _, l := range lines {
			if id, perr := uuid.Parse(l.TierID); perr == nil {
				tierPrices[id] = l.UnitPrice
			}
		}
		if _, err := ordering.UpdateOrderFromCheckout(ctx, csTxQ, ordering.UpdateInput{
			OrderID: openOrder.ID,
			OrgID:   openOrder.OrgID,
			CreateInput: ordering.CreateInput{
				CheckoutSessionID: cs.ID,
				EventID:           openOrder.EventID,
				Actor:             ordering.ActorSystem,
				ExternalRef:       openOrder.ExternalRef,
				ChargePercentBP:   openOrder.ChargePercentBP,
				TierUnitPrices:    tierPrices,
			},
		}); err != nil {
			h.logger.Error("public_checkout_recover: update order failed",
				slog.String("order_id", openOrder.ID.String()),
				slog.String("error", err.Error()),
			)
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"checkout.update_failed", "We could not update the checkout. Try again in a minute.", r,
			))
			return
		}
	}

	// A checkout from before the linked-order close can still carry a
	// pending product hold after the original reservation ended.
	if cs.State == "expired" || origRes.State == "expired" || origRes.State == "cancelled" {
		status := shop.StatusExpired
		if origRes.State == "cancelled" {
			status = shop.StatusCancelled
		}
		if err := shop.CloseLinkedShopOrderTx(ctx, csTxQ, cs.ID, status); err != nil {
			h.refuseShopItems(w, r, err)
			return
		}
	}
	ticketPart, shopPart, err := hcheckout.PayableTotal(ctx, tx, updatedCS)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.commit_failed", "We could not hold the tickets. Try again in a minute.", r,
		))
		return
	}

	h.logger.Info("public_checkout_recover: reservation recovered",
		slog.String("checkout_token", checkoutToken),
		slog.String("old_reservation_id", origRes.ID.String()),
		slog.String("new_reservation_id", newRes.ID.String()),
		slog.Int("seat_count", int(seatQty)),
		slog.Int("ga_quantity", int(gaQty)),
		slog.Int64("total", bd.Total),
		slog.String("currency", bd.Currency),
	)

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"checkout_session": recoverCheckoutSession(updatedCS, ticketPart, shopPart),
		"checkout_token":   checkoutToken,
		"expires_at":       expiresAt.Format(time.RFC3339),
		"pricing":          bd,
	})
}

// reopenRecoveredOrderTx moves the expired order of a recovered checkout back
// to pending_payment. A customer has at most one open order per session
// (orders_one_pending_per_customer_session_uq): when the buyer has started
// another one meanwhile, this order waits without its customer link, like a
// second open order of checkout/start, and the link is kept on the new hold,
// from which a paid order takes it back.
func reopenRecoveredOrderTx(ctx context.Context, tx pgx.Tx, order gen.OrderRow, reservationID uuid.UUID) error {
	reopen := func(sp pgx.Tx) error {
		ok, err := gen.New(sp).ReopenExpiredOrderForLatePayment(ctx, order.ID)
		if err == nil && !ok {
			err = errors.New("the order is not expired any more")
		}
		return err
	}
	err := pgx.BeginFunc(ctx, tx, reopen)
	var pgErr *pgconn.PgError
	if err == nil || order.CustomerID == nil || !errors.As(err, &pgErr) || pgErr.Code != pgUniqueViolation {
		return err
	}
	return pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		if _, err := sp.Exec(ctx, `UPDATE reservations SET customer_id = $2 WHERE id = $1`, reservationID, *order.CustomerID); err != nil {
			return err
		}
		if _, err := sp.Exec(ctx, `UPDATE orders SET customer_id = NULL WHERE id = $1`, order.ID); err != nil {
			return err
		}
		return reopen(sp)
	})
}

func recoverCheckoutSession(cs gen.CheckoutSessionRow, ticketPart, shopPart int64) hcheckout.CheckoutSessionResponse {
	resp := hcheckout.CheckoutSessionFromRow(cs)
	if shopPart > 0 {
		total := ticketPart + shopPart
		subtotal := derefInt64(cs.Subtotal) + shopPart
		resp.Total = &total
		resp.Subtotal = &subtotal
	}
	return resp
}

// ─────────────────────────────────────────────────────────────────────────────
// Internal helpers
// ─────────────────────────────────────────────────────────────────────────────

// derefInt64 dereferences an *int64, returning 0 if nil.
func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// derefString dereferences a *string, returning "" if nil.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// derefStringOrDefault returns the dereferenced value or fallback if nil/empty.
func derefStringOrDefault(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}
