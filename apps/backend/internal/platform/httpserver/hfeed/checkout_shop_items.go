package hfeed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/orgmodules"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

type publicShopItem struct {
	SessionID string `json:"session_id"`
	VariantID string `json:"variant_id"`
	Qty       int    `json:"qty"`
}

type shopItemsInput struct {
	ShopItems    []publicShopItem `json:"shop_items,omitempty"`
	AgeConfirmed bool             `json:"age_confirmed,omitempty"`
}

type checkoutShopStock struct {
	VariantID uuid.UUID `json:"variant_id"`
	Available int       `json:"available"`
}

type checkoutShopPricing struct {
	AgeGateMinAge *int32              `json:"age_gate_min_age,omitempty"`
	TicketTotal   int64               `json:"ticket_total"`
	ShopTotal     int64               `json:"shop_total"`
	Total         int64               `json:"total"`
	Currency      string              `json:"currency"`
	Stock         []checkoutShopStock `json:"stock"`
}

type checkoutShopItems struct {
	checkoutShopPricing
	LinesVersion int64 `json:"lines_version"`
}

type checkoutShopItemsResponse struct {
	Pricing      hcheckout.PricingBreakdown `json:"pricing"`
	Shop         checkoutShopPricing        `json:"shop"`
	LinesVersion int64                      `json:"lines_version"`
}

type checkoutStartShopCart struct {
	items          []shop.LinkedItem
	ageConfirmed   bool
	total          int64
	directHoldTx   pgx.Tx
	paymentWindow  time.Duration
	directCustomer publicStartCustomer
}

type publicStartCustomer struct {
	id                 uuid.UUID
	linkOrder          bool
	supersededCheckout uuid.UUID
}

func (h *Handler) prepareDirectShopCustomer(ctx context.Context, tx pgx.Tx, check gen.PublicCheckoutContextRow, buyer publicOrderBuyer) publicStartCustomer {
	if buyer.Email == "" {
		return publicStartCustomer{}
	}
	var customer publicStartCustomer
	if !h.bestEffort(ctx, tx, "customer resolution before booking", uuid.Nil, func(sp pgx.Tx) error {
		var err error
		customer.id, err = resolvePublicIdentity(ctx, gen.New(sp), check, buyer)
		return err
	}) {
		return publicStartCustomer{}
	}
	customer.linkOrder, customer.supersededCheckout = h.supersedeOpenOrder(ctx, tx, check, uuid.Nil, customer.id, buyer.Email, true)
	return customer
}

func (h *Handler) attachDirectShopCustomer(ctx context.Context, tx pgx.Tx, cs gen.CheckoutSessionRow, customer publicStartCustomer) *uuid.UUID {
	if customer.id == uuid.Nil {
		return nil
	}
	linked := h.bestEffort(ctx, tx, "link customer to new reservation", cs.ID, func(sp pgx.Tx) error {
		return gen.New(sp).UpdateReservationCustomer(ctx, cs.ReservationID, customer.id)
	})
	if !linked || !customer.linkOrder {
		return nil
	}
	return &customer.id
}

// Lock a direct checkout and its reservation before checking its attempts.
// The replacement locks the shop orders and variants after ticket inventory.
func lockDirectShopSupersede(ctx context.Context, q *gen.Queries, checkoutID uuid.UUID) (uuid.UUID, string, error) {
	window, err := q.GetCheckoutHoldWindow(ctx, checkoutID)
	if err != nil {
		return uuid.Nil, "", err
	}
	// Paying and cancel-and-keep on a tokenized hold lock the hold first.
	if window.HasHoldToken {
		return uuid.Nil, "hold_token", nil
	}
	cs, err := q.LockLinkedShopCheckout(ctx, checkoutID)
	if err != nil {
		return uuid.Nil, "", err
	}
	// Recovery can replace the reservation while we wait for the checkout.
	// Check the replacement's lock order before waiting on its row.
	if cs.ReservationID != window.ReservationID {
		window, err = q.GetCheckoutHoldWindow(ctx, checkoutID)
		if err != nil {
			return uuid.Nil, "", err
		}
		if window.HasHoldToken {
			return uuid.Nil, "hold_token", nil
		}
	}
	_, err = q.LockHoldCheckout(ctx, cs.ReservationID)
	return cs.ReservationID, "", err
}

// A direct mixed cart commits its ticket hold together with the linked
// order. If the stock or price changes before the final check, both roll back.
func finishPublicStartHold(ctx context.Context, w http.ResponseWriter, r *http.Request,
	tx pgx.Tx, cart *checkoutStartShopCart, paymentWindow time.Duration, customer publicStartCustomer,
) bool {
	if cart != nil {
		cart.directHoldTx = tx
		cart.paymentWindow = paymentWindow
		cart.directCustomer = customer
		return true
	}
	if err := tx.Commit(ctx); err != nil {
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"reservation.commit_failed", "We could not hold the tickets. Try again in a minute.", r))
		return false
	}
	return true
}

// A mixed start confirms while holding the session. Take the promo locks
// first, since an older checkout can hold one while it releases tickets.
func lockMixedStartPromos(ctx context.Context, q *gen.Queries, typed, reward *gen.PromoCodeRow) error {
	var ids []uuid.UUID
	for _, code := range []*gen.PromoCodeRow{typed, reward} {
		if code != nil {
			ids = append(ids, code.ID)
		}
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	for _, id := range slices.Compact(ids) {
		if err := q.LockPromoCodeUses(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) checkStartCart(ctx context.Context, w http.ResponseWriter, r *http.Request, q *gen.Queries,
	check gen.PublicCheckoutContextRow, req PublicFeedCheckoutStartRequest, pricing hcheckout.PricingBreakdown,
	ticketLines []hcheckout.PricingLineInput, items []shop.LinkedItem, preflight paymentPreflight,
) (*checkoutStartShopCart, bool) {
	var cart *checkoutStartShopCart
	if len(items) != 0 {
		quote, err := quoteShopItems(ctx, q, check, pricing, ticketLines, items, req.AgeConfirmed)
		if err != nil {
			h.refuseShopItems(w, r, err)
			return nil, false
		}
		cart = &checkoutStartShopCart{items: items, ageConfirmed: req.AgeConfirmed, total: quote.Total}
		pricing.Total = quote.Total
	}
	if h.refuseChangedPrice(w, r, req.ExpectedTotal, pricing) {
		return nil, false
	}
	if req.Prepare && pricing.Total <= 0 {
		writePrepareUnavailable(w, r, http.StatusConflict, prepareReasonFree)
		return nil, false
	}
	if cart != nil && pricing.Total == 0 {
		// Finishing the tickets alone leaves the linked order awaiting payment.
		h.refuseShopItems(w, r, shopCartError("checkout.free_shop_cart_unavailable",
			"To complete a free order, remove the products and continue with your tickets."))
		return nil, false
	}
	if refuseMissingConsent(w, r, req.Prepare, pricing.Total, req.Consent) {
		return nil, false
	}
	return cart, h.applyPaymentPreflight(ctx, w, r, check, pricing.Total, preflight)
}

func parseShopItems(input []publicShopItem, onlySession uuid.UUID) ([]shop.LinkedItem, error) {
	var items []shop.LinkedItem
	for _, line := range input {
		session, err := uuid.Parse(line.SessionID)
		if err != nil || session == uuid.Nil {
			return nil, shopCartError("shop.invalid_items", "Choose a pickup session for each product.")
		}
		if onlySession != uuid.Nil && session != onlySession {
			return nil, shopTicketRequired()
		}
		variant, err := uuid.Parse(line.VariantID)
		if err != nil || variant == uuid.Nil || line.Qty < 1 || line.Qty > shop.MaxOfferMaxPerOrder {
			return nil, shopCartError("shop.invalid_items", "Choose a valid product and quantity.")
		}
		items = append(items, shop.LinkedItem{SessionID: session, VariantID: variant, Qty: line.Qty})
	}
	return items, nil
}

func shopCartError(code, message string) *shop.Error {
	return &shop.Error{Status: http.StatusUnprocessableEntity, Code: code, Message: message}
}

func shopTicketRequired() *shop.Error {
	return shopCartError("checkout.shop_items_without_ticket", "An entry ticket for the pickup session is required.")
}

func writeShopItemsError(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, shop.ErrShopNotFound) {
		err = shopCartError("checkout.shop_items_not_allowed", "Products are not available for this checkout.")
	}
	e, ok := shop.AsError(err)
	if !ok {
		return false
	}
	if e.Details != nil {
		httputil.WriteJSON(w, e.Status, httputil.ErrorEnvelopeWithDetails(e.Code, e.Message, r, e.Details))
	} else {
		httputil.WriteJSON(w, e.Status, httputil.ErrorEnvelope(e.Code, e.Message, r))
	}
	return true
}

func (h *Handler) refuseShopItems(w http.ResponseWriter, r *http.Request, err error) {
	if writeShopItemsError(w, r, err) {
		return
	}
	h.logger.Error("public_checkout_shop_items: shop lookup or update failed", "error", err)
	httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
		"checkout.unavailable", "We could not check the products. Try again in a minute.", r))
}

func shopPricing(ticketTotal, shopTotal int64, currency string, stock []checkoutShopStock) (checkoutShopPricing, error) {
	if shopTotal > math.MaxInt64-ticketTotal {
		return checkoutShopPricing{}, shopCartError("shop.invalid_items", "The cart total is too large.")
	}
	return checkoutShopPricing{
		TicketTotal: ticketTotal, ShopTotal: shopTotal, Total: ticketTotal + shopTotal,
		Currency: currency, Stock: stock,
	}, nil
}

// quoteShopItems reads the selection without holding stock. The linked-order
// functions revalidate and reserve stock under locks when the buyer writes.
func quoteShopItems(ctx context.Context, q *gen.Queries, check gen.PublicCheckoutContextRow, pricing hcheckout.PricingBreakdown,
	ticketLines []hcheckout.PricingLineInput, items []shop.LinkedItem, ageConfirmed bool,
) (checkoutShopPricing, error) {
	if err := checkShopEntryTicket(ctx, q, ticketLines); err != nil {
		return checkoutShopPricing{}, err
	}
	settings, err := q.GetShopSettings(ctx, check.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !settings.Enabled) {
		return checkoutShopPricing{}, shop.ErrShopNotFound
	}
	if err != nil {
		return checkoutShopPricing{}, err
	}
	now := time.Now().UTC()
	active, err := orgmodules.Active(ctx, q, check.OrgID, orgmodules.ModuleShop, now)
	if err != nil {
		return checkoutShopPricing{}, err
	}
	if !active {
		return checkoutShopPricing{}, shop.ErrShopNotFound
	}
	if settings.AgeGateMinAge != nil && !ageConfirmed {
		err := shopCartError("shop.age_confirmation_required", "Confirm that you meet the minimum age.")
		err.Details = map[string]any{"age_gate_min_age": *settings.AgeGateMinAge}
		return checkoutShopPricing{}, err
	}
	channel, err := q.GetSalesChannelByIDAnyKind(ctx, check.SalesChannelID, check.OrgID)
	if err != nil {
		return checkoutShopPricing{}, err
	}
	if err := shop.CheckLinkedShopChannel(channel); err != nil {
		return checkoutShopPricing{}, err
	}
	session, err := q.GetSessionByID(ctx, check.SessionID, check.EventID)
	if err != nil {
		return checkoutShopPricing{}, err
	}
	if session.Status != "scheduled" {
		return checkoutShopPricing{}, shopCartError("checkout.shop_items_closed", "Products are no longer available for this session.")
	}
	if settings.Currency != pricing.Currency || settings.Currency != session.Currency {
		return checkoutShopPricing{}, shopCartError("checkout.shop_items_not_allowed", "The shop and tickets must use the same currency.")
	}
	offers, variants, err := readQuotedShopOffers(ctx, q, check)
	if err != nil {
		return checkoutShopPricing{}, err
	}
	sales, err := shop.ActiveSalePricing(ctx, q.DB(), check.OrgID)
	if err != nil {
		return checkoutShopPricing{}, err
	}
	quoted, err := priceQuotedShopItems(pricing, session.StartAt, now, settings.MaxLineQty, items, offers, variants, sales)
	quoted.AgeGateMinAge = settings.AgeGateMinAge
	return quoted, err
}

func checkShopEntryTicket(ctx context.Context, q *gen.Queries, lines []hcheckout.PricingLineInput) error {
	var ids []uuid.UUID
	for _, line := range lines {
		tierID, err := uuid.Parse(line.TierID)
		if err != nil || line.Quantity <= 0 {
			continue
		}
		ids = append(ids, tierID)
	}
	return checkShopEntryTierIDs(ctx, q, ids)
}

func checkShopEntryTierIDs(ctx context.Context, q *gen.Queries, ids []uuid.UUID) error {
	nonAdmitting, err := q.ListNonAdmittingTierIDs(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !nonAdmitting[id] {
			return nil
		}
	}
	return shopTicketRequired()
}

func (h *Handler) checkPublicCartTicketTypes(ctx context.Context, w http.ResponseWriter, r *http.Request,
	hasSeats bool, gaTierIDs []uuid.UUID, hasProducts bool,
) bool {
	if hasProducts && !hasSeats {
		if err := checkShopEntryTierIDs(ctx, h.reservationQueries, gaTierIDs); err != nil {
			h.refuseShopItems(w, r, err)
			return false
		}
	}
	return h.checkAddonCart(ctx, w, r, hasSeats, gaTierIDs)
}

func readQuotedShopOffers(ctx context.Context, q *gen.Queries, check gen.PublicCheckoutContextRow) (map[uuid.UUID]gen.EventShopOfferRow, map[uuid.UUID]gen.ShopVariantRow, error) {
	offers, err := q.ListEventShopOffers(ctx, check.EventID, check.OrgID)
	if err != nil {
		return nil, nil, err
	}
	byProduct := make(map[uuid.UUID]gen.EventShopOfferRow, len(offers))
	ids := make([]uuid.UUID, 0, len(offers))
	for _, offer := range offers {
		ids = append(ids, offer.ProductID)
		byProduct[offer.ProductID] = offer
	}
	products, err := q.ListShopProductsByIDsAnyState(ctx, check.OrgID, ids)
	if err != nil {
		return nil, nil, err
	}
	ids = ids[:0]
	for _, product := range products {
		if product.DeletedAt == nil && product.Status == shop.ProductActive && product.Kind == shop.KindPhysical {
			ids = append(ids, product.ID)
		}
	}
	byVariant, err := readShopStock(ctx, q, ids)
	return byProduct, byVariant, err
}

func readShopStock(ctx context.Context, q *gen.Queries, productIDs []uuid.UUID) (map[uuid.UUID]gen.ShopVariantRow, error) {
	variants, err := q.ListShopVariants(ctx, productIDs)
	if err != nil {
		return nil, err
	}
	byVariant := make(map[uuid.UUID]gen.ShopVariantRow, len(variants))
	for _, variant := range variants {
		byVariant[variant.ID] = variant
	}
	return byVariant, nil
}

func priceQuotedShopItems(pricing hcheckout.PricingBreakdown, start, now time.Time, maxQty int32, items []shop.LinkedItem,
	offers map[uuid.UUID]gen.EventShopOfferRow, variants map[uuid.UUID]gen.ShopVariantRow, sales shop.SalePricing,
) (checkoutShopPricing, error) {
	var subtotals int64
	variantQty := make(map[uuid.UUID]int)
	productQty := make(map[uuid.UUID]int)
	var variantIDs []uuid.UUID
	for _, item := range items {
		v, exists := variants[item.VariantID]
		if !exists {
			return checkoutShopPricing{}, shopCartError("shop.invalid_item", "A product is no longer available for this session.")
		}
		offer := offers[v.ProductID]
		if !now.Before(shop.OfferOrderUntil(start, offer.CutoffMinutes)) {
			return checkoutShopPricing{}, shopCartError("checkout.shop_items_closed", "Products are no longer available for this session.")
		}
		if variantQty[v.ID] == 0 {
			variantIDs = append(variantIDs, v.ID)
		}
		variantQty[v.ID] += item.Qty
		productQty[v.ProductID] += item.Qty
		price := shop.PriceAt(v, sales.Sales, sales.ServerNow).PriceMinor
		if variantQty[v.ID] > int(maxQty) || productQty[v.ProductID] > int(offer.MaxPerOrder) ||
			price > (math.MaxInt64-subtotals)/int64(item.Qty) {
			return checkoutShopPricing{}, shopCartError("shop.invalid_items", "A product exceeds the quantity or price limit.")
		}
		subtotals += price * int64(item.Qty)
	}
	stock := make([]checkoutShopStock, 0, len(variantIDs))
	var shortage []map[string]any
	for _, id := range variantIDs {
		v := variants[id]
		if available := shop.Available(v); available >= 0 && variantQty[id] > available {
			shortage = append(shortage, map[string]any{"variant_id": id, "requested": variantQty[id], "available": available})
		}
		stock = append(stock, checkoutShopStock{VariantID: id, Available: shop.FeedAvailable(v)})
	}
	if len(shortage) > 0 {
		return checkoutShopPricing{}, &shop.Error{Status: http.StatusConflict, Code: "shop.out_of_stock",
			Message: "Some products are unavailable in the requested quantities.", Details: map[string]any{"items": shortage}}
	}
	return shopPricing(pricing.Total, subtotals, pricing.Currency, stock)
}

// HandlePublicCheckoutShopItems replaces the products of a token's checkout.
func (h *Handler) HandlePublicCheckoutShopItems(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.checkoutQueries == nil || h.pool == nil {
		h.refuseShopItems(w, r, errors.New("checkout database unavailable"))
		return
	}
	token := chi.URLParam(r, "checkout_token")
	if !h.enforceRateLimit(w, r, "checkout.rate_limited", h.rl.CheckCheckoutToken, token) {
		return
	}
	var req struct {
		ShopItems    *[]publicShopItem `json:"shop_items"`
		AgeConfirmed *bool             `json:"age_confirmed"`
		LinesVersion *int64            `json:"lines_version"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, CheckoutStartMaxBody))
	if err != nil || json.Unmarshal(body, &req) != nil || req.ShopItems == nil || req.AgeConfirmed == nil ||
		req.LinesVersion == nil || *req.LinesVersion < 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.invalid_body", "Send shop_items, age_confirmed and a nonnegative lines_version.", r))
		return
	}
	items, err := parseShopItems(*req.ShopItems, uuid.Nil)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	ctx := r.Context()
	cs, err := h.checkoutQueries.GetCheckoutSessionByToken(ctx, token)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"checkout.not_found", "We cannot find this checkout. Open the ticket page again.", r))
		return
	}
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	result, err := h.replaceShopItems(ctx, cs, items, *req.AgeConfirmed, *req.LinesVersion)
	if err != nil {
		h.refuseShopItems(w, r, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, result)
}

func (h *Handler) replaceShopItems(ctx context.Context, cs gen.CheckoutSessionRow, items []shop.LinkedItem, ageConfirmed bool, version int64) (checkoutShopItemsResponse, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return checkoutShopItemsResponse{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := gen.New(tx)
	// Serialize with buyer attach, cancel and paying on the checkout. The
	// hold is only read: paying for a tokenized hold locks its row first
	// and takes this same checkout lock before marking it.
	cs, err = q.LockLinkedShopCheckout(ctx, cs.ID)
	if err != nil {
		return checkoutShopItemsResponse{}, err
	}
	hold, err := q.GetCheckoutHoldWindow(ctx, cs.ID)
	if err != nil {
		return checkoutShopItemsResponse{}, err
	}
	intents, err := q.ListPaymentIntentsByCheckout(ctx, cs.ID)
	if err != nil {
		return checkoutShopItemsResponse{}, err
	}
	if hold.PayingUntil != nil || checkoutShopPaymentStarted(intents) {
		return checkoutShopItemsResponse{}, &shop.Error{Status: http.StatusConflict, Code: ErrCodePaymentInProgress,
			Message: "Your payment is already in progress. Check the order status."}
	}
	if !holdLive(gen.HoldCheckoutRow{
		State: hold.ReservationState, ExpiresAt: hold.ExpiresAt, ClosingStartedAt: hold.ClosingStartedAt,
	}, time.Now().UTC()) {
		return checkoutShopItemsResponse{}, &shop.Error{Status: http.StatusConflict, Code: ErrCodeHoldExpired,
			Message: "The time to hold these tickets is over. Choose the tickets again."}
	}
	if err := checkShopItemsVersion(ctx, tx, cs, version); err != nil {
		return checkoutShopItemsResponse{}, err
	}
	order, err := q.GetOrderByCheckoutSession(ctx, cs.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return checkoutShopItemsResponse{}, err
	}
	pricing, err := storedShopTicketPricing(ctx, q, cs, order)
	if err != nil {
		return checkoutShopItemsResponse{}, err
	}
	if err := shop.ReplaceLinkedShopItemsTx(ctx, tx, cs.ID, items, ageConfirmed, version); err != nil {
		return checkoutShopItemsResponse{}, err
	}
	result, err := linkedShopItemsResponse(ctx, q, cs)
	if err != nil {
		return checkoutShopItemsResponse{}, err
	}
	return checkoutShopItemsResponse{Pricing: pricing, Shop: result.checkoutShopPricing, LinesVersion: result.LinesVersion}, tx.Commit(ctx)
}

// Keep the ticket snapshot intact. A zero-price ticket can still form a
// payable cart while a linked shop order has a positive balance. The product
// portion is the one hcheckout.PayableTotal reports, so "is there anything to
// pay" here and the payment amount can never disagree.
func pendingShopTotal(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow) (int64, error) {
	if cs.Total == nil {
		zero := int64(0)
		cs.Total = &zero
	}
	_, shopPart, err := hcheckout.PayableTotal(ctx, q.DB(), cs)
	return shopPart, err
}

// Read the version under the checkout lock without taking the shop order
// locks before the ticket order and sessions in ReplaceLinkedShopItemsTx.
func checkShopItemsVersion(ctx context.Context, tx pgx.Tx, cs gen.CheckoutSessionRow, seen int64) error {
	rows, err := tx.Query(ctx, `
		SELECT metadata FROM shop_orders
		WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'`, cs.ID, cs.OrgID)
	if err != nil {
		return err
	}
	orders, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (gen.ShopOrderRow, error) {
		var order gen.ShopOrderRow
		err := row.Scan(&order.Metadata)
		return order, err
	})
	if err != nil {
		return err
	}
	current, err := shop.LinkedShopLinesVersion(orders)
	if err != nil {
		return err
	}
	if current != seen {
		return &shop.Error{Status: http.StatusConflict, Code: "checkout.shop_items_changed",
			Message: "Reload the cart before changing products.",
			Details: map[string]any{"checkout_token": cs.CheckoutToken, "lines_version": current}}
	}
	return nil
}

func checkoutShopPaymentStarted(intents []gen.PaymentIntentRow) bool {
	// An expired embedded page can already be in the process of being
	// replaced by a hosted page for the original amount.
	if expiredEmbeddedWithoutSuccessor(intents) != nil {
		return true
	}
	for _, intent := range intents {
		if intent.State != "failed" {
			return true
		}
	}
	return false
}

func linkedShopItemsResponse(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow) (checkoutShopItems, error) {
	orders, err := q.ListLinkedShopOrdersForUpdate(ctx, cs.ID, cs.OrgID)
	if err != nil {
		return checkoutShopItems{}, err
	}
	return buildLinkedShopItemsResponse(ctx, q, cs, orders, true)
}

func buildLinkedShopItemsResponse(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow, orders []gen.ShopOrderRow, lockStock bool) (checkoutShopItems, error) {
	version, err := shop.LinkedShopLinesVersion(orders)
	if err != nil {
		return checkoutShopItems{}, err
	}
	var active []uuid.UUID
	var total int64
	for _, order := range orders {
		if order.Status != shop.StatusPendingPayment {
			continue
		}
		if order.Total > math.MaxInt64-total {
			return checkoutShopItems{}, shopCartError("shop.invalid_items", "The cart total is too large.")
		}
		total += order.Total
		active = append(active, order.ID)
	}
	stock, err := linkedShopStock(ctx, q, cs.OrgID, active, lockStock)
	if err != nil {
		return checkoutShopItems{}, err
	}
	pricing, err := shopPricing(derefInt64(cs.Total), total, derefOr(cs.Currency), stock)
	return checkoutShopItems{checkoutShopPricing: pricing, LinesVersion: version}, err
}

func linkedShopStock(ctx context.Context, q *gen.Queries, orgID uuid.UUID, orders []uuid.UUID, lockStock bool) ([]checkoutShopStock, error) {
	stock := make([]checkoutShopStock, 0)
	if len(orders) == 0 {
		return stock, nil
	}
	lines, err := q.ListShopOrderItems(ctx, orders)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		if line.VariantID != nil {
			ids = append(ids, *line.VariantID)
		}
	}
	readVariants := q.ReadShopVariantsForCheckout
	if lockStock {
		readVariants = q.LockShopVariantsForCheckout
	}
	variants, err := readVariants(ctx, orgID, ids)
	if err != nil {
		return nil, err
	}
	for _, variant := range variants {
		stock = append(stock, checkoutShopStock{VariantID: variant.ID, Available: shop.FeedAvailable(variant.ShopVariantRow)})
	}
	return stock, nil
}

func storedShopTicketPricing(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow, order gen.OrderRow) (hcheckout.PricingBreakdown, error) {
	var groups []orderItemGroup
	if order.ID != uuid.Nil {
		var err error
		_, groups, err = readOrderCart(ctx, q.DB(), order.ID)
		if err != nil {
			return hcheckout.PricingBreakdown{}, err
		}
	}
	pricing := breakdownFromItems(derefInt64(cs.Total), derefOr(cs.Currency), groups)
	pricing.Subtotal = derefInt64(cs.Subtotal)
	pricing.Discount = derefInt64(cs.Discount)
	pricing.PlatformFee = derefInt64(cs.PlatformFee)
	pricing.ProviderFee = derefInt64(cs.ProviderFee)
	pricing.Tax = derefInt64(cs.Tax)
	if pricing.Quantity > 0 {
		pricing.UnitPrice = pricing.Subtotal / int64(pricing.Quantity)
	}
	return pricing, nil
}

func editableShopOrder(ctx context.Context, q *gen.Queries, cs gen.CheckoutSessionRow) (gen.OrderRow, error) {
	if cs.State != "pricing_confirmed" {
		return gen.OrderRow{}, pgx.ErrNoRows
	}
	hold, err := q.GetCheckoutHoldWindow(ctx, cs.ID)
	if err != nil {
		return gen.OrderRow{}, err
	}
	if hold.PayingUntil != nil || !holdLive(gen.HoldCheckoutRow{
		State: hold.ReservationState, ExpiresAt: hold.ExpiresAt, ClosingStartedAt: hold.ClosingStartedAt,
	}, time.Now().UTC()) {
		return gen.OrderRow{}, pgx.ErrNoRows
	}
	intents, err := q.ListPaymentIntentsByCheckout(ctx, cs.ID)
	if err != nil {
		return gen.OrderRow{}, err
	}
	if checkoutShopPaymentStarted(intents) {
		return gen.OrderRow{}, pgx.ErrNoRows
	}
	order, err := q.GetOrderByCheckoutSession(ctx, cs.ID)
	if err == nil && (order.OrgID != cs.OrgID || order.ChannelID != cs.ChannelID || order.Status != ordering.StatusPendingPayment) {
		return gen.OrderRow{}, pgx.ErrNoRows
	}
	return order, err
}

// An existing click hold can already have an editable checkout. A refusal
// that rolls back a new checkout has no token to send to the buyer.
func writeEditableShopStartConflict(ctx context.Context, w http.ResponseWriter, r *http.Request, q *gen.Queries, checkoutID uuid.UUID) (bool, error) {
	cs, err := q.GetCheckoutSessionByID(ctx, checkoutID)
	if err != nil {
		return false, err
	}
	if cs.CheckoutToken == "" {
		return false, nil
	}
	if _, err = editableShopOrder(ctx, q, cs); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	orders, err := q.ListLinkedShopOrders(ctx, cs.ID, cs.OrgID)
	if err != nil {
		return false, err
	}
	version, err := shop.LinkedShopLinesVersion(orders)
	if err != nil {
		return false, err
	}
	writeShopItemsError(w, r, &shop.Error{
		Status: http.StatusConflict, Code: "checkout.shop_items_changed",
		Message: "This checkout is already open. Review its products before continuing.",
		Details: map[string]any{"checkout_token": cs.CheckoutToken, "lines_version": version},
	})
	return true, nil
}
