// public_feed_quote.go implements the read-only price quote of a public cart.
//
// Endpoint:
//
//	POST /v1/public/feeds/{feed_token}/checkout/quote
//
// The widget's cart sheet shows the buyer what they will pay BEFORE they pay:
// the subtotal, the promo discount, the service charge and the total. The
// numbers come from here, never from arithmetic in the browser (guardrail #15),
// and they come through the SAME pricing path as checkout/start — the
// channel's fee (channelPricingRules), the tier price windows, the seat tier
// bindings, ValidatePromoForLines and CheckPromoLimits, then
// ComputePricingLines — so the quote is the amount the payment page asks for.
//
// What it does NOT do: it takes no row lock, bumps no seat_status_version,
// reserves no capacity, inserts no reservation, checkout session or order, and
// calls no payment provider. A quote leaves nothing behind.
//
// Request body: the lines of checkout/start (session_id, seats[], ga_items[])
// plus the optional promo_code. The quote never sees who is buying, so it
// cannot answer whether a given address already used a code: the per-customer
// cap is checked by checkout/start only.
package hfeed

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/promoattempts"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/conversions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdpolicy"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// PublicFeedCheckoutQuoteRequest is the JSON body for
// POST /v1/public/feeds/{feed_token}/checkout/quote.
type PublicFeedCheckoutQuoteRequest struct {
	shopItemsInput
	SessionID     string         `json:"session_id"`
	PromoCode     *string        `json:"promo_code"`
	Seats         []string       `json:"seats,omitempty"`
	GaItems       []PublicGAItem `json:"ga_items,omitempty"`
	HoldToken     string         `json:"hold_token,omitempty"`
	CheckoutToken string         `json:"checkout_token,omitempty"`
	// MarketingConsent is the buyer's tick on the organizer's mailings
	// (spec 51-1); ticked, it may earn the organizer's reward code.
	MarketingConsent *PublicMarketingConsent `json:"marketing_consent,omitempty"`
	// BuyerContext, AddToCartID, SeatsConsidered and CartEvent feed the
	// cart's AddToCart or InitiateCheckout for Meta / GA4 (cart_conversions.go,
	// spec 68 section 3.1): queued only when buyer_context says
	// tracking_consent true and add_to_cart_id is usable. cart_event is
	// "add_to_cart" (the default) or "initiate_checkout"; any other value
	// queues nothing. They are read leniently: a wrong value drops the event,
	// never the quote.
	BuyerContext    json.RawMessage `json:"buyer_context,omitempty"`
	AddToCartID     json.RawMessage `json:"add_to_cart_id,omitempty"`
	SeatsConsidered json.RawMessage `json:"seats_considered,omitempty"`
	CartEvent       json.RawMessage `json:"cart_event,omitempty"`
}

// PublicFeedCheckoutQuoteResponse is the 200 body.
type PublicFeedCheckoutQuoteResponse struct {
	Pricing       hcheckout.PricingBreakdown `json:"pricing"`
	Shop          *checkoutShopPricing       `json:"shop,omitempty"`
	CheckoutToken string                     `json:"checkout_token,omitempty"`
	LinesVersion  *int64                     `json:"lines_version,omitempty"`
	// PromoApplied is true when a promo_code was supplied and its discount is
	// part of Pricing.
	PromoApplied bool `json:"promo_applied"`
	// MarketingDiscountApplied is true when the cart's discount is the reward
	// for the marketing consent (it then won over any typed code).
	MarketingDiscountApplied bool `json:"marketing_discount_applied"`
}

// HandlePublicFeedCheckoutQuote serves
// POST /v1/public/feeds/{feed_token}/checkout/quote.
func (h *Handler) HandlePublicFeedCheckoutQuote(w http.ResponseWriter, r *http.Request) {
	// A price is a statement about one moment and one cart: never stored by a
	// browser, a proxy or a CDN, whatever the answer (even a refusal).
	w.Header().Set("Cache-Control", "no-store")
	if h.publicFeedQueries == nil || h.reservationQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}
	feedToken := chi.URLParam(r, "feed_token")

	// Same buckets as every other public feed route: the feed token's site-wide
	// bucket AND the per-IP one, both always evaluated.
	if !h.enforceRateLimit(w, r, "feed.rate_limited", h.rl.CheckFeedToken, feedToken) {
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.invalid_body", "We could not read the request body. Send it again.", r,
		))
		return
	}
	if len(body) == 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.empty_body", "The request has no body. Send the cart as JSON.", r,
		))
		return
	}
	var req PublicFeedCheckoutQuoteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.invalid_json", "The request body is not valid JSON. Fix it and send it again.", r,
		))
		return
	}
	sessionID, err := uuid.Parse(req.SessionID)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"checkout.invalid_session_id", "Send session_id as a UUID.", r,
			map[string]any{"field": "session_id"},
		))
		return
	}
	hasSeats := len(req.Seats) > 0
	hasGA := len(req.GaItems) > 0
	req.HoldToken = strings.TrimSpace(req.HoldToken)
	req.CheckoutToken = strings.TrimSpace(req.CheckoutToken)
	shopItems, err := parseShopItems(req.ShopItems, sessionID)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	fromHold := len(shopItems) != 0 && req.HoldToken != ""
	if req.CheckoutToken != "" && (hasSeats || hasGA || req.HoldToken != "" || len(shopItems) != 0) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.invalid_body", "Send checkout_token with session_id to read the saved cart.", r,
		))
		return
	}
	if fromHold && hasGA {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope(
			ErrCodeHoldAndSeats, "Send either hold_token or the ticket selection.", r,
		))
		return
	}
	if !hasSeats && !hasGA && !fromHold && req.CheckoutToken == "" {
		if len(shopItems) != 0 {
			h.refuseShopItems(w, r, shopTicketRequired())
			return
		}
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"checkout.missing_items", "The cart is empty. Send seats[] or ga_items[].", r,
			map[string]any{"field": "seats"},
		))
		return
	}
	parsedGATierIDs := make([]uuid.UUID, 0, len(req.GaItems))
	for i, item := range req.GaItems {
		tid, perr := uuid.Parse(item.TierID)
		if perr != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"checkout.invalid_tier_id", fmt.Sprintf("Send ga_items[%d].tier_id as a UUID.", i), r,
				map[string]any{"field": "ga_items", "index": i},
			))
			return
		}
		if item.Quantity <= 0 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"checkout.invalid_qty", fmt.Sprintf("Send ga_items[%d].quantity as a whole number, 1 or more.", i), r,
				map[string]any{"field": "ga_items", "index": i},
			))
			return
		}
		parsedGATierIDs = append(parsedGATierIDs, tid)
	}

	if code, msg := checkCartCaps(req.Seats, req.GaItems); code != "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(code, msg, r))
		return
	}

	// A spent refused-code budget turns the request away before it costs any
	// database work; otherwise the request holds a slot of it, which only a
	// refused code keeps (see PromoFailureLimiter).
	promoAttempt, promoBlocked := h.reservePromoAttempt(w, r, feedToken, strings.TrimSpace(derefOr(req.PromoCode)) != "")
	if promoBlocked {
		return
	}
	defer promoAttempt.Release()

	ctx := r.Context()

	checkCtx, err := h.publicFeedQueries.GetPublicCheckoutContext(ctx, feedToken, sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusForbidden, httputil.ErrorEnvelope(
				"feed.session_not_on_feed", "This session is not on sale here. Check the link.", r,
			))
			return
		}
		h.logger.Error("public_feed_quote: context lookup failed",
			slog.String("session_id", sessionID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"checkout.context_failed", "We could not check this checkout. Try again in a minute.", r,
		))
		return
	}
	if req.CheckoutToken != "" {
		h.quoteEditableShopCart(w, r, checkCtx, req)
		return
	}
	var heldSeats []gen.SessionSeatRow
	if fromHold {
		var ok bool
		heldSeats, ok = h.quoteShopHoldSeats(w, r, checkCtx, req.HoldToken)
		if !ok {
			return
		}
		if !hasSeats {
			for _, seat := range heldSeats {
				req.Seats = append(req.Seats, seat.SeatKey)
			}
		}
		hasSeats = true
	}
	// A session a partner box office sells (migration 0221): 409
	// session.sold_externally, the answer checkout/start gives.
	if gateErr := hcheckout.CheckSessionSellable(ctx, h.reservationQueries, sessionID, time.Now().UTC()); gateErr != nil {
		hcheckout.WriteCategoryGateError(w, r, gateErr)
		return
	}
	pricingRules := h.channelPricingRules(ctx, checkCtx.OrgID, checkCtx.SalesChannelID)

	// ── GA lines: the SAME resolution checkout/start uses ──────────────────────
	pricedGA, priceErr := h.priceGAItems(ctx, sessionID, req.GaItems, parsedGATierIDs)
	if priceErr != "" {
		h.writePricingError(w, r, priceErr)
		return
	}
	lines := gaPricingLines(pricedGA)
	if !h.checkPublicCartTicketTypes(ctx, w, r, hasSeats, parsedGATierIDs, len(shopItems) != 0) {
		return
	}
	currency := cartCurrency(pricedGA, "")

	// ── Seated lines (same resolution as checkout/start step 11, minus the
	// locks): the seats' tier bindings decide the prices. ─────────────────────
	if hasSeats {
		normalizedSeats, dupKey, normErr := hcheckout.NormalizeSeatKeys(req.Seats)
		if normErr != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"reservation.duplicate_seat", "Each seat can appear only once in seats[].", r,
				map[string]any{"seat_key": dupKey},
			))
			return
		}
		if len(normalizedSeats) == 0 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"reservation.invalid_seats", "Choose at least one seat: send a seat_key in seats[].", r,
				map[string]any{"field": "seats"},
			))
			return
		}
		mode, merr := h.reservationQueries.GetSessionAdmissionModeByID(ctx, sessionID)
		if merr != nil {
			if errors.Is(merr, pgx.ErrNoRows) {
				httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
					"reservation.session_not_found", "We cannot find this session.", r,
				))
				return
			}
			h.logger.Error("public_feed_quote: admission mode lookup failed", slog.String("error", merr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.admission_lookup_failed", "We could not load the session. Try again in a minute.", r,
			))
			return
		}
		if mode.AdmissionMode == hcheckout.AdmissionGeneralAdmission {
			httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
				"reservation.seats_not_supported",
				"This session has no seat plan. Send ga_items[] instead of seats[].",
				r,
				map[string]any{"admission_mode": mode.AdmissionMode},
			))
			return
		}
		seats := heldSeats
		var serr error
		if fromHold {
			if len(normalizedSeats) != len(heldSeats) {
				writeHoldConfirmRefusal(w, r, holdConfirmChanged)
				return
			}
		} else {
			seats, serr = h.reservationQueries.ListSessionSeatsByKeys(ctx, sessionID, normalizedSeats)
		}
		if serr != nil {
			h.logger.Error("public_feed_quote: read seats failed", slog.String("error", serr.Error()))
			httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
				"reservation.lock_seats_failed", "We could not check the seats. Try again in a minute.", r,
			))
			return
		}
		// A seat that is gone or already taken is the same 409 checkout/start
		// answers, so the widget handles both with one branch.
		if conflicts := hcheckout.SeatConflicts(normalizedSeats, seats); len(conflicts) > 0 {
			httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
				"reservation.seats_conflict",
				"Some of the chosen seats are not free. Choose other seats.",
				r,
				map[string]any{"conflicts": conflicts},
			))
			return
		}
		// The same "may this category still be sold?" checks the hold runs,
		// without its transaction: both only read. A price for a closed
		// category, or one outside its sale window, would be a promise
		// checkout/start refuses to keep.
		if gateErr := hcheckout.CheckSeatCategoriesSellable(ctx, h.reservationQueries, sessionID, seats, time.Now().UTC()); gateErr != nil {
			hcheckout.WriteCategoryGateError(w, r, gateErr)
			return
		}
		seatLines, seatCurrency, errCode := h.seatPricingLines(ctx, h.tierQueries, sessionID, seats)
		if errCode != "" {
			h.writePricingError(w, r, errCode)
			return
		}
		lines = append(seatLines, lines...)
		currency = cartCurrency(pricedGA, seatCurrency)
		if currency == "" {
			currency = "EUR" // defensive default, as in checkout/start: no tier bound anywhere
		}
	}

	if len(req.GaItems) > 0 {
		if gateErr := hcheckout.CheckGALinesSellable(ctx, h.reservationQueries, sessionID, gaGateLines(parsedGATierIDs, req.GaItems), time.Now().UTC()); gateErr != nil {
			hcheckout.WriteCategoryGateError(w, r, gateErr)
			return
		}
	}

	// ── Promo: the same lookup and the same two checks as checkout/start ───────
	var discount int64
	promoApplied := false
	promoRow, lookupErr := h.findPromoCode(ctx, checkCtx.OrgID, derefOr(req.PromoCode))
	pj := h.newPromoJournal(r, promoattempts.SurfaceWidgetQuote, checkCtx.OrgID, checkCtx.SalesChannelID, sessionID, derefOr(req.PromoCode))
	if lookupErr != nil {
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			pj.record(ctx, nil, "promo.not_found")
			h.refusePromo(w, r, promoAttempt, "promo.not_found")
			return
		}
		h.logger.Error("public_feed_quote: promo lookup failed", slog.String("error", lookupErr.Error()))
		h.refusePromo(w, r, promoAttempt, "checkout.promo_lookup_failed")
		return
	}
	mk, ok := h.marketingFor(ctx, w, r, checkCtx.OrgID, checkCtx.SessionID, req.MarketingConsent)
	if !ok {
		return
	}
	if mk.typedRewardRefused(promoRow) {
		pj.record(ctx, promoRow, promoNotApplicable)
		h.refusePromo(w, r, promoAttempt, promoNotApplicable)
		return
	}
	tierLines := hcheckout.TierLinesForSession(lines, sessionID.String(), currency)
	var typedID *uuid.UUID
	if promoRow != nil {
		var errCode string
		discount, typedID, errCode = h.applyPromoDiscount(ctx, h.promoQueries, promoRow, tierLines, "")
		pj.record(ctx, promoRow, errCode)
		if errCode != "" {
			h.refusePromoFor(w, r, promoAttempt, errCode, promoRow, h.promoQueries)
			return
		}
		// A code that fits but takes nothing off (free tickets, an eligible
		// subtotal of zero) is not "applied": a buyer must not be told a code
		// worked when the price did not move.
		promoApplied = discount > 0
	}
	// The marketing reward competes with the typed code (the larger wins).
	// No e-mail here, so its one-use-per-buyer cap is checked at start; its
	// max_uses is checked here as at start.
	discount, _, rewardWon, block := h.pickDiscount(ctx, h.promoQueries, mk, tierLines, "", discount, typedID)
	if block != "" {
		writeMarketingBlock(w, r, block)
		return
	}
	if rewardWon {
		promoApplied = false
	}

	bd := hcheckout.ComputePricingLines(lines, discount, currency, pricingRules)
	var shopQuote *checkoutShopPricing
	if len(shopItems) != 0 {
		pricing, err := quoteShopItems(ctx, h.publicFeedQueries, checkCtx, bd, lines, shopItems, req.AgeConfirmed)
		if err != nil {
			h.refuseShopItems(w, r, err)
			return
		}
		shopQuote = &pricing
	}
	httputil.WriteJSON(w, http.StatusOK, PublicFeedCheckoutQuoteResponse{
		Pricing:                  bd,
		Shop:                     shopQuote,
		PromoApplied:             promoApplied,
		MarketingDiscountApplied: rewardWon && discount > 0,
	})
	h.queueQuoteAddToCart(r, checkCtx.OrgID, sessionID, req, cartConversionPricing(bd, shopQuote))
}

func (h *Handler) quoteShopHoldSeats(w http.ResponseWriter, r *http.Request, check gen.PublicCheckoutContextRow, token string) ([]gen.SessionSeatRow, bool) {
	ctx := r.Context()
	hold, err := h.reservationQueries.GetPublicHoldByTokenHash(ctx, holdpolicy.HashHoldToken(token))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (hold.OrgID != check.OrgID || hold.ChannelID != check.SalesChannelID || hold.SessionID != check.SessionID)) {
		writeHoldNotFound(w, r)
		return nil, false
	}
	if err != nil {
		h.refuseShopItems(w, r, err)
		return nil, false
	}
	if !holdLive(gen.HoldCheckoutRow{State: hold.State, ExpiresAt: hold.ExpiresAt, ClosingStartedAt: hold.ClosingStartedAt}, time.Now().UTC()) {
		writeHoldExpired(w, r)
		return nil, false
	}
	seats, err := h.reservationQueries.ListReservationSeats(ctx, hold.ID)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return nil, false
	}
	for i := range seats {
		seat := &seats[i]
		if seat.Status != "held" || seat.ReservationID == nil || *seat.ReservationID != hold.ID || seat.SessionID != check.SessionID {
			writeHoldExpired(w, r)
			return nil, false
		}
		// SeatConflicts checks that every requested key is in this hold.
		// Only the returned rows are marked available for this quote.
		seat.Status = "available"
	}
	if len(seats) == 0 {
		writeHoldExpired(w, r)
		return nil, false
	}
	return seats, true
}

func (h *Handler) quoteEditableShopCart(w http.ResponseWriter, r *http.Request, check gen.PublicCheckoutContextRow, req PublicFeedCheckoutQuoteRequest) {
	if h.pool == nil {
		h.refuseShopItems(w, r, errors.New("checkout database unavailable"))
		return
	}
	ctx := r.Context()
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := gen.New(tx)
	cs, err := q.GetCheckoutSessionByToken(ctx, req.CheckoutToken)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (cs.OrgID != check.OrgID || cs.ChannelID != check.SalesChannelID)) {
		writeShopQuoteNotFound(w, r)
		return
	}
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	order, err := editableShopOrder(ctx, q, cs)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (order.SessionID != check.SessionID || order.EventID != check.EventID)) {
		writeShopQuoteNotFound(w, r)
		return
	}
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	pricing, err := storedShopTicketPricing(ctx, q, cs, order)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	orders, err := q.ListLinkedShopOrders(ctx, cs.ID, cs.OrgID)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	items, err := buildLinkedShopItemsResponse(ctx, q, cs, orders, false)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	settings, err := q.GetShopSettings(ctx, cs.OrgID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.refuseShopItems(w, r, err)
		return
	}
	items.AgeGateMinAge = settings.AgeGateMinAge
	// Release the read snapshot before tracking uses the pool.
	if err := tx.Commit(ctx); err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, PublicFeedCheckoutQuoteResponse{
		Pricing: pricing, Shop: &items.checkoutShopPricing, CheckoutToken: cs.CheckoutToken, LinesVersion: &items.LinesVersion,
	})
	h.queueQuoteAddToCart(r, check.OrgID, check.SessionID, req, cartConversionPricing(pricing, &items.checkoutShopPricing))
}

func writeShopQuoteNotFound(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
		"checkout.not_found", "We cannot find an editable checkout for this date. Open the ticket page again.", r,
	))
}

// queueQuoteAddToCart queues the cart's AddToCart ("atc:<id>") or, with
// cart_event "initiate_checkout", its InitiateCheckout ("ic:<id>") once per
// add_to_cart_id (the event id dedups repeats), only with the buyer's
// explicit yes.
func (h *Handler) queueQuoteAddToCart(r *http.Request, orgID, sessionID uuid.UUID,
	req PublicFeedCheckoutQuoteRequest, bd hcheckout.PricingBreakdown) {
	id := parseAddToCartID(req.AddToCartID)
	kind := parseCartEvent(req.CartEvent)
	if id == "" || kind == "" || h.cartConversions == nil || !buyerContextConsents(req.BuyerContext) {
		return
	}
	cleaned := conversions.CleanBuyerContext(req.BuyerContext, httputil.TrustedClientIP(r, 0), r.UserAgent())
	eventID, seats := addToCartEventIDPfx+id, parseSeatsConsidered(req.SeatsConsidered)
	if kind == conversions.KindInitiateCheckout {
		// seats_considered belongs to AddToCart only.
		eventID, seats = checkoutEventIDPfx+id, 0
	}
	h.queueCartEvent(r.Context(), orgID, kind, eventID, sessionID, bd, cleaned, seats)
}
