// cmd_order_create.go — spec §7.7 CREATE_ORDER_EXT over the order aggregate
// (feature #492, W1-B1b).
//
// The WordPress plugin calls CREATE_ORDER_EXT once per WooCommerce checkout
// attempt, and it may call it MANY times for the same basket: the buyer bounces
// off the payment page, edits the cart, comes back. The command therefore is
// not "insert an order" but "make the platform's open order for this event
// session say exactly what the site just told me", which the spec spells out in
// eight steps:
//
//  1. gateway session alive                      → resultCode 1 otherwise
//  2. actionEventId in this channel's org scope  → -3 otherwise
//     sales open on that session                 → 101 bil24.sales_closed
//  3. the cart exists and matches `lines`        → ordering.ReconcileLines,
//     capacity refusal                           → 101 bil24.category_sold_out
//  4. buyer resolved from fullName/phone/email   → customers.Resolve
//  5. one open order per (customer, session):    → same orderId, rewritten
//     a live hold reuses it, a dead one expires the old order and mints a new
//  6. checkout session inserted + pricing-confirmed with the channel fee and
//     the first applicable promo code
//  7. orders row pending_payment / bil24_gateway / external_ref = request
//     orderId
//  8. the site's own total / chargePercent / expectedPrice are recorded as
//     EVIDENCE in order_events.created.payload.client_reported and never used
//     as an input to our arithmetic
//
// Transaction boundary. Steps 4–7 run in one transaction opened from
// OrderDeps.Pool: buyer, checkout session and order aggregate commit together
// or not at all. Step 3 deliberately runs OUTSIDE it — the hold mutators
// (hcheckout.ExtendHold / ShrinkHold) each own their transaction, and the
// pricing and promo reads that follow are pool-bound and would not observe an
// uncommitted cart. That is not a loss of atomicity that matters: the cart is
// already a separately committed entity (every RESERVE commits on its own), and
// a reconciled-but-unordered cart is exactly the state a plain RESERVE leaves
// behind.
package hbil24

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/promoattempts"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/customers"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// orderUnit is one purchasable unit of the reconciled cart, already priced.
// The order aggregate re-derives its own units from the reservation; these
// exist only to feed ComputePricingLines and the promo evaluation, which both
// need the per-unit (tier, price) pairs before any order row exists.
type orderUnit struct {
	tierID uuid.UUID
	price  int64
}

// handleBil24CreateOrderExtSession is the wired CREATE_ORDER_EXT. The stub in
// cmd_order.go routes here only when OrderDeps is complete, so a Handler built
// without the order surface keeps answering -5.
func (h *Handler) handleBil24CreateOrderExtSession(w http.ResponseWriter, r *http.Request, req bil24Request) {
	ctx := r.Context()

	// Spec §7.7: an order with no partner reference and an order with no lines
	// are both malformed requests, not business refusals.
	if strings.TrimSpace(req.OrderID) == "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest, "orderId is required",
		))
		return
	}
	if len(req.Lines) == 0 {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest, "lines must contain at least one line",
		))
		return
	}
	if h.requireToken && strings.TrimSpace(req.Token) == "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUnauthorized,
			"authentication required: token field is required for CREATE_ORDER_EXT",
		))
		return
	}

	channel, _ := h.resolveChannelByFID(ctx, req)
	locale := parseGatewaySettings(channel.Settings).DefaultLocale
	if h.requireToken && !h.validateGatewayToken(w, req, channel.Settings) {
		return
	}

	gw, ok := h.resolveGatewaySession(ctx, w, req, channel, locale)
	if !ok {
		return
	}
	if gw.ID == uuid.Nil {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInternalError, "order service unavailable",
		))
		return
	}

	cc := cartCtx{gw: gw, channel: channel, locale: locale, ttl: cartHoldTTL(channel), orgID: gw.OrgID}

	if strings.TrimSpace(req.ActionEventID) == "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest, "actionEventId is required",
		))
		return
	}
	sessionID, err := h.resolveActionEventID(ctx, req.ActionEventID)
	if err != nil {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			"actionEventId must be a valid session identifier",
		))
		return
	}
	cc.sessionID = sessionID

	if !h.orderScopeGuard(ctx, w, req, &cc) {
		return
	}
	sess, ok := h.orderSalesOpen(ctx, w, req, cc)
	if !ok {
		return
	}

	pricing, perr := h.cartSessionPricing(ctx, cc.sessionID)
	if perr != nil {
		h.writeCartTransient(w, req, cc)
		return
	}
	tiers, ok := h.orderLineTiers(ctx, w, req, cc, pricing)
	if !ok {
		return
	}

	res, ok := h.orderEnsureCart(ctx, w, req, cc, pricing, tiers)
	if !ok {
		return
	}
	if !h.orderReconcile(ctx, w, req, cc, res, tiers) {
		return
	}

	// The reconciliation may have grown, shrunk or replaced the hold; re-read
	// it so the expiry we publish and the units we price are the committed
	// ones, then push the whole cart's TTL the way every RESERVE does.
	h.cartRefreshAll(ctx, cc)
	res, err = h.cartDeps.Q.GetActiveGatewayCartReservation(ctx, cc.gw.ID, cc.sessionID)
	if err != nil {
		h.orderTransient(w, req, cc, "cart lookup after reconcile failed", err)
		return
	}

	units, currency, uerr := h.orderUnits(ctx, res, pricing)
	if uerr != nil {
		h.orderTransient(w, req, cc, "cart pricing failed", uerr)
		return
	}
	if len(units) == 0 {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.hold_expired",
				"your hold has expired, please reserve again", nil),
		))
		return
	}
	// An add-on category (migration 0197) is sold only with a main ticket.
	// The cart is built one RESERVE at a time, so the whole of it is judged
	// here; an invitation is the organizer's own decision and is not.
	if !req.Complimentary && !h.orderAddonsOK(ctx, w, req, cc, units) {
		return
	}

	// An invitation takes no promo code: it is discounted in full below.
	var (
		discount    int64
		promoCodeID *uuid.UUID
	)
	if !req.Complimentary {
		var ok bool
		discount, promoCodeID, ok = h.orderPromoDiscount(ctx, w, req, cc, units, currency)
		if !ok {
			return
		}
	}

	bd := hcheckout.ComputePricingLines(
		orderPricingLines(units), discount, currency,
		// PlatformFeeRate is in basis points, fee_percent is a percentage:
		// percent × 100 = bp (percentScale, not a money conversion).
		hcheckout.PricingRules{PlatformFeeRate: int64(cartFeePercent(cc.channel) * percentScale)},
	)
	// ComputePricingLines FLOORS the basis-point fee (`discounted * rate /
	// 10_000`), which is the platform-wide rule for the REST/widget checkout.
	// The Bil24 cart does not: spec 20 §5 prices a 5 % fee on 18.90 as 0.95,
	// and the RESERVATION / GET_CART projections the buyer has just looked at
	// already answered 0.95 through feeChargeMinor. Billing 19.84 for a cart
	// that displayed 19.85 is a support incident, and it also shifts
	// PAY_ORDER's ±1 minor-unit tolerance one unit off centre, so the spec's
	// own 19.86 would be recorded as an amount_mismatch. The gateway therefore
	// re-states the fee with the cart's rounding before anything is persisted.
	bd = applyGatewayCharge(bd, cartFeePercent(cc.channel))
	if req.Complimentary {
		bd = hcheckout.ComplimentaryBreakdown(bd)
	}

	h.orderPersist(ctx, w, req, cc, sess, res, units, bd, promoCodeID)
}

// ─────────────────────────────────────────────────────────────────────────────
// Steps 1–2 — scope and sales window
// ─────────────────────────────────────────────────────────────────────────────

// orderScopeGuard enforces spec §7.7 step 2: the addressed event session must
// belong to the organization that minted the gateway session. cc.orgID is
// upgraded to the session's org on success, which is what every later write is
// scoped by.
func (h *Handler) orderScopeGuard(ctx context.Context, w http.ResponseWriter, req bil24Request, cc *cartCtx) bool {
	if h.resDeps.CtxQ == nil {
		return true
	}
	orgCtx, err := h.resDeps.CtxQ.GetSessionOrgContext(ctx, cc.sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.writeCartNotFound(w, req, *cc)
			return false
		}
		h.orderTransient(w, req, *cc, "session org lookup failed", err)
		return false
	}
	if cc.orgID != uuid.Nil && orgCtx.OrgID != cc.orgID {
		h.logger.Warn("bil24_compat: CREATE_ORDER_EXT: cross-tenant session rejected",
			slog.String("session_id", cc.sessionID.String()),
			slog.String("session_org", orgCtx.OrgID.String()),
			slog.String("gateway_org", cc.orgID.String()),
		)
		h.writeCartNotFound(w, req, *cc)
		return false
	}
	cc.orgID = orgCtx.OrgID
	return true
}

// orderSalesOpen is the spec §7.7 "sales open" gate. A session that is not
// `scheduled` — draft, cancelled, completed — or whose end has already passed
// cannot take new orders, and the refusal is USER VISIBLE (101) because the
// plugin renders the description in the basket.
func (h *Handler) orderSalesOpen(ctx context.Context, w http.ResponseWriter, req bil24Request, cc cartCtx) (gen.SessionRow, bool) {
	eventID, err := h.orderDeps.SessionQ.GetSessionEventID(ctx, cc.sessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.writeCartNotFound(w, req, cc)
			return gen.SessionRow{}, false
		}
		h.orderTransient(w, req, cc, "session lookup failed", err)
		return gen.SessionRow{}, false
	}
	sess, err := h.orderDeps.SessionQ.GetSessionByID(ctx, cc.sessionID, eventID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.writeCartNotFound(w, req, cc)
			return gen.SessionRow{}, false
		}
		h.orderTransient(w, req, cc, "session lookup failed", err)
		return gen.SessionRow{}, false
	}

	if sess.Status != "scheduled" || !sess.EndAt.After(time.Now().UTC()) {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.sales_closed",
				"sales are closed for this event", nil),
		))
		return gen.SessionRow{}, false
	}
	return sess, true
}

// ─────────────────────────────────────────────────────────────────────────────
// Step 3 — the cart must equal `lines`
// ─────────────────────────────────────────────────────────────────────────────

// orderLineTiers resolves the request's `lines` into per-tier quantities.
//
// The one place this differs from the RESERVATION path (cartCategoryPayload) is
// the verdict for a category that belongs to a DIFFERENT action event: there it
// is -3 "not found", here spec §7.7 makes it the user-visible
// 101 bil24.line_wrong_session, because the site can only fix it by rebuilding
// its basket and the buyer needs to be told.
func (h *Handler) orderLineTiers(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	pricing cartPricing,
) ([]hcheckout.HoldTierQuantity, bool) {
	order := make([]uuid.UUID, 0, len(req.Lines))
	qty := make(map[uuid.UUID]int32, len(req.Lines))

	for i, l := range req.Lines {
		if strings.TrimSpace(l.CategoryPriceID) == "" {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("lines[%d].categoryPriceId is required", i),
			))
			return nil, false
		}
		tierID, err := h.resolveCategoryPriceID(ctx, l.CategoryPriceID)
		if err != nil {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("lines[%d].categoryPriceId must be a valid tier identifier", i),
			))
			return nil, false
		}
		if l.Quantity <= 0 {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("lines[%d].quantity must be >= 1", i),
			))
			return nil, false
		}
		if mode, known := pricing.mode[tierID]; known {
			if mode != "fixed" && mode != "free" {
				writeBil24JSON(w, http.StatusOK, bil24Error(
					req.Command, ResultCodeUserVisible,
					h.localizeDesc(req.Locale, cc.locale, "bil24.pricing_mode_unsupported",
						"pricing mode is not supported by this gateway", nil),
				))
				return nil, false
			}
		} else if len(pricing.mode) > 0 {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeUserVisible,
				h.localizeDesc(req.Locale, cc.locale, "bil24.line_wrong_session",
					"this ticket category belongs to another event", nil),
			))
			return nil, false
		}
		if _, exists := qty[tierID]; !exists {
			order = append(order, tierID)
		}
		qty[tierID] += int32(l.Quantity) //nolint:gosec // validated > 0 above
	}

	out := make([]hcheckout.HoldTierQuantity, 0, len(order))
	for _, id := range order {
		out = append(out, hcheckout.HoldTierQuantity{TierID: id, Quantity: qty[id]})
	}
	return out, true
}

// orderEnsureCart implements the site's `bil24_reserve_preflight`: a
// CREATE_ORDER_EXT that arrives without a prior RESERVE (the plugin skips it
// when WooCommerce restores a saved basket) must still find a hold, so the
// cart is created from `lines` on the spot.
func (h *Handler) orderEnsureCart(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	pricing cartPricing,
	tiers []hcheckout.HoldTierQuantity,
) (gen.ReservationRow, bool) {
	res, err := h.cartDeps.Q.GetActiveGatewayCartReservation(ctx, cc.gw.ID, cc.sessionID)
	switch {
	case err == nil:
		return res, true
	case errors.Is(err, pgx.ErrNoRows):
		if !h.cartCreateHold(ctx, w, req, cc, pricing, nil, nil, tiers) {
			return gen.ReservationRow{}, false
		}
		res, err = h.cartDeps.Q.GetActiveGatewayCartReservation(ctx, cc.gw.ID, cc.sessionID)
		if err != nil {
			h.orderTransient(w, req, cc, "cart lookup after preflight failed", err)
			return gen.ReservationRow{}, false
		}
		return res, true
	default:
		h.orderTransient(w, req, cc, "cart lookup failed", err)
		return gen.ReservationRow{}, false
	}
}

// orderReconcile makes the held GA quantities equal the requested ones.
//
// Seats are left alone on purpose (spec §7.7 step 3): on the seated path the
// site owns seat selection, so a seat the request did not mention is NOT
// evidence the buyer dropped it. A reservation with no GA lines is therefore
// skipped entirely.
func (h *Handler) orderReconcile(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	res gen.ReservationRow,
	tiers []hcheckout.HoldTierQuantity,
) bool {
	seats, err := h.cartDeps.Q.ListReservationSeats(ctx, res.ID)
	if err != nil {
		h.orderTransient(w, req, cc, "cart seat listing failed", err)
		return false
	}
	items, err := h.cartDeps.Q.ListReservationGAItems(ctx, res.ID)
	if err != nil {
		h.orderTransient(w, req, cc, "cart GA listing failed", err)
		return false
	}
	// A hold whose seats carry a tier stamp is a seated hold; its GA lines are
	// AB-48 price locks, not quantities to reconcile.
	if len(items) == 0 || orderIsSeated(seats) {
		return true
	}

	lines := make([]ordering.Line, 0, len(tiers))
	for _, t := range tiers {
		lines = append(lines, ordering.Line{TierID: t.TierID, Quantity: t.Quantity})
	}

	mutators := ordering.HoldMutators{
		Extend: func(ctx context.Context, reservationID uuid.UUID, tq []ordering.TierQuantity) error {
			_, err := h.cartDeps.Extend(ctx, hcheckout.HoldMutationInput{
				ReservationID: reservationID, GATiers: orderHoldTiers(tq), TTL: cc.ttl,
			})
			return err
		},
		Shrink: func(ctx context.Context, reservationID uuid.UUID, tq []ordering.TierQuantity) error {
			_, err := h.cartDeps.Shrink(ctx, hcheckout.HoldMutationInput{
				ReservationID: reservationID, GATiers: orderHoldTiers(tq),
			})
			return err
		},
	}
	if h.orderDeps.Pool != nil && h.orderDeps.Q != nil {
		// One transaction for the whole reconciliation: a swap of one main
		// category for another next to an add-on is judged on the final cart,
		// and a refusal (no places, add-on alone) leaves the hold untouched.
		mutators.Replace = func(ctx context.Context, reservationID uuid.UUID, drop, add []ordering.TierQuantity) error {
			_, err := hcheckout.ReplaceHoldLines(ctx, h.orderDeps.Pool, h.orderDeps.Q, hcheckout.ReplaceHoldInput{
				ReservationID: reservationID, Drop: orderHoldTiers(drop), Add: orderHoldTiers(add), TTL: cc.ttl,
			})
			return err
		}
	}
	_, rerr := ordering.ReconcileLines(ctx, h.orderDeps.Q, mutators, ordering.ReconcileInput{
		ReservationID: res.ID,
		Lines:         lines,
		Actor:         orderActor(req),
	})
	if rerr != nil {
		if errors.Is(rerr, hcheckout.ErrAddonWithoutMain) {
			// The lines would shrink an open order's hold to add-ons only.
			h.writeAddonRequiresMain(w, req, cc)
			return false
		}
		if errors.Is(rerr, ordering.ErrCapacityUnavailable) {
			// rerr itself, never errors.Unwrap(rerr): it wraps two errors, and
			// Unwrap of a two-%w error is nil.
			h.writeCartHoldError(w, req, cc, nil, cartPricing{}, rerr)
			return false
		}
		h.orderTransient(w, req, cc, "cart reconciliation failed", rerr)
		return false
	}
	return true
}

// orderIsSeated reports whether a cart's reservation_seats rows are
// coordinate-bearing seats rather than General Admission places.
//
// It decides on session_seats.kind. Before migration 0101 it read
// "tier_id != nil", which worked only because a GA place drawn from the
// fungible pool carried no category; now EVERY GA place carries its
// category's tier_id, so that test would call every GA cart seated and
// switch orderReconcile off for all of them (plan 08_architecture/23,
// step 4).
func orderIsSeated(seats []gen.SessionSeatRow) bool {
	for _, s := range seats {
		if s.Kind == seatKindSeat {
			return true
		}
	}
	return false
}

func orderHoldTiers(tq []ordering.TierQuantity) []hcheckout.HoldTierQuantity {
	out := make([]hcheckout.HoldTierQuantity, 0, len(tq))
	for _, t := range tq {
		out = append(out, hcheckout.HoldTierQuantity{TierID: t.TierID, Quantity: t.Quantity})
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// Pricing inputs
// ─────────────────────────────────────────────────────────────────────────────

// orderUnits expands the reconciled reservation of THIS event session into
// priced units. Deliberately not collectCart: the cart may span several action
// events, but one order is one session (spec §7.7), so pricing must see only
// this session's hold.
func (h *Handler) orderUnits(ctx context.Context, res gen.ReservationRow, pricing cartPricing) ([]orderUnit, string, error) {
	items, err := h.cartDeps.Q.ListReservationGAItems(ctx, res.ID)
	if err != nil {
		return nil, "", err
	}
	seats, err := h.cartDeps.Q.ListReservationSeats(ctx, res.ID)
	if err != nil {
		return nil, "", err
	}

	currency := pricing.currency
	for _, it := range items {
		if currency == "" {
			currency = it.Currency
		}
	}

	return expandOrderUnits(items, seats, pricing), currency, nil
}

// expandOrderUnits prices a hold one unit per ticket. A GA hold made through
// categoryList carries its quantities in the GA lines; a hold made through
// seatList (a real seat, or a GA place picked on a mixed plan) carries them in
// its reservation seats. A seatList hold of GA places only has no GA lines at
// all, so it must be priced from its seats too — reading the empty lines
// answered "hold expired" for every GA-only cart on a mixed plan.
func expandOrderUnits(items []gen.ReservationGAItemRow, seats []gen.SessionSeatRow, pricing cartPricing) []orderUnit {
	locked := make(map[uuid.UUID]int64, len(items))
	for _, it := range items {
		locked[it.TierID] = it.UnitPrice
	}

	if !orderIsSeated(seats) && len(items) > 0 {
		units := make([]orderUnit, 0, len(items))
		for _, it := range items {
			for n := int32(0); n < it.Quantity; n++ {
				units = append(units, orderUnit{tierID: it.TierID, price: it.UnitPrice})
			}
		}
		return units
	}

	units := make([]orderUnit, 0, len(seats))
	for _, s := range seats {
		if s.TierID == nil {
			continue
		}
		price, ok := locked[*s.TierID]
		if !ok {
			price = pricing.price[*s.TierID]
		}
		units = append(units, orderUnit{tierID: *s.TierID, price: price})
	}
	return units
}

// orderPricingLines groups the units by (tier, price) in first-seen order so
// ComputePricingLines produces a stable, per-tier breakdown.
func orderPricingLines(units []orderUnit) []hcheckout.PricingLineInput {
	type key struct {
		tier  uuid.UUID
		price int64
	}
	order := make([]key, 0, 4)
	qty := make(map[key]int32, 4)
	for _, u := range units {
		k := key{u.tierID, u.price}
		if _, seen := qty[k]; !seen {
			order = append(order, k)
		}
		qty[k]++
	}
	out := make([]hcheckout.PricingLineInput, 0, len(order))
	for _, k := range order {
		out = append(out, hcheckout.PricingLineInput{
			TierID: k.tier.String(), Quantity: qty[k], UnitPrice: k.price,
		})
	}
	return out
}

// orderPromoDiscount picks the FIRST applicable code for the order (spec §7.7
// step 6). A request that carries the documented `promoCodeList` key — even
// as an empty list — is the whole truth: only those codes are evaluated, and
// `[]` means "no discount", whatever ADD_PROMO_CODES attached to the gateway
// session earlier. The session's `promo_codes` array only ever grows (there
// is no REMOVE command in the protocol), so a buyer who applied a code in the
// picker and then took it off again would otherwise still be discounted; the
// WordPress plugin sends the picker's current code, or `[]`, as
// `promoCodeList` with every CREATE_ORDER_EXT since 2026-09-22. Without that
// key the legacy behaviour stands: the plugin's older `promoCodes` spelling
// (which it always sent as `[]`, see the `CREATE_ORDER_EXT/ga` fixture)
// unioned with the codes already attached to the gateway session — that is
// what every site on the older plugin relies on, so `promoCodes: []` must
// keep meaning "use the session". A code that does not apply is silently
// skipped rather than failing the order: ADD_PROMO_CODES is where a buyer
// learns a code is invalid, and refusing checkout over it would strand the
// sale.
func (h *Handler) orderPromoDiscount(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	units []orderUnit,
	currency string,
) (int64, *uuid.UUID, bool) {
	var codes []string
	if req.PromoCodeList != nil {
		codes = mergePromoCodes(req.PromoCodeList)
	} else {
		codes = mergePromoCodes(req.PromoCodes, cc.gw.PromoCodes)
	}
	if len(codes) == 0 || h.promoQ == nil {
		return 0, nil, true
	}

	snap := cartSnapshot{lines: make([]cartLine, 0, len(units)), currency: currency}
	for _, u := range units {
		snap.lines = append(snap.lines, cartLine{price: u.price, tierID: u.tierID, sessionID: cc.sessionID})
		snap.sum += u.price
	}

	now := time.Now().UTC()
	for _, code := range codes {
		v, err := h.evaluatePromoCode(ctx, promoCtx{cc: cc, snap: snap}, promoattempts.SurfaceGatewayCreateOrder, code, now)
		if err != nil {
			h.orderTransient(w, req, cc, "promo evaluation failed", err)
			return 0, nil, false
		}
		if v.errCode != "" || v.discount <= 0 {
			continue
		}
		id := v.row.ID
		return v.discount, &id, true
	}
	return 0, nil, true
}

// ─────────────────────────────────────────────────────────────────────────────
// Steps 4–8 — the transactional write
// ─────────────────────────────────────────────────────────────────────────────

// orderPersist runs the whole write half of the command in one transaction:
// buyer, checkout session, and the order aggregate that either reuses the
// customer's open order or replaces an expired one.
func (h *Handler) orderPersist(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	sess gen.SessionRow,
	res gen.ReservationRow,
	units []orderUnit,
	bd hcheckout.PricingBreakdown,
	promoCodeID *uuid.UUID,
) {
	// Spec 43 section 4.4: the attribution's sales link is looked up on the
	// pool BEFORE the order transaction; inside it only the resolved values
	// are written.
	ga := h.orderAttribution(ctx, req, cc)
	runOrderPricedHook(res.ID)

	tx, err := h.orderDeps.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		h.orderTransient(w, req, cc, "begin order tx failed", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	txq := gen.New(tx)

	// The cart was priced before this transaction; a RESERVE / UN_RESERVE
	// may have changed it since. Lock the hold FIRST (lock order: the
	// reservation row before anything else) and judge what it holds now.
	if !h.orderHoldUnchangedTx(ctx, w, req, cc, txq, res.ID, units) {
		return
	}

	// Payment window (owner decision 2026-09-13): every CREATE_ORDER_EXT — a
	// fresh order or a same-cart update-in-place — restarts the buyer's
	// fixed window to pay from THIS instant. The reservation's expires_at is
	// moved to the SAME instant, in this SAME transaction, via a primitive
	// that touches only the reservations row (no inventory, no seat lock
	// order to observe); ordering.CreateOrderFromCheckout /
	// UpdateOrderFromCheckout then copy orders.expires_at straight from the
	// reservation they re-read a moment later, so the two are always exactly
	// equal.
	settings := parseGatewaySettings(cc.channel.Settings)
	now := time.Now().UTC()
	paymentDeadline := now.Add(settings.PaymentWindow())
	holdExpiresAt := paymentDeadline.Add(settings.PaymentGrace())
	if _, err := hcheckout.SetHoldExpiryTx(ctx, txq, res.ID, holdExpiresAt); err != nil {
		h.orderInternal(w, req, "set hold expiry failed", err)
		return
	}

	// Step 4. Verified flags are never touched here: Resolve only attaches
	// identities, and the gateway has not proven ownership of either channel.
	cres, err := customers.Resolve(ctx, customers.NewStoreFromQueries(txq), customers.ResolveInput{
		Email:     strings.TrimSpace(req.Email),
		Phone:     strings.TrimSpace(req.Phone),
		Name:      strings.TrimSpace(req.FullName),
		ChannelID: cc.channel.ID,
		Source:    customers.SourceLive,
	})
	if err != nil {
		h.orderInternal(w, req, "customer resolution failed", err)
		return
	}
	customerID := cres.Customer.ID

	// Step 6.
	token, err := mintOrderCheckoutToken()
	if err != nil {
		h.orderInternal(w, req, "checkout token minting failed", err)
		return
	}
	cs, err := txq.InsertCheckoutSessionWithToken(ctx, cc.orgID, cc.channel.ID, res.ID, nil, token, nil, ga.json())
	if err != nil {
		h.orderInternal(w, req, "insert checkout session failed", err)
		return
	}
	// The code's max_uses and max_uses_per_customer are taken here, under a
	// lock per code held until this transaction commits the order (P0-1
	// defect D-02): orderPromoDiscount counts recorded redemptions only, and
	// PAY_ORDER records them. A code used up meanwhile refuses the order and
	// writes nothing; the cart keeps its hold, so the site can send it again
	// without the code.
	if promoCodeID != nil {
		refusal, err := hcheckout.ReservePromoUseTx(ctx, txq, hcheckout.PromoUse{
			PromoCodeID: *promoCodeID, OrgID: cc.orgID,
			SessionID: &cc.sessionID, ReservationID: &res.ID,
			CustomerID: &customerID, BuyerEmail: strings.TrimSpace(req.Email),
		})
		if err != nil {
			h.orderTransient(w, req, cc, "reserve promo code use failed", err)
			return
		}
		if refusal != "" {
			h.writePromoRefusal(w, req, cc, refusal)
			return
		}
	}
	cs, err = txq.ConfirmCheckoutSession(ctx, cs.ID,
		bd.Subtotal, bd.Discount, bd.PlatformFee, bd.ProviderFee, bd.Tax, bd.Total,
		bd.Currency, promoCodeID,
	)
	if err != nil {
		h.orderInternal(w, req, "confirm checkout session failed", err)
		return
	}

	source, chargeBP := ordering.SourceBil24Gateway, ordering.ChargePercentBP(cc.channel.FeePercent)
	if req.Complimentary {
		source, chargeBP = ordering.SourceComplimentary, 0
	}
	in := ordering.CreateInput{
		CheckoutSessionID: cs.ID,
		EventID:           sess.EventID,
		CustomerID:        &customerID,
		Source:            source,
		Actor:             orderActor(req),
		ExternalRef:       &req.OrderID,
		ChargePercentBP:   chargeBP,
		BuyerName:         optionalString(req.FullName),
		BuyerEmail:        optionalString(req.Email),
		BuyerPhone:        optionalString(req.Phone),
		TierUnitPrices:    orderTierPrices(units),
		ClientReported:    orderClientReported(req),
		SalesLinkID:       ga.linkID,
		Attribution:       ga.json(),
	}

	order, expiredCheckoutID, err := h.orderWriteAggregate(ctx, txq, in, customerID, cc, res, ga)
	if err != nil {
		if errors.Is(err, errOpenOrderExists) {
			// Money-safety fix: the transaction rolls back on this return
			// (checkout session insert included), so nothing this request
			// touched is written — the customer's OTHER, still-live order
			// is left exactly as it was.
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeUserVisible,
				h.localizeDesc(req.Locale, cc.locale, "bil24.open_order_exists",
					"you already have an unpaid order for this event, complete or cancel it first", nil),
			))
			return
		}
		if errors.Is(err, errOrderKindChanged) {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				h.localizeDesc(req.Locale, cc.locale, "bil24.order_kind_changed",
					"an order cannot switch between a paid order and an invitation, reserve again", nil),
			))
			return
		}
		h.orderInternal(w, req, "order write failed", err)
		return
	}
	// Spec 43 decision 3 (Р-QL19): the checkout session carries the
	// attribution the order holds. On a same-cart re-send the order keeps or
	// merges an earlier touch, so the new session is brought in line with
	// the order's final object, in this same transaction.
	if order.CheckoutSessionID == cs.ID && !bytes.Equal(cs.Attribution, order.Attribution) {
		if err := txq.SetCheckoutSessionAttribution(ctx, cs.ID, order.Attribution); err != nil {
			h.orderInternal(w, req, "set checkout session attribution failed", err)
			return
		}
	}
	if err := shop.CloseLinkedShopOrderTx(ctx, txq, expiredCheckoutID, shop.StatusExpired); err != nil {
		h.orderInternal(w, req, "close linked shop order failed", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		h.orderInternal(w, req, "commit order tx failed", err)
		return
	}

	expiration := res.ExpiresAt
	if order.ExpiresAt != nil {
		expiration = *order.ExpiresAt
	}
	writeBil24JSON(w, http.StatusOK, bil24OK(req.Command, map[string]any{
		// Spec 18 §4: the site-visible orderId is orders.system_id (int ≥ 1e9),
		// NOT the platform UUID. The order.paid webhook and GET_TICKETS_BY_ORDER
		// speak the same system_id, so the site stores one value that matches
		// every later notification (found live 2026-09-13: the UUID form never
		// matched the webhook's numeric id and the WordPress shop lost the sale).
		"orderId":         order.SystemID,
		"externalOrderId": req.OrderID,
		// Spec 20 §3: orders.* are minor units, the wire is major.
		"sum":      money.Major(order.Subtotal),
		"discount": money.Major(order.Discount),
		"charge":   money.Major(order.Charge),
		"totalSum": money.Major(order.Total),
		"currency": order.Currency,
		// expiration is the pre-existing spec §7.7 field (the hold's own
		// expires_at). paymentDeadline/paymentTimeout are new additions for
		// the payment-window contract (owner decision 2026-09-13): the spec
		// itself has no timeout field on CREATE_ORDER_EXT, only this
		// RFC3339 `expiration`, so these are gateway-specific extensions the
		// site opts into reading. paymentDeadline is deliberately the
		// window-only instant (NOT expiration, which also carries the
		// grace) — it is the moment the SITE must stop accepting payment;
		// the grace exists purely to absorb the site's own delivery
		// latency to PAY_ORDER after that.
		"expiration":      expiration.UTC().Format(time.RFC3339),
		"paymentDeadline": paymentDeadline.Unix(),
		"paymentTimeout":  settings.PaymentWindowSeconds,
	}))
}

// errOpenOrderExists is returned by orderWriteAggregate when the customer's
// existing pending_payment order for this session still has a LIVE
// reservation behind it that is DIFFERENT from the one this CREATE_ORDER_EXT
// is about — e.g. two gateway buyers who happen to share an email each
// reserving their own seat for the same session. Money-safety defect found
// under load (2026-09-13): the code used to expire that still-valid order
// unconditionally, on the unchecked assumption that a second open order can
// only mean "the first one expired and the buyer re-reserved". It silently
// stole buyer A's hold out from under them the moment buyer B's
// CREATE_ORDER_EXT landed, and A's subsequent PAY_ORDER then failed even
// though WooCommerce had already (or was about to) charge them. The caller
// answers bil24 resultCode 101 bil24.open_order_exists and writes nothing —
// the whole transaction, including the checkout session this request just
// inserted, rolls back.
var errOpenOrderExists = errors.New("hbil24: customer already has a live open order for this session")

// errOrderKindChanged is returned by orderWriteAggregate when a same-cart
// CREATE_ORDER_EXT re-send flips the complimentary flag. An order never
// changes its source (ordering.UpdateOrderFromCheckout keeps it), so letting
// the update through would leave a paid order priced at 0 or an invitation
// carrying a price. The caller answers -2 and writes nothing.
var errOrderKindChanged = errors.New("hbil24: order cannot switch between paid and complimentary")

// orderWriteAggregate is spec §7.7 step 5, the one-open-order rule. The
// customer may hold at most one pending_payment order per event session
// (orders_one_pending_per_customer_session_uq), so a repeat CREATE_ORDER_EXT
// either rewrites that order — same orderId, refreshed numbers, which is what
// the site depends on to avoid duplicate WooCommerce orders — or, when the
// hold behind it is REALLY gone, expires it and mints a fresh one. "Really
// gone" is checked against the reservation itself, not inferred from the mere
// existence of a second order: see orderOldHoldIsLive.
func (h *Handler) orderWriteAggregate(
	ctx context.Context,
	txq *gen.Queries,
	in ordering.CreateInput,
	customerID uuid.UUID,
	cc cartCtx,
	res gen.ReservationRow,
	ga gatewayAttribution,
) (gen.OrderRow, uuid.UUID, error) {
	var expiredCheckoutID uuid.UUID
	existing, ferr := ordering.FindOpenOrder(ctx, txq, customerID, cc.sessionID)
	switch {
	case ferr == nil && existing.ReservationID == res.ID:
		// The SAME gateway cart re-sending CREATE_ORDER_EXT (bounced off
		// WooCommerce payment, edited the basket, came back) — always
		// update in place, unaffected by the live-hold check below.
		if (existing.Source == ordering.SourceComplimentary) != (in.Source == ordering.SourceComplimentary) {
			return gen.OrderRow{}, uuid.Nil, errOrderKindChanged
		}
		// A different attribution is not a kind change: the newer touch
		// wins and the order's earlier one is kept as "first" (spec 43
		// section 4.4); a re-send without one keeps what the order has.
		in.SalesLinkID, in.Attribution = ga.forUpdate(existing)
		out, err := ordering.UpdateOrderFromCheckout(ctx, txq, ordering.UpdateInput{
			OrderID: existing.ID, OrgID: existing.OrgID, Repriced: true, CreateInput: in,
		})
		return out.Order, uuid.Nil, err
	case ferr == nil:
		live, err := orderOldHoldIsLive(ctx, txq, existing.ReservationID)
		if err != nil {
			return gen.OrderRow{}, uuid.Nil, err
		}
		if live {
			// Somebody else's (or this same buyer's, under a different
			// gateway session) reservation is still genuinely held. Refuse
			// rather than steal it — see errOpenOrderExists.
			return gen.OrderRow{}, uuid.Nil, errOpenOrderExists
		}
		// The open order's hold is really gone (not draft/active, or its
		// TTL already passed): it expired and the buyer re-reserved, or a
		// stale attempt is being superseded. Retire it so the partial
		// unique index lets the replacement in.
		if _, err := ordering.Expire(ctx, txq, ordering.ExpireInput{
			OrderID: existing.ID, OrgID: existing.OrgID, Actor: in.Actor,
		}); err != nil {
			return gen.OrderRow{}, uuid.Nil, err
		}
		expiredCheckoutID = existing.CheckoutSessionID
	case errors.Is(ferr, ordering.ErrNoOpenOrder):
	default:
		return gen.OrderRow{}, uuid.Nil, ferr
	}

	out, err := ordering.CreateOrderFromCheckout(ctx, txq, in)
	return out.Order, expiredCheckoutID, err
}

// orderOldHoldIsLive reports whether an EXISTING open order's reservation
// still genuinely holds inventory. It mirrors payEnsureHold's own notion of
// "live" (cmd_order_pay.go, spec §7.9): state draft/active AND not past its
// TTL. A hold in that state but whose TTL has simply not been swept yet by
// reservationexpiry is treated the SAME as one already flipped to
// cancelled/expired — what matters is whether the seats are still reserved
// for that buyer, not the row's own bookkeeping lag.
//
// A reservation row that no longer exists (should not happen — reservations
// are never hard-deleted — but defensive nonetheless) is treated as "not
// live": there is nothing left to protect.
func orderOldHoldIsLive(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) (bool, error) {
	res, err := q.GetReservationByID(ctx, reservationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return (res.State == "draft" || res.State == "active") && res.ExpiresAt.After(time.Now().UTC()), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Small helpers
// ─────────────────────────────────────────────────────────────────────────────

// orderClientReported is spec §7.7 step 8. The site's own arithmetic is
// EVIDENCE, recorded verbatim in order_events.created so a later dispute can be
// settled, and never an input: every number on the order comes from
// ComputePricingLines over platform-held prices.
func orderClientReported(req bil24Request) any {
	out := map[string]any{}
	if req.Total != nil {
		out["total"] = *req.Total
	}
	if req.ChargePercent != nil {
		out["charge_percent"] = *req.ChargePercent
	}
	if req.ExpectedPrice != nil {
		out["expected_price"] = *req.ExpectedPrice
	}
	if req.Currency != "" {
		out["currency"] = req.Currency
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// orderTierPrices feeds CreateInput.TierUnitPrices so a seated order prices its
// seats the same way this handler priced them.
func orderTierPrices(units []orderUnit) map[uuid.UUID]int64 {
	out := make(map[uuid.UUID]int64, 4)
	for _, u := range units {
		out[u.tierID] = u.price
	}
	return out
}

// orderActor is the order_events actor label for gateway-initiated writes.
// Note it is NOT usable as audit_events.actor_id, which is a uuid column.
func orderActor(req bil24Request) string {
	return "gateway:" + req.FID
}

func optionalString(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// mintOrderCheckoutToken generates the 64-char hex checkout_token the
// checkout_sessions unique index requires.
func mintOrderCheckoutToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// orderTransient reports a retryable infrastructure failure (-1) after logging
// the cause; orderInternal is the non-retryable -99 counterpart used once the
// command has started writing.
func (h *Handler) orderTransient(w http.ResponseWriter, req bil24Request, cc cartCtx, msg string, err error) {
	h.logger.Error("bil24_compat: CREATE_ORDER_EXT: "+msg,
		slog.String("gateway_session_id", cc.gw.ID.String()),
		slog.String("session_id", cc.sessionID.String()),
		slog.String("error", err.Error()),
	)
	h.writeCartTransient(w, req, cc)
}

// writePromoRefusal answers a code that has no use left for this order
// (hcheckout.ReservePromoUseTx) with 101 and the rule it would break:
// bil24.promo_exhausted for max_uses, bil24.promo_per_customer_limit for
// max_uses_per_customer.
func (h *Handler) writePromoRefusal(w http.ResponseWriter, req bil24Request, cc cartCtx, refusal string) {
	k, ok := promoErrorKeys[refusal]
	if !ok {
		k = promoErrorKeys[hcheckout.PromoErrExhausted]
	}
	writeBil24JSON(w, http.StatusOK, bil24Error(req.Command, ResultCodeUserVisible,
		h.localizeDesc(req.Locale, cc.locale, k.key, k.english, nil)))
}

func (h *Handler) orderInternal(w http.ResponseWriter, req bil24Request, msg string, err error) {
	h.logger.Error("bil24_compat: CREATE_ORDER_EXT: "+msg,
		slog.String("fid", req.FID),
		slog.String("error", err.Error()),
	)
	writeBil24JSON(w, http.StatusOK, bil24Error(
		req.Command, ResultCodeInternalError, "failed to create order",
	))
}

// orderAddonsOK refuses (101 bil24.addon_requires_main) a cart of add-on
// tickets only and reports whether CREATE_ORDER_EXT may go on.
func (h *Handler) orderAddonsOK(ctx context.Context, w http.ResponseWriter, req bil24Request, cc cartCtx, units []orderUnit) bool {
	if h.tierQueries == nil {
		return true
	}
	ids := make([]uuid.UUID, 0, len(units))
	for _, u := range units {
		ids = append(ids, u.tierID)
	}
	err := hcheckout.CheckAddonCompanions(ctx, h.tierQueries, ids)
	if err == nil {
		return true
	}
	if !errors.Is(err, hcheckout.ErrAddonWithoutMain) {
		h.orderTransient(w, req, cc, "add-on check failed", err)
		return false
	}
	h.writeAddonRequiresMain(w, req, cc)
	return false
}

// writeAddonRequiresMain answers 101 bil24.addon_requires_main.
func (h *Handler) writeAddonRequiresMain(w http.ResponseWriter, req bil24Request, cc cartCtx) {
	writeBil24JSON(w, http.StatusOK, bil24Error(
		req.Command, ResultCodeUserVisible,
		h.localizeDesc(req.Locale, cc.locale, "bil24.addon_requires_main",
			"This ticket can only be bought together with a main ticket for the same session.", nil),
	))
}
