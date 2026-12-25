// cmd_promo.go — the spec §7.6 promo-code commands (feature #491, W1-B1a).
//
// Two commands live here plus the discount evaluation GET_CART reuses:
//
//   - ADD_PROMO_CODES accepts the UNION of the documented `promoCodeList`
//     and the `promoCodes` spelling the WordPress plugin actually emits,
//     deduplicates it case-insensitively, caps it at MaxPromoCodesPerRequest
//     and classifies every entry into new / exist / error. The accepted codes
//     are appended to gateway_sessions.promo_codes; resultCode stays 0 even
//     when some codes were refused (the per-code lists carry that signal),
//     and `description` names the FIRST refusal in the caller's locale.
//   - CHECK_KDP validates the SINGULAR `promoCode` without storing anything
//     and answers 0 (usable) or 101 (user-visible business refusal).
//
// Matching is case-insensitive on promo_codes.code within the CART's org —
// buyers type the code by hand in the checkout form, and a gateway session is
// scoped to exactly one org.
//
// Validation delegates to hcheckout.ValidatePromoForLines over the cart's
// TierLines so a tier-restricted code is refused for a cart that holds none of
// its tiers. An EMPTY cart cannot go through that path: with no lines a
// restricted code would report promo.tier_not_applicable and an unrestricted
// one would trip min_order_amount, neither of which is a statement about the
// code itself. Empty carts therefore get the status / valid_from / valid_until
// checks only, which is exactly what "is this code usable at all" means before
// the buyer has picked seats.
//
// Only ONE of the stored codes is ever applied to money — see
// tests/compat/bil24/BEHAVIOR_DIFFERENCES.md; checkout_sessions.promo_code_id
// is singular, so GET_CART applies the first stored code that yields a
// non-zero discount and ignores the rest.
package hbil24

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/promoattempts"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// MaxPromoCodesPerRequest is the spec §7.6 cap on how many codes a single
// ADD_PROMO_CODES call may carry. Extra entries past the cap are dropped
// silently rather than failing the whole request, because the legacy plugin
// resends its full accumulated list on every keystroke.
const MaxPromoCodesPerRequest = 10

// PromoQuerier is the promo-code persistence surface the §7.6 commands need:
// a case-insensitive code lookup scoped to the cart's org, and the idempotent
// append of accepted codes onto the gateway session.
type PromoQuerier interface {
	GetPromoCodeByCodeCI(ctx context.Context, orgID uuid.UUID, code string) (gen.PromoCodeRow, error)
	AppendGatewaySessionPromoCode(ctx context.Context, id uuid.UUID, promoCodes []string) error
	// The usage counters behind max_uses / max_uses_per_customer
	// (hcheckout.CheckPromoLimits): a buyer learns that a code is used up
	// when they type it, not after the site has taken their money.
	hcheckout.PromoLimitQuerier
}

// WithPromoCodes wires the spec §7.6 promo surface used by ADD_PROMO_CODES,
// CHECK_KDP and the GET_CART discount. Callers that omit this setter keep the
// pre-#491 behaviour: both commands answer resultCode=-99 and GET_CART reports
// no discount. Returns the receiver for chaining.
func (h *Handler) WithPromoCodes(q PromoQuerier) *Handler {
	h.promoQ = q
	return h
}

// promoErrorKeys maps the hcheckout validation error codes onto the bil24.*
// message ids of spec §6. The WordPress checkout renders `description`
// verbatim next to the promo input, so each refusal names its own reason
// instead of collapsing into a generic "invalid code".
var promoErrorKeys = map[string]struct {
	key     string
	english string
}{
	"promo.not_active":           {"bil24.promo_invalid", "promo code is not valid"},
	"promo.not_yet_valid":        {"bil24.promo_not_yet_valid", "promo code is not valid yet"},
	"promo.expired":              {"bil24.promo_expired", "promo code has expired"},
	"promo.tier_not_applicable":  {"bil24.promo_not_applicable", "promo code does not apply to the tickets in your cart"},
	"promo.invalid_order_amount": {"bil24.promo_min_order", "the order total is below the minimum for this promo code"},
	// Migration 0108: session scope, currency and both usage caps.
	"promo.session_not_applicable":     {"bil24.promo_wrong_session", "promo code is not valid for this event"},
	"promo.currency_mismatch":          {"bil24.promo_currency_mismatch", "promo code is in a different currency"},
	hcheckout.PromoErrExhausted:        {"bil24.promo_exhausted", "promo code has already been used up"},
	hcheckout.PromoErrPerCustomerLimit: {"bil24.promo_per_customer_limit", "you have already used this promo code"},
}

// promoNotFoundKey is the refusal used when no promo_codes row matches the
// typed code in the cart's org — the single most common case in production.
const (
	promoNotFoundKey     = "bil24.promo_not_found"
	promoNotFoundEnglish = "promo code was not found"
)

// ─────────────────────────────────────────────────────────────────────────────
// Shared preamble
// ─────────────────────────────────────────────────────────────────────────────

// promoCtx bundles what both §7.6 commands resolve before touching a code.
type promoCtx struct {
	cc   cartCtx
	snap cartSnapshot
}

// resolvePromoContext runs the credential / gateway-session / cart preamble
// shared by ADD_PROMO_CODES and CHECK_KDP. It mirrors handleBil24GetCart
// exactly — the three commands address the same cart and must reject the same
// requests the same way. A false second return means the envelope was already
// written.
func (h *Handler) resolvePromoContext(w http.ResponseWriter, r *http.Request, req bil24Request) (promoCtx, bool) {
	ctx := r.Context()

	// Without the cart surface or the promo surface there is nothing to
	// validate a code against; -99 keeps degraded compositions honest instead
	// of accepting codes that will never be applied.
	if !h.cartDeps.wired() || h.promoQ == nil {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInternalError, "promo service unavailable",
		))
		return promoCtx{}, false
	}

	channel, authed := h.authenticateCommand(ctx, w, req)
	if !authed {
		if h.requireToken {
			// authenticateCommand already wrote the -4 envelope.
			return promoCtx{}, false
		}
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUnauthorized,
			"unknown fid or channel disabled",
		))
		return promoCtx{}, false
	}

	locale := parseGatewaySettings(channel.Settings).DefaultLocale

	gw, ok := h.resolveGatewaySession(ctx, w, req, channel, locale)
	if !ok {
		return promoCtx{}, false
	}
	if gw.ID == uuid.Nil {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInternalError, "promo service unavailable",
		))
		return promoCtx{}, false
	}

	cc := cartCtx{
		gw:      gw,
		channel: channel,
		locale:  locale,
		ttl:     cartHoldTTL(channel),
		orgID:   gw.OrgID,
	}

	snap, err := h.collectCart(ctx, cc)
	if err != nil {
		h.writeCartTransient(w, req, cc)
		return promoCtx{}, false
	}
	return promoCtx{cc: cc, snap: snap}, true
}

// ─────────────────────────────────────────────────────────────────────────────
// Code normalization
// ─────────────────────────────────────────────────────────────────────────────

// mergePromoCodes builds the spec §7.6 union of the two request spellings:
// trimmed, empties dropped, deduplicated case-insensitively with the FIRST
// spelling winning (that is the spelling echoed back in the response lists),
// truncated to MaxPromoCodesPerRequest.
func mergePromoCodes(lists ...[]string) []string {
	out := make([]string, 0, MaxPromoCodesPerRequest)
	seen := make(map[string]struct{}, MaxPromoCodesPerRequest)
	for _, list := range lists {
		for _, raw := range list {
			code := strings.TrimSpace(raw)
			if code == "" {
				continue
			}
			k := strings.ToLower(code)
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, code)
			if len(out) == MaxPromoCodesPerRequest {
				return out
			}
		}
	}
	return out
}

// containsFold reports whether list holds code, compared case-insensitively.
func containsFold(list []string, code string) bool {
	for _, c := range list {
		if strings.EqualFold(strings.TrimSpace(c), code) {
			return true
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────────────────────
// Evaluation
// ─────────────────────────────────────────────────────────────────────────────

// promoVerdict is the outcome of evaluating one code against one cart.
type promoVerdict struct {
	row      gen.PromoCodeRow
	discount int64
	// errCode is "" when the code is usable; otherwise it is either an
	// hcheckout "promo.*" code or promoNotFound.
	errCode string
}

// promoNotFound is the sentinel errCode for "no such code in this org". It is
// deliberately not an hcheckout code: hcheckout never looks codes up.
const promoNotFound = "promo.not_found"

// evaluatePromoCode resolves the code in the cart's org and validates it
// against the cart. See the file header for why an empty cart takes the
// status/window-only path.
func (h *Handler) evaluatePromoCodeRaw(ctx context.Context, pc promoCtx, code string, now time.Time) (promoVerdict, error) {
	row, err := h.promoQ.GetPromoCodeByCodeCI(ctx, pc.cc.orgID, code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return promoVerdict{errCode: promoNotFound}, nil
		}
		h.logger.Error("bil24_compat: promo code lookup failed",
			slog.String("org_id", pc.cc.orgID.String()),
			slog.String("error", err.Error()),
		)
		return promoVerdict{}, err
	}

	v := promoVerdict{row: row}
	if len(pc.snap.lines) == 0 {
		v.errCode = promoWindowError(row, now)
	} else {
		v.discount, v.errCode = hcheckout.ValidatePromoForLines(row, promoTierLines(pc.snap), now)
	}
	if v.errCode != "" {
		return v, nil
	}

	// The usage caps, judged for the buyer this gateway session belongs to.
	// Checked last: an expired code is "expired", not "used up".
	customerID := pc.cc.gw.CustomerID
	limitErr, err := hcheckout.CheckPromoLimits(ctx, h.promoQ, row, &customerID, "")
	if err != nil {
		h.logger.Error("bil24_compat: promo usage count failed",
			slog.String("promo_code_id", row.ID.String()),
			slog.String("error", err.Error()),
		)
		return promoVerdict{}, err
	}
	if limitErr != "" {
		v.discount, v.errCode = 0, limitErr
	}
	return v, nil
}

// promoWindowError applies only the code-intrinsic checks — status and the
// validity window — in the same order and with the same error codes
// hcheckout.ValidatePromoForLines uses, so an empty-cart refusal and a
// full-cart refusal are worded identically.
func promoWindowError(pc gen.PromoCodeRow, now time.Time) string {
	if pc.Status != "active" {
		return "promo.not_active"
	}
	if pc.ValidFrom != nil && now.Before(*pc.ValidFrom) {
		return "promo.not_yet_valid"
	}
	if pc.ValidUntil != nil && now.After(*pc.ValidUntil) {
		return "promo.expired"
	}
	return ""
}

// promoTierLines projects the cart snapshot onto the promo input. One
// TierLine per held unit: the per-line price is already the unit total; the
// unit's session and the cart currency are what a session-scoped or
// currency-bound code is checked against.
func promoTierLines(snap cartSnapshot) []hcheckout.TierLine {
	lines := make([]hcheckout.TierLine, 0, len(snap.lines))
	for _, l := range snap.lines {
		tid, sid := "", ""
		if l.tierID != uuid.Nil {
			tid = l.tierID.String()
		}
		if l.sessionID != uuid.Nil {
			sid = l.sessionID.String()
		}
		lines = append(lines, hcheckout.TierLine{TierID: tid, Amount: l.price, SessionID: sid, Currency: snap.currency})
	}
	return lines
}

// promoRefusalDescription localizes a verdict's error code for the wire.
func (h *Handler) promoRefusalDescription(req bil24Request, cc cartCtx, errCode string) string {
	if errCode == promoNotFound {
		return h.localizeDesc(req.Locale, cc.locale, promoNotFoundKey, promoNotFoundEnglish, nil)
	}
	if m, ok := promoErrorKeys[errCode]; ok {
		return h.localizeDesc(req.Locale, cc.locale, m.key, m.english, nil)
	}
	return h.localizeDesc(req.Locale, cc.locale, "bil24.promo_invalid", "promo code is not valid", nil)
}

// promoWrongSessionHintKey words the refusal of a code that exists but is
// bound to other events: it names where the code does work.
const promoWrongSessionHintKey = "bil24.promo_wrong_session_hint"

// promoScopeLister is the optional read the "works on: ..." hint needs;
// *gen.Queries has it, the narrow test fakes do not.
type promoScopeLister interface {
	ListPromoScopeSessions(ctx context.Context, orgID uuid.UUID, sessionIDs []string) ([]gen.PromoScopeSessionRow, error)
}

// promoRefusalForVerdict is promoRefusalDescription for a verdict that still
// carries its code row: a session mismatch says which events the code is for
// (only published events with sales still open, see hcheckout.PromoScopeHint).
func (h *Handler) promoRefusalForVerdict(ctx context.Context, req bil24Request, cc cartCtx, v promoVerdict) string {
	if v.errCode == "promo.session_not_applicable" {
		if q, ok := h.promoQ.(promoScopeLister); ok {
			if hint := hcheckout.PromoScopeHint(ctx, q, v.row, time.Now().UTC()); hint != "" {
				return h.localizeDesc(req.Locale, cc.locale, promoWrongSessionHintKey,
					"promo code is not valid for this event. The code works on: "+hint,
					map[string]any{"events": hint})
			}
		}
	}
	return h.promoRefusalDescription(req, cc, v.errCode)
}

// ─────────────────────────────────────────────────────────────────────────────
// ADD_PROMO_CODES
// ─────────────────────────────────────────────────────────────────────────────

// handleBil24AddPromoCodes serves spec §7.6. Per-code classification never
// fails the envelope: resultCode is 0 whenever the request itself was
// well-formed, and the caller reads newPromoCodeList / existPromoCodeList /
// errorPromoCodeList to learn what happened to each entry.
func (h *Handler) handleBil24AddPromoCodes(w http.ResponseWriter, r *http.Request, req bil24Request) {
	pc, ok := h.resolvePromoContext(w, r, req)
	if !ok {
		return
	}
	ctx := r.Context()

	codes := mergePromoCodes(req.PromoCodeList, req.PromoCodes)
	if len(codes) == 0 {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			h.localizeDesc(req.Locale, pc.cc.locale, "bil24.invalid_request",
				"promoCodeList must contain at least one code", nil),
		))
		return
	}

	now := time.Now().UTC()
	newList := make([]string, 0, len(codes))
	existList := make([]string, 0, len(codes))
	errList := make([]string, 0, len(codes))
	accepted := make([]string, 0, len(codes))
	var firstVerdict promoVerdict

	for _, code := range codes {
		// Already on the session: "exist", without re-validating. The plugin
		// resends the whole accumulated list on every checkout render, so this
		// is the hot path and must stay a no-op.
		if containsFold(pc.cc.gw.PromoCodes, code) {
			existList = append(existList, code)
			continue
		}

		v, err := h.evaluatePromoCode(ctx, pc, promoattempts.SurfaceGatewayAddPromoCodes, code, now)
		if err != nil {
			h.writeCartTransient(w, req, pc.cc)
			return
		}
		if v.errCode != "" {
			errList = append(errList, code)
			if firstVerdict.errCode == "" {
				firstVerdict = v
			}
			continue
		}
		newList = append(newList, code)
		// Persist the CANONICAL spelling from the database so later lookups
		// (GET_CART, PAY_ORDER) never depend on how the buyer typed it.
		accepted = append(accepted, v.row.Code)
	}

	if len(accepted) > 0 {
		if err := h.promoQ.AppendGatewaySessionPromoCode(ctx, pc.cc.gw.ID, accepted); err != nil {
			h.logger.Error("bil24_compat: promo code persistence failed",
				slog.String("gateway_session_id", pc.cc.gw.ID.String()),
				slog.String("error", err.Error()),
			)
			h.writeCartTransient(w, req, pc.cc)
			return
		}
	}

	resp := bil24OK(req.Command, map[string]any{
		"newPromoCodeList":   newList,
		"existPromoCodeList": existList,
		"errorPromoCodeList": errList,
	})
	if firstVerdict.errCode != "" {
		resp.Description = h.promoRefusalForVerdict(ctx, req, pc.cc, firstVerdict)
	} else {
		resp.Description = h.localizeDesc(req.Locale, pc.cc.locale, "bil24.ok", "OK", nil)
	}
	writeBil24JSON(w, http.StatusOK, resp)
}

// ─────────────────────────────────────────────────────────────────────────────
// CHECK_KDP
// ─────────────────────────────────────────────────────────────────────────────

// handleBil24CheckKDP serves the spec §7.6 single-code probe: it answers 0
// when the code would be accepted for this cart and 101 (user-visible business
// error) with a localized reason when it would not. Nothing is persisted, so
// the plugin can call it on every keystroke.
func (h *Handler) handleBil24CheckKDP(w http.ResponseWriter, r *http.Request, req bil24Request) {
	pc, ok := h.resolvePromoContext(w, r, req)
	if !ok {
		return
	}
	ctx := r.Context()

	code := strings.TrimSpace(req.PromoCode)
	if code == "" {
		// Tolerate the plural spellings so a plugin build that reuses the
		// ADD_PROMO_CODES body for the probe still gets an answer.
		if merged := mergePromoCodes(req.PromoCodeList, req.PromoCodes); len(merged) > 0 {
			code = merged[0]
		}
	}
	if code == "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest,
			h.localizeDesc(req.Locale, pc.cc.locale, "bil24.invalid_request",
				"promoCode is required", nil),
		))
		return
	}

	// Arena extension: with `actionEventId` + `lines` the probe prices a
	// cart that does NOT exist yet, so the site's ticket picker can show
	// the discounted total the moment the buyer applies the code.
	if len(req.Lines) > 0 {
		h.checkKDPQuote(ctx, w, req, pc, code)
		return
	}

	v, err := h.evaluatePromoCode(ctx, pc, promoattempts.SurfaceGatewayCheckKDP, code, time.Now().UTC())
	if err != nil {
		h.writeCartTransient(w, req, pc.cc)
		return
	}
	if v.errCode != "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeUserVisible,
			h.promoRefusalForVerdict(ctx, req, pc.cc, v),
		))
		return
	}

	resp := bil24OK(req.Command, nil)
	resp.Description = h.localizeDesc(req.Locale, pc.cc.locale, "bil24.ok", "OK", nil)
	writeBil24JSON(w, http.StatusOK, resp)
}

// ─────────────────────────────────────────────────────────────────────────────
// CHECK_KDP quote — the picker's "what would this cart cost with the code"
// ─────────────────────────────────────────────────────────────────────────────

// checkKDPQuote answers CHECK_KDP for a hypothetical cart: `actionEventId`
// names the session, `lines` the (categoryPriceId, quantity) pairs, exactly
// as CREATE_ORDER_EXT spells them. Nothing is held and nothing is stored.
//
// The money is produced by the same evaluation the real cart will go
// through — the session's AB-48 tier prices, ValidatePromoForLines, the
// GET_CART proration and the channel's rounded fee — so the figure the buyer
// sees in the picker is the figure PAY_ORDER will expect. An unusable code
// still answers resultCode 0 with the undiscounted money and a
// `promoError` description, so the picker can show the price AND the reason.
func (h *Handler) checkKDPQuote(ctx context.Context, w http.ResponseWriter, req bil24Request, pc promoCtx, code string) {
	if strings.TrimSpace(req.ActionEventID) == "" {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest, "actionEventId is required with lines",
		))
		return
	}
	sessionID, err := h.resolveActionEventID(ctx, req.ActionEventID)
	if err != nil {
		writeBil24JSON(w, http.StatusOK, bil24Error(
			req.Command, ResultCodeInvalidRequest, "actionEventId must be a valid action event identifier",
		))
		return
	}
	if h.resDeps.CtxQ != nil {
		octx, err := h.resDeps.CtxQ.GetSessionOrgContext(ctx, sessionID)
		if err != nil || (pc.cc.orgID != uuid.Nil && octx.OrgID != pc.cc.orgID) {
			h.writeCartNotFound(w, req, pc.cc)
			return
		}
	}
	pricing, err := h.cartSessionPricing(ctx, sessionID)
	if err != nil {
		h.writeCartTransient(w, req, pc.cc)
		return
	}

	// One cartLine per unit, as collectCart would build them for real holds.
	type quoteLine struct {
		raw   string
		tier  uuid.UUID
		qty   int
		price int64
	}
	quote := make([]quoteLine, 0, len(req.Lines))
	snap := cartSnapshot{lines: make([]cartLine, 0, len(req.Lines)), currency: pricing.currency}
	for i, l := range req.Lines {
		tierID, err := h.resolveCategoryPriceID(ctx, l.CategoryPriceID)
		if err != nil || l.Quantity <= 0 {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeInvalidRequest,
				fmt.Sprintf("lines[%d] must name a category price and a quantity >= 1", i),
			))
			return
		}
		price, known := pricing.price[tierID]
		if !known && len(pricing.price) > 0 {
			writeBil24JSON(w, http.StatusOK, bil24Error(
				req.Command, ResultCodeUserVisible,
				h.localizeDesc(req.Locale, pc.cc.locale, "bil24.line_wrong_session",
					"this ticket category belongs to another event", nil),
			))
			return
		}
		quote = append(quote, quoteLine{raw: l.CategoryPriceID, tier: tierID, qty: l.Quantity, price: price})
		for n := 0; n < l.Quantity; n++ {
			snap.lines = append(snap.lines, cartLine{price: price, tierID: tierID, sessionID: sessionID})
			snap.sum += price
		}
	}

	v, err := h.evaluatePromoCode(ctx, promoCtx{cc: pc.cc, snap: snap}, promoattempts.SurfaceGatewayCheckKDP, code, time.Now().UTC())
	if err != nil {
		h.writeCartTransient(w, req, pc.cc)
		return
	}
	disc := cartDiscount{perLine: make([]int64, len(snap.lines))}
	if v.errCode == "" && v.discount > 0 {
		disc = discountFor(snap, v)
	}

	// Fold the per-unit proration back onto the request's lines.
	lines := make([]map[string]any, 0, len(quote))
	unit := 0
	for _, q := range quote {
		var lineDiscount int64
		for n := 0; n < q.qty; n++ {
			lineDiscount += disc.perLine[unit]
			unit++
		}
		lines = append(lines, map[string]any{
			"categoryPriceId": q.raw,
			"quantity":        q.qty,
			"price":           money.Major(q.price),
			"discount":        money.Major(lineDiscount),
			"sum":             money.Major(q.price*int64(q.qty) - lineDiscount),
		})
	}

	feePercent := cartFeePercent(pc.cc.channel)
	charge := feeChargeMinor(snap.sum-disc.total, feePercent)
	resp := bil24OK(req.Command, map[string]any{
		"promoCode":      code,
		"promoApplied":   v.errCode == "" && disc.total > 0,
		"currency":       snap.currency,
		"sum":            money.Major(snap.sum),
		"discountAmount": money.Major(disc.total),
		"chargePercent":  int64(feePercent),
		"chargeAmount":   money.Major(charge),
		"totalSum":       money.Major(snap.sum - disc.total + charge),
		"lines":          lines,
	})
	if v.errCode != "" {
		resp.Description = h.promoRefusalForVerdict(ctx, req, pc.cc, v)
	} else {
		resp.Description = h.localizeDesc(req.Locale, pc.cc.locale, "bil24.ok", "OK", nil)
	}
	writeBil24JSON(w, http.StatusOK, resp)
}

// ─────────────────────────────────────────────────────────────────────────────
// GET_CART discount
// ─────────────────────────────────────────────────────────────────────────────

// cartDiscount is the per-cart result of applying the session's promo codes.
type cartDiscount struct {
	total   int64
	perLine []int64 // parallel to cartSnapshot.lines
}

// sessionCartDiscount applies the gateway session's stored promo codes to the
// snapshot. The codes are tried in stored order and the FIRST one that yields
// a non-zero discount wins — checkout_sessions.promo_code_id is singular, so
// only one code can survive into the order (BEHAVIOR_DIFFERENCES.md).
//
// The total is spread by discountFor over the rows the code applies to; the
// per-row discounts always sum back to the total the money block reports.
func (h *Handler) sessionCartDiscount(ctx context.Context, pc promoCtx) cartDiscount {
	empty := cartDiscount{perLine: make([]int64, len(pc.snap.lines))}
	if h.promoQ == nil || len(pc.cc.gw.PromoCodes) == 0 || len(pc.snap.lines) == 0 || pc.snap.sum <= 0 {
		return empty
	}

	now := time.Now().UTC()
	for _, code := range pc.cc.gw.PromoCodes {
		code = strings.TrimSpace(code)
		if code == "" {
			continue
		}
		v, err := h.evaluatePromoCodeRaw(ctx, pc, code, now)
		if err != nil {
			// A lookup failure must not fail GET_CART: the cart itself is
			// readable, so report it without a discount rather than -1.
			return empty
		}
		if v.errCode != "" || v.discount <= 0 {
			continue
		}
		return discountFor(pc.snap, v)
	}
	return empty
}

// discountFor spreads an accepted code's discount over the cart rows it was
// calculated on. A code limited to some categories or dates leaves the other
// rows at 0 and follows the split CREATE_ORDER_EXT writes to the order's
// items (ordering.SplitMoney); a code for the whole cart keeps the proportional
// split of prorateDiscount.
func discountFor(snap cartSnapshot, v promoVerdict) cartDiscount {
	eligible, limited := make([]bool, len(snap.lines)), false
	var sum int64
	for i, l := range promoTierLines(snap) {
		eligible[i] = hcheckout.PromoAppliesToLine(v.row, l)
		if eligible[i] {
			sum += l.Amount
		} else {
			limited = true
		}
	}
	if !limited || v.discount <= 0 || v.discount > sum {
		return prorateDiscount(snap, v.discount)
	}
	prices := make([]int64, len(snap.lines))
	for i, l := range snap.lines {
		prices[i] = l.price
	}
	perLine, _ := ordering.SplitMoney(prices, eligible, v.discount, 0)
	return cartDiscount{total: v.discount, perLine: perLine}
}

// prorateDiscount spreads total across the snapshot's lines proportionally to
// their price. The discount is clamped to the cart sum, and the remainder left
// by integer division lands on the last line.
func prorateDiscount(snap cartSnapshot, total int64) cartDiscount {
	out := cartDiscount{total: total, perLine: make([]int64, len(snap.lines))}
	if total <= 0 || snap.sum <= 0 || len(snap.lines) == 0 {
		out.total = 0
		return out
	}
	if total > snap.sum {
		total = snap.sum
		out.total = total
	}
	var assigned int64
	for i, l := range snap.lines[:len(snap.lines)-1] {
		share := total * l.price / snap.sum
		out.perLine[i] = share
		assigned += share
	}
	out.perLine[len(snap.lines)-1] = total - assigned
	return out
}
