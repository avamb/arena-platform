// cmd_cart_view.go — the read side of the spec §7.4 session cart (feature
// #484): request-payload translation, tier pricing lookups, the whole-cart
// response projection and the localized error envelopes. The mutating
// dispatcher lives in cmd_cart_session.go; the two files are split so neither
// exceeds the 700-line per-file rule of feature #476.
//
// Every one of the four RESERVATION shapes answers with the SAME projection:
//
//	{ "resultCode": 0, "description": "OK", "command": "RESERVATION",
//	  "cartTimeout": <int seconds>, "currency": "CZK",
//	  "sum": …, "discount": …, "charge": …, "totalSum": …,
//	  "seatList": [ {seatId, actionEventId, categoryPriceId,
//	                 tariffPlanId, price, discount}, … ] }
//
// The seatList covers the whole cart across every action event, and a general
// admission unit appears as its own row carrying the system_seat_id of the
// AB-51 materialised seat, because the WordPress plugin counts tickets by
// counting rows.
package hbil24

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/priceresolve"
)

// ─────────────────────────────────────────────────────────────────────────────
// Pricing snapshot
// ─────────────────────────────────────────────────────────────────────────────

// cartPricing is the per-event-session tier snapshot the cart needs: the AB-48
// effective unit price, the display name (for the sold-out message), the
// pricing mode (pwyw is refused by the gateway) and the session currency.
type cartPricing struct {
	price map[uuid.UUID]int64
	name  map[uuid.UUID]string
	mode  map[uuid.UUID]string
	// avail is how many places each category still has free, so the
	// sold-out envelope can name the real remainder instead of a hard 0
	// (plan 08_architecture/23 step 5). Absent when the seat surface is
	// unwired, which reads as 0.
	avail    map[uuid.UUID]int
	currency string
}

// newCartPricing returns an empty, non-nil snapshot.
func newCartPricing() cartPricing {
	return cartPricing{
		price: map[uuid.UUID]int64{},
		name:  map[uuid.UUID]string{},
		mode:  map[uuid.UUID]string{},
		avail: map[uuid.UUID]int{},
	}
}

// cartSessionPricing loads the tier snapshot of one event session and resolves
// scheduled prices through the ONE AB-48 resolver. A missing tier surface (unit
// tests that omit it) yields an empty snapshot rather than an error; a failing
// price-window lookup degrades to base prices, matching GET_SEAT_LIST.
func (h *Handler) cartSessionPricing(ctx context.Context, sessionID uuid.UUID) (cartPricing, error) {
	p := newCartPricing()
	if h.resDeps.TierQ == nil || sessionID == uuid.Nil {
		return p, nil
	}
	tiers, err := h.resDeps.TierQ.ListTicketTiersBySession(ctx, sessionID)
	if err != nil {
		h.logger.Error("bil24_compat: RESERVATION: tier snapshot failed",
			slog.String("session_id", sessionID.String()),
			slog.String("error", err.Error()),
		)
		return p, err
	}
	eff, effErr := priceresolve.ForTiers(ctx, h.resDeps.TierQ, tiers, time.Now().UTC())
	if effErr != nil {
		h.logger.Warn("bil24_compat: RESERVATION: price window lookup failed; using base prices",
			slog.String("error", effErr.Error()))
		eff = nil
	}
	for _, t := range tiers {
		amount := t.PriceAmount
		if e, ok := eff[t.ID]; ok {
			amount = e.Amount
		}
		if t.PricingMode == "free" {
			amount = 0
		}
		p.price[t.ID] = amount
		p.name[t.ID] = t.Name
		p.mode[t.ID] = t.PricingMode
		if p.currency == "" {
			p.currency = t.Currency
		}
	}
	p.loadAvailability(ctx, h, sessionID)
	return p, nil
}

// loadAvailability counts each category's free places off the session_seats
// snapshot — the same count GET_SEAT_LIST reports. Best-effort: an unwired
// or failing seat surface leaves the map empty and the sold-out envelope
// falls back to 0, which is what it always said before.
func (p *cartPricing) loadAvailability(ctx context.Context, h *Handler, sessionID uuid.UUID) {
	if h.seatQ == nil || sessionID == uuid.Nil {
		return
	}
	units, err := h.seatQ.ListSessionSeatsAdmin(ctx, sessionID)
	if err != nil {
		h.logger.Warn("bil24_compat: cart: seat snapshot failed; reporting availability 0",
			slog.String("session_id", sessionID.String()),
			slog.String("error", err.Error()),
		)
		return
	}
	for _, u := range units {
		if u.TierID == nil || u.Status != "available" {
			continue
		}
		p.avail[*u.TierID]++
	}
}

// cartCurrency reports the currency the cart is already denominated in, or ""
// when the cart is empty. Spec §7.4 allows exactly one currency per cart; the
// caller compares this against the currency of the session being added.
func (h *Handler) cartCurrency(ctx context.Context, cc cartCtx) string {
	rows, err := h.cartDeps.Q.ListActiveGatewayCartReservations(ctx, cc.gw.ID)
	if err != nil {
		return ""
	}
	for _, res := range rows {
		if items, iErr := h.cartDeps.Q.ListReservationGAItems(ctx, res.ID); iErr == nil {
			for _, it := range items {
				if it.Currency != "" {
					return it.Currency
				}
			}
		}
		if p, pErr := h.cartSessionPricing(ctx, res.SessionID); pErr == nil && p.currency != "" {
			return p.currency
		}
	}
	return ""
}

// ─────────────────────────────────────────────────────────────────────────────
// Request payload translation
// ─────────────────────────────────────────────────────────────────────────────

// cartPayload turns the request's seatList / categoryList into the two shapes
// the hold-mutation primitives consume: canonical seat_keys (plus the resolved
// rows, so a later seat conflict can be described as sector/row/number) and
// per-tier quantities. Returns ok=false after writing a Bil24 error envelope.
func (h *Handler) cartPayload(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	pricing cartPricing,
) ([]string, map[string]gen.SessionSeatRow, []hcheckout.HoldTierQuantity, bool) {
	if len(req.SeatList) > 0 {
		keys, byKey, ok := h.cartSeatPayload(ctx, w, req, cc)
		return keys, byKey, nil, ok
	}
	tiers, ok := h.cartCategoryPayload(ctx, w, req, cc, pricing)
	return nil, nil, tiers, ok
}

// cartSeatPayload resolves the seatList wire identifiers (spec §4:
// system_seat_id as an int64 literal) into seat_keys within the target session.
func (h *Handler) cartSeatPayload(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
) ([]string, map[string]gen.SessionSeatRow, bool) {
	seen := make(map[string]struct{}, len(req.SeatList))
	keys := make([]string, 0, len(req.SeatList))
	byKey := make(map[string]gen.SessionSeatRow, len(req.SeatList))

	for _, raw := range req.SeatList {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				"seatList entries must be non-empty seat identifiers",
			))
			return nil, nil, false
		}
		if _, dup := seen[raw]; dup {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("seatList contains duplicate seat %q", raw),
			))
			return nil, nil, false
		}
		seen[raw] = struct{}{}

		seat, err := h.resolveSeatToRow(ctx, raw, cc.sessionID)
		if err != nil {
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				h.writeCartNotFound(w, req, cc)
			case errors.Is(err, ErrSeatIDInvalid):
				writeBil24JSON(w, http.StatusOK, bil24Error(
					req.Command, ResultCodeInvalidRequest,
					fmt.Sprintf("seatList entry %q is not a valid seat identifier", raw),
				))
			default:
				h.logger.Error("bil24_compat: RESERVATION: seat lookup failed",
					slog.String("seat_raw", raw),
					slog.String("error", err.Error()),
				)
				h.writeCartTransient(w, req, cc)
			}
			return nil, nil, false
		}
		keys = append(keys, seat.SeatKey)
		byKey[seat.SeatKey] = seat
	}
	return keys, byKey, true
}

// cartCategoryPayload validates and aggregates the categoryList into per-tier
// quantities. Unknown tiers are -3, non-positive quantities -2, and a pwyw tier
// is refused with the user-visible 101 the spec mandates (the legacy wire has
// no chosen-price field).
func (h *Handler) cartCategoryPayload(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	pricing cartPricing,
) ([]hcheckout.HoldTierQuantity, bool) {
	order := make([]uuid.UUID, 0, len(req.CategoryList))
	qty := make(map[uuid.UUID]int32, len(req.CategoryList))

	for i, c := range req.CategoryList {
		if strings.TrimSpace(c.CategoryPriceID) == "" {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("categoryList[%d].categoryPriceId is required", i),
			))
			return nil, false
		}
		tierID, err := h.resolveCategoryPriceID(ctx, c.CategoryPriceID)
		if err != nil {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("categoryList[%d].categoryPriceId must be a valid tier identifier", i),
			))
			return nil, false
		}
		if c.Quantity <= 0 {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("categoryList[%d].quantity must be >= 1", i),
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
			// The tier snapshot was loaded and does not carry this tier: the
			// categoryPriceId does not belong to the addressed action event.
			h.writeCartNotFound(w, req, cc)
			return nil, false
		}
		if _, exists := qty[tierID]; !exists {
			order = append(order, tierID)
		}
		qty[tierID] += int32(c.Quantity) //nolint:gosec // validated > 0 above
	}

	tiers := make([]hcheckout.HoldTierQuantity, 0, len(order))
	for _, id := range order {
		tiers = append(tiers, hcheckout.HoldTierQuantity{TierID: id, Quantity: qty[id]})
	}
	return tiers, true
}

// ─────────────────────────────────────────────────────────────────────────────
// Whole-cart response projection
// ─────────────────────────────────────────────────────────────────────────────

// cartLine is one held unit of the cart — one assigned seat, or one AB-51
// materialised general-admission unit — already priced and already carrying
// the spec §4 wire identifiers of its action event and category price.
type cartLine struct {
	seatID          int64
	actionEventID   any
	categoryPriceID any
	price           int64
	// tierID is the PLATFORM ticket tier this unit belongs to. It never
	// reaches the wire; the §7.6 promo evaluation needs it to build the
	// hcheckout.TierLine set that decides whether a tier-restricted code
	// applies to this cart (feature #491).
	tierID uuid.UUID
	// sessionID is the PLATFORM event session of this unit — the scope a
	// session-bound promo code is checked against (migration 0108).
	sessionID uuid.UUID
}

// cartSnapshot is the whole cart of one gateway session, read once and shared
// by the two projections that exist for it: the flat spec §7.4 RESERVATION
// seatList and the spec §7.5 GET_CART grouping by action event.
type cartSnapshot struct {
	lines    []cartLine
	events   []any // action event wire ids, in first-seen order
	sum      int64 // net sum of every line, before discount and charge
	currency string
	nearest  time.Time // earliest reservation expiry; zero when the cart is empty
}

// timeout is the spec §7.4 / §7.5 cartTimeout: whole seconds until the nearest
// reservation expiry, and 0 for an empty cart.
func (s cartSnapshot) timeout() int64 {
	if s.nearest.IsZero() || len(s.lines) == 0 {
		return 0
	}
	return cartTimeoutSeconds(s.nearest)
}

// collectCart reads every open reservation the gateway session owns and prices
// it into a cartSnapshot. GA lines keep the AB-48 unit price locked at hold
// time; assigned seats fall back to the current effective tier price. An error
// return means the caller must answer with a transient envelope — every
// underlying failure is already logged here.
func (h *Handler) collectCart(ctx context.Context, cc cartCtx) (cartSnapshot, error) {
	snap := cartSnapshot{lines: make([]cartLine, 0, 8), events: make([]any, 0, 2)}

	rows, err := h.cartDeps.Q.ListActiveGatewayCartReservations(ctx, cc.gw.ID)
	if err != nil {
		h.logger.Error("bil24_compat: cart listing failed",
			slog.String("gateway_session_id", cc.gw.ID.String()),
			slog.String("error", err.Error()),
		)
		return snap, err
	}

	pricingBy := map[uuid.UUID]cartPricing{}
	seenEvent := map[any]struct{}{}

	for _, res := range rows {
		pricing, cached := pricingBy[res.SessionID]
		if !cached {
			p, pErr := h.cartSessionPricing(ctx, res.SessionID)
			if pErr != nil {
				return snap, pErr
			}
			pricing = p
			pricingBy[res.SessionID] = p
		}
		if snap.currency == "" {
			snap.currency = pricing.currency
		}

		// AB-48 locked snapshot: GA lines carry the unit price that was in
		// force when the hold was taken, and the tier order that lets a GA
		// seat row without a tier stamp be attributed to its tier.
		items, iErr := h.cartDeps.Q.ListReservationGAItems(ctx, res.ID)
		if iErr != nil {
			h.logger.Error("bil24_compat: cart GA line listing failed",
				slog.String("reservation_id", res.ID.String()),
				slog.String("error", iErr.Error()),
			)
			return snap, iErr
		}
		locked := make(map[uuid.UUID]int64, len(items))
		queue := make([]uuid.UUID, 0, 8)
		for _, it := range items {
			locked[it.TierID] = it.UnitPrice
			if snap.currency == "" {
				snap.currency = it.Currency
			}
			for n := int32(0); n < it.Quantity; n++ {
				queue = append(queue, it.TierID)
			}
		}

		seats, sErr := h.cartDeps.Q.ListReservationSeats(ctx, res.ID)
		if sErr != nil {
			h.logger.Error("bil24_compat: cart seat listing failed",
				slog.String("reservation_id", res.ID.String()),
				slog.String("error", sErr.Error()),
			)
			return snap, sErr
		}

		actionEventID := h.compatActionEventID(ctx, res.SessionID)
		for _, s := range seats {
			var tierID uuid.UUID
			switch {
			case s.TierID != nil:
				tierID = *s.TierID
			case len(queue) > 0:
				tierID = queue[0]
				queue = queue[1:]
			}

			price := int64(0)
			if p, ok := locked[tierID]; ok {
				price = p
			} else if p, ok := pricing.price[tierID]; ok {
				price = p
			}
			snap.sum += price

			var categoryPriceID any
			if tierID != uuid.Nil {
				categoryPriceID = h.compatCategoryPriceID(ctx, tierID)
			}
			if _, seen := seenEvent[actionEventID]; !seen {
				seenEvent[actionEventID] = struct{}{}
				snap.events = append(snap.events, actionEventID)
			}
			snap.lines = append(snap.lines, cartLine{
				seatID:          s.SystemSeatID,
				actionEventID:   actionEventID,
				categoryPriceID: categoryPriceID,
				price:           price,
				tierID:          tierID,
				sessionID:       res.SessionID,
			})
		}

		if snap.nearest.IsZero() || res.ExpiresAt.Before(snap.nearest) {
			snap.nearest = res.ExpiresAt
		}
	}

	return snap, nil
}

// writeCartResponse emits the spec §7.4 success envelope describing the WHOLE
// cart: one seatList row per held ticket across every action event, the money
// fields, and cartTimeout — whole seconds until the nearest reservation expiry,
// 0 when the cart is empty.
func (h *Handler) writeCartResponse(ctx context.Context, w http.ResponseWriter, req bil24Request, cc cartCtx) {
	snap, err := h.collectCart(ctx, cc)
	if err != nil {
		h.writeCartTransient(w, req, cc)
		return
	}

	seatList := make([]map[string]any, 0, len(snap.lines))
	for _, l := range snap.lines {
		seatList = append(seatList, map[string]any{
			"seatId":          l.seatID,
			"actionEventId":   l.actionEventID,
			"categoryPriceId": l.categoryPriceID,
			"tariffPlanId":    nil,
			// Spec 20 §3: major units on the wire, minor units in the DB.
			"price":    money.Major(l.price),
			"discount": 0,
		})
	}
	sum := snap.sum
	currency := snap.currency
	cartTimeout := snap.timeout()

	// Spec §7.4: charge is the channel service fee applied to the net sum;
	// totalSum = sum - discount + charge. The whole computation runs in minor
	// units (spec 20 §2.2) and is converted to the wire's major units once.
	var discount int64
	charge := feeChargeMinor(sum-discount, cartFeePercent(cc.channel))
	totalSum := sum - discount + charge

	extra := map[string]any{
		"cartTimeout": cartTimeout,
		"currency":    currency,
		"sum":         money.Major(sum),
		"discount":    money.Major(discount),
		"charge":      money.Major(charge),
		"totalSum":    money.Major(totalSum),
		"seatList":    seatList,
	}
	writeBil24JSON(w, http.StatusOK, bil24OK(req.Command, extra))
}

// cartFeePercent parses sales_channels.fee_percent (numeric(5,2), scanned as a
// string). An unparsable or absent value means "no service charge".
func cartFeePercent(channel gen.SalesChannelRow) float64 {
	pct, err := strconv.ParseFloat(strings.TrimSpace(channel.FeePercent), 64)
	if err != nil || pct <= 0 {
		return 0
	}
	return pct
}

// percentScale is the "per cent" in per cent: a percentage divided by it is
// the plain fraction. It is NOT a money conversion — spec 20 §2.3 routes every
// minor/major money conversion through bil24compat/money, and the static
// guardrail in tests/staticanalysis forbids the bare literal here so the two
// can never be confused.
const percentScale = 100.0

// feeChargeMinor applies the channel service fee to a NET amount, both in
// minor units (spec 20 §2.2: the arithmetic is integral, the conversion to the
// wire's major units happens once at encoding time). The result rounds half
// away from zero, so a 5 % fee on 18.90 is 0.95 rather than a float 0.945 that
// would make totalSum disagree with sum − discount + charge.
func feeChargeMinor(netMinor int64, feePercent float64) int64 {
	if feePercent <= 0 {
		return 0
	}
	return money.RoundMinor(float64(netMinor) * feePercent / percentScale)
}

// applyGatewayCharge re-states a platform pricing breakdown's service charge
// with the Bil24 cart's rounding, so CREATE_ORDER_EXT persists (and answers)
// the exact figure RESERVATION / GET_CART has already shown the buyer. Only
// the platform fee moves; the accounting identity the schema CHECK enforces
// (total = subtotal − discount + charge) is restored explicitly afterwards.
//
// It deliberately does NOT change hcheckout.ComputePricingLines: the floor
// rule there is the platform-wide contract for the REST and widget checkout
// (documented on CheckoutPricing.platform_fee in openapi.yaml), while this is
// a gateway-local convention that spec 20 §5 pins by example.
func applyGatewayCharge(bd hcheckout.PricingBreakdown, feePercent float64) hcheckout.PricingBreakdown {
	bd.PlatformFee = feeChargeMinor(bd.Subtotal-bd.Discount, feePercent)
	bd.Total = bd.Subtotal - bd.Discount + bd.PlatformFee + bd.ProviderFee + bd.Tax
	return bd
}

// ─────────────────────────────────────────────────────────────────────────────
// Error envelopes
// ─────────────────────────────────────────────────────────────────────────────

// writeCartHoldError translates the typed hcheckout hold errors into the
// localized Bil24 envelopes spec §7.4 prescribes. Unlike the pre-#484
// writeHoldError, seat conflicts and sold-out categories are *user visible*
// (101) with a human-readable, translated description, because the WordPress
// plugin renders the description verbatim in the basket.
func (h *Handler) writeCartHoldError(
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	seatByKey map[string]gen.SessionSeatRow,
	pricing cartPricing,
	err error,
) {
	var (
		conflicts  *hcheckout.SeatConflictsError
		capErr     *hcheckout.CapacityError
		notMutable *hcheckout.NotMutableError
	)
	switch {
	case errors.As(err, &conflicts):
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.seat_taken",
				"Seat is already taken", cartSeatParams(conflicts, seatByKey)),
		))
	case errors.As(err, &capErr):
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.category_sold_out",
				"Category is sold out", cartSoldOutParams(pricing, capErr.TierID)),
		))
	case errors.Is(err, hcheckout.ErrSessionSoldExternally):
		// A partner box office sells this session (migration 0221): 101,
		// the same answer as for closed sales.
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.sales_closed",
				"sales are closed for this event", nil),
		))
	case errors.Is(err, hcheckout.ErrSessionSalesSoon),
		errors.Is(err, hcheckout.ErrSessionSoldOut):
		// The organizer's sales state of the session (migration 0183).
		writeBil24JSON(w, http.StatusOK, salesStateRefusal(req.Command,
			h.localizeDesc(req.Locale, cc.locale, salesStateDescKey(err), salesStateDescFallback(err), nil), err))
	case errors.Is(err, hcheckout.ErrSessionCancelled),
		errors.Is(err, hcheckout.ErrSessionNotScheduled):
		// The session itself is cancelled: its categories still exist, so
		// the gate refuses on the session's status. Same answer
		// CREATE_ORDER_EXT gives: 101 sales_closed.
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.sales_closed",
				"sales are closed for this event", nil),
		))
	case errors.Is(err, hcheckout.ErrCategoryClosed),
		errors.Is(err, hcheckout.ErrCategoryNotOnSale):
		// Decision 4: the wire has no "closed" flag, so a closed category
		// and one outside its sale window read to the site exactly like a
		// sold-out one. The remainder reported alongside is deliberately 0
		// — the places may exist, but none of them is on sale.
		gateTier := hcheckout.CategoryGateTierID(err)
		params := map[string]any{"name": "", "available": 0}
		if gateTier != uuid.Nil {
			params["name"] = pricing.name[gateTier]
		}
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.category_sold_out",
				"Category is sold out", params),
		))
	case errors.Is(err, hcheckout.ErrAddonWithoutMain):
		// A removal that would leave an order's hold with add-ons only.
		h.writeAddonRequiresMain(w, req, cc)
	case errors.Is(err, hcheckout.ErrCategoryNotFound):
		h.writeCartNotFound(w, req, cc)
	case errors.Is(err, hcheckout.ErrHoldPricingModeUnsupported):
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.pricing_mode_unsupported",
				"pricing mode is not supported by this gateway", nil),
		))
	case errors.As(err, &notMutable):
		// The hold expired or was swept between two commands: the site must
		// re-reserve, which is exactly what bil24.hold_expired tells the buyer.
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.localizeDesc(req.Locale, cc.locale, "bil24.hold_expired",
				"your hold has expired, please reserve again", nil),
		))
	case errors.Is(err, hcheckout.ErrHoldNotFound),
		errors.Is(err, hcheckout.ErrHoldSessionNotFound):
		h.writeCartNotFound(w, req, cc)
	case errors.Is(err, hcheckout.ErrHoldInvalidInput):
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest, "invalid reservation payload",
		))
	case errors.Is(err, hcheckout.ErrHoldSeatsNotSupported):
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			"seatList is not supported on general_admission sessions; use categoryList",
		))
	case errors.Is(err, hcheckout.ErrHoldQuantityNotSupported):
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			"categoryList is not supported on assigned_seats sessions; use seatList",
		))
	default:
		h.logger.Error("bil24_compat: RESERVATION: cart mutation failed",
			slog.String("gateway_session_id", cc.gw.ID.String()),
			slog.String("error", err.Error()),
		)
		// A Postgres error reaching here (a 40P01 deadlock / 40001
		// serialization failure that survived hcheckout's bounded retry, a
		// dropped connection, a statement timeout, …) is an infrastructure
		// failure the WordPress plugin should retry, not a programming bug —
		// answer -1 (transient) rather than -99 so the plugin's retry logic
		// kicks in instead of surfacing a hard error to the buyer. Every
		// other untyped error here is a genuinely unexpected failure and
		// keeps -99. Only retryable SQLSTATE classes count (see
		// isRetryablePgError): a constraint or data error repeats on every
		// retry, so answering -1 there would make the plugin loop.
		if isRetryablePgError(err) {
			h.writeCartTransient(w, req, cc)
			return
		}
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInternalError, "failed to update reservation",
		))
	}
}

// cartSeatParams describes the FIRST conflicting seat as the sector / row /
// number triple the bil24.seat_taken message interpolates. The resolved row of
// the request is preferred; a conflict on a seat the request never named (the
// mutation primitives may report cart-side seats) falls back to splitting the
// canonical seat_key, whose shape is "<sector>-<row>-<number>".
func cartSeatParams(conflicts *hcheckout.SeatConflictsError, seatByKey map[string]gen.SessionSeatRow) map[string]any {
	params := map[string]any{"sector": "", "row": "", "number": ""}
	for _, c := range conflicts.Conflicts {
		key := c["seat_key"]
		if key == "" {
			continue
		}
		if seat, ok := seatByKey[key]; ok {
			params["sector"] = seat.SectorName
			params["row"] = seat.RowName
			params["number"] = seat.SeatNumber
			return params
		}
		if parts := strings.Split(key, "-"); len(parts) >= 3 {
			params["sector"] = strings.Join(parts[:len(parts)-2], "-")
			params["row"] = parts[len(parts)-2]
			params["number"] = parts[len(parts)-1]
			return params
		}
		params["sector"] = key
		return params
	}
	return params
}

// writeCartNotFound is the spec §7.4 "session / seat / category is not in this
// channel's scope" answer: resultCode -3 with a localized description.
func (h *Handler) writeCartNotFound(w http.ResponseWriter, req bil24Request, cc cartCtx) {
	writeBil24JSON(w, http.StatusOK, bil24Error(
		req.Command, ResultCodeNotFound,
		h.localizeDesc(req.Locale, cc.locale, "bil24.not_found",
			"resource not found in this channel", nil),
	))
}

// writeCartTransient reports a retryable infrastructure failure. Distinct from
// -99 so the plugin retries instead of surfacing a hard error to the buyer.
func (h *Handler) writeCartTransient(w http.ResponseWriter, req bil24Request, cc cartCtx) {
	_ = cc
	writeBil24JSON(w, http.StatusOK, bil24Error(
		req.Command, ResultCodeTransient, "temporary failure, please retry",
	))
}

// isRetryablePgError reports whether err carries a Postgres error that a
// retry can plausibly clear: class 40 (transaction rollback: deadlock,
// serialization failure), 08 (connection exception), 53 (insufficient
// resources) and 57 (operator intervention, e.g. statement timeout or admin
// shutdown). Integrity, data and syntax errors are permanent and excluded.
func isRetryablePgError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) < 2 {
		return false
	}
	switch pgErr.Code[:2] {
	case "40", "08", "53", "57":
		return true
	default:
		return false
	}
}

// cartSoldOutParams builds the bil24.category_sold_out message parameters
// for a category that ran out: its display name and the number of places it
// actually has left. Until plan 08_architecture/23 step 5 the remainder was
// a hard 0, which contradicted GET_SEAT_LIST whenever the buyer had simply
// asked for more than was left.
func cartSoldOutParams(pricing cartPricing, tierID *uuid.UUID) map[string]any {
	params := map[string]any{"name": "", "available": 0}
	if tierID == nil {
		return params
	}
	params["name"] = pricing.name[*tierID]
	params["available"] = pricing.avail[*tierID]
	return params
}
