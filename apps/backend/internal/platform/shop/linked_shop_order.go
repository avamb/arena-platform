package shop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// LinkedItem is a requested variant and quantity. A replacement can specify
// the pickup session for each line. A zero SessionID uses the booked session.
type LinkedItem struct {
	SessionID uuid.UUID
	VariantID uuid.UUID
	Qty       int
}

type LinkedOrder = gen.ShopOrderRow

// A cart edit can leave a cancelled row with no items for the removed
// pickup session. Lock it in id order with the rest, then omit it from payment.
func lockLinkedOrdersWithItems(ctx context.Context, q *gen.Queries, checkoutID, orgID uuid.UUID) ([]gen.ShopOrderRow, error) {
	orders, err := q.ListLinkedShopOrdersForUpdate(ctx, checkoutID, orgID)
	if err != nil {
		return nil, fmt.Errorf("shop: lock linked orders: %w", err)
	}
	var removedCandidates []uuid.UUID
	for _, order := range orders {
		if order.Status == StatusCancelled && order.Total == 0 {
			removedCandidates = append(removedCandidates, order.ID)
		}
	}
	if len(removedCandidates) == 0 {
		return orders, nil
	}
	items, err := q.ListShopOrderItems(ctx, removedCandidates)
	if err != nil {
		return nil, fmt.Errorf("shop: read cancelled linked order items: %w", err)
	}
	hasItems := make(map[uuid.UUID]bool, len(items))
	for _, item := range items {
		hasItems[item.OrderID] = true
	}
	return slices.DeleteFunc(orders, func(order gen.ShopOrderRow) bool {
		return order.Status == StatusCancelled && order.Total == 0 && !hasItems[order.ID]
	}), nil
}

// UpsertLinkedShopOrderTx changes the order for one pickup session. A nil
// order and nil error mean there was nothing to create or cancel.
func UpsertLinkedShopOrderTx(ctx context.Context, tx pgx.Tx, checkout gen.CheckoutSessionRow, sessionID uuid.UUID, items []LinkedItem, ageConfirmed bool) (*LinkedOrder, error) {
	return UpsertReplacingLinkedShopOrderTx(ctx, tx, checkout, sessionID, items, ageConfirmed, uuid.Nil)
}

// UpsertReplacingLinkedShopOrderTx releases the previous checkout and holds
// the new selection under a single set of variant locks.
func UpsertReplacingLinkedShopOrderTx(ctx context.Context, tx pgx.Tx, checkout gen.CheckoutSessionRow, sessionID uuid.UUID, items []LinkedItem, ageConfirmed bool, previousCheckout uuid.UUID) (*LinkedOrder, error) {
	if sessionID == uuid.Nil {
		return nil, invalid("checkout.shop_items_without_ticket", "An entry ticket for the pickup session is required.")
	}
	return changeLinkedShopOrders(ctx, tx, checkout.ID, sessionID, items, ageConfirmed, nil, previousCheckout)
}

// ReplaceLinkedShopItemsTx replaces the whole checkout's selection. The
// first version is 0. Successful changes increment it under the checkout
// lock, including removal of the last product.
func ReplaceLinkedShopItemsTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID, items []LinkedItem, ageConfirmed bool, linesVersion int64) error {
	_, err := changeLinkedShopOrders(ctx, tx, checkoutID, uuid.Nil, items, ageConfirmed, &linesVersion, uuid.Nil)
	return err
}

type linkedSelection struct {
	sessionID uuid.UUID
	order     gen.ShopOrderRow
	items     []LinkedItem
	session   gen.LinkedShopSessionRow
	offers    []gen.EventShopOfferRow
	lines     []gen.ShopOrderItemRow
	total     int64
}

func changeLinkedShopOrders(ctx context.Context, tx pgx.Tx, checkoutID, onlySession uuid.UUID, items []LinkedItem, ageConfirmed bool, seen *int64, previousCheckout uuid.UUID) (*LinkedOrder, error) {
	// Roll back the shop change and release its locks on any refusal. The
	// caller can still finish the ticket transaction with its original hold.
	var order *LinkedOrder
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		var err error
		order, err = changeLinkedShopOrdersTx(ctx, gen.New(sp), checkoutID, onlySession, items, ageConfirmed, seen, previousCheckout)
		return err
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

func changeLinkedShopOrdersTx(ctx context.Context, q *gen.Queries, checkoutID, onlySession uuid.UUID, items []LinkedItem,
	ageConfirmed bool, seen *int64, previousCheckout uuid.UUID,
) (*LinkedOrder, error) {
	checkout, err := q.LockLinkedShopCheckout(ctx, checkoutID)
	if err != nil {
		return nil, err
	}
	switch checkout.State {
	case "created", "pricing_confirmed", "payment_started":
	default:
		return nil, newErr(http.StatusConflict, "checkout.shop_items_changed", "This cart can no longer be changed.")
	}
	ticketOrder, err := q.LockLinkedShopTicketOrder(ctx, checkout.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	defaultSession := onlySession
	if defaultSession == uuid.Nil && len(items) != 0 {
		res, err := q.GetReservationByID(ctx, checkout.ReservationID)
		if err != nil {
			return nil, err
		}
		defaultSession = res.SessionID
	}
	selections, err := groupLinkedShopItems(items, onlySession, defaultSession)
	if err != nil {
		return nil, err
	}
	var settings gen.ShopSettingsRow
	if len(items) > 0 {
		settings, err = linkedShopSettings(ctx, q, checkout, ageConfirmed)
		if err != nil {
			return nil, err
		}
		for _, sel := range orderedLinkedSelections(selections) {
			if err := loadLinkedSelection(ctx, q, checkout, sel, settings.Currency); err != nil {
				return nil, err
			}
		}
	}
	orders, err := q.ListLinkedShopOrdersForUpdate(ctx, checkout.ID, checkout.OrgID)
	if err != nil {
		return nil, err
	}
	version, err := LinkedShopLinesVersion(orders)
	if err != nil {
		return nil, err
	}
	if seen != nil && *seen != version {
		return nil, newErr(http.StatusConflict, "checkout.shop_items_changed", "Reload the cart before changing products.")
	}
	var releasing []uuid.UUID
	for _, order := range orders {
		sessionID := *order.PickupSessionID
		if onlySession != uuid.Nil && onlySession != sessionID {
			continue
		}
		sel := selections[sessionID]
		if sel == nil {
			sel = &linkedSelection{sessionID: sessionID}
			selections[sessionID] = sel
		}
		sel.order = order
		switch order.Status {
		case StatusPendingPayment:
			releasing = append(releasing, order.ID)
		case StatusCancelled:
			// A later selection can reuse the order for this pickup session.
		default:
			return nil, newErr(http.StatusConflict, "checkout.shop_items_changed", "The shop order can no longer be changed.")
		}
	}

	if len(selections) == 0 {
		return nil, CloseLinkedShopOrderTx(ctx, q, previousCheckout, StatusCancelled)
	}
	previous, err := q.ListShopOrderItems(ctx, releasing)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	ownHold := make(map[uuid.UUID]int)
	for _, line := range previous {
		if line.VariantID != nil {
			ids = append(ids, *line.VariantID)
			ownHold[*line.VariantID] += int(line.Qty)
		}
	}
	for _, item := range items {
		ids = append(ids, item.VariantID)
	}
	var replaced []linkedShopRelease
	if previousCheckout != uuid.Nil {
		replaced, err = lockLinkedShopReleases(ctx, q, []uuid.UUID{previousCheckout}, uuid.Nil)
		if err != nil {
			return nil, err
		}
		ids, err = appendLinkedReleaseVariants(ctx, q, replaced, ids, ownHold)
		if err != nil {
			return nil, err
		}
	}
	// Lock the union once. The helper reads availability in a separate
	// statement, after any transaction that held a variant lock has committed.
	variants, err := q.LockShopVariantsForCheckout(ctx, checkout.OrgID, ids)
	if err != nil {
		return nil, err
	}
	ordered := orderedLinkedSelections(selections)
	if len(items) != 0 {
		pricing, err := ActiveSalePricing(ctx, q.DB(), checkout.OrgID)
		if err != nil {
			return nil, err
		}
		if err := priceLinkedSelections(ordered, variants, pricing, ownHold, int(settings.MaxLineQty)); err != nil {
			return nil, err
		}
	}

	if seen != nil {
		version++
	}
	// The whole replacement is valid before any order or journal row changes.
	if err := writeLinkedShopReleases(ctx, q, replaced, StatusCancelled); err != nil {
		return nil, err
	}
	var result *LinkedOrder
	for _, sel := range ordered {
		order, err := writeLinkedSelection(ctx, q, checkout, ticketOrder, sel, settings.Currency, version)
		if err != nil {
			return nil, err
		}
		result = order
	}
	return result, nil
}

func orderedLinkedSelections(selections map[uuid.UUID]*linkedSelection) []*linkedSelection {
	ordered := make([]*linkedSelection, 0, len(selections))
	for _, sel := range selections {
		ordered = append(ordered, sel)
	}
	slices.SortFunc(ordered, func(a, b *linkedSelection) int { return bytes.Compare(a.sessionID[:], b.sessionID[:]) })
	return ordered
}

func groupLinkedShopItems(items []LinkedItem, onlySession, defaultSession uuid.UUID) (map[uuid.UUID]*linkedSelection, error) {
	out := make(map[uuid.UUID]*linkedSelection)
	for _, item := range items {
		sessionID := item.SessionID
		if sessionID == uuid.Nil {
			sessionID = defaultSession
		}
		if onlySession != uuid.Nil && sessionID != onlySession {
			return nil, invalid("checkout.shop_items_without_ticket", "An entry ticket for the pickup session is required.")
		}
		if item.VariantID == uuid.Nil || item.Qty < 1 || item.Qty > MaxOfferMaxPerOrder {
			return nil, invalid("shop.invalid_items", "Choose a valid product and quantity.")
		}
		sel := out[sessionID]
		if sel == nil {
			sel = &linkedSelection{sessionID: sessionID}
			out[sessionID] = sel
		}
		sel.items = append(sel.items, item)
	}
	return out, nil
}

// LinkedShopLinesVersion reads the version from the linked orders, including
// cancelled ones. Read the order set under the checkout lock for a write.
func LinkedShopLinesVersion(orders []gen.ShopOrderRow) (int64, error) {
	var version int64
	for _, order := range orders {
		var metadata struct {
			Version int64 `json:"lines_version"`
		}
		if err := json.Unmarshal(order.Metadata, &metadata); err != nil {
			return 0, err
		}
		version = max(version, metadata.Version)
	}
	return version, nil
}

func linkedShopSettings(ctx context.Context, q *gen.Queries, checkout gen.CheckoutSessionRow, ageConfirmed bool) (gen.ShopSettingsRow, error) {
	settings, err := q.GetShopSettings(ctx, checkout.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !settings.Enabled) {
		return settings, ErrShopNotFound
	}
	if err != nil {
		return settings, err
	}
	closed, err := moduleClosed(ctx, q, checkout.OrgID, time.Now())
	if err != nil {
		return settings, err
	}
	if closed {
		return settings, ErrShopNotFound
	}
	if settings.AgeGateMinAge != nil && !ageConfirmed {
		return settings, invalid("shop.age_confirmation_required",
			fmt.Sprintf("Confirm that you are at least %d years old.", *settings.AgeGateMinAge))
	}
	channel, err := q.GetSalesChannelByIDAnyKind(ctx, checkout.ChannelID, checkout.OrgID)
	if err != nil {
		return settings, err
	}
	if err := CheckLinkedShopChannel(channel); err != nil {
		return settings, err
	}
	return settings, nil
}

// CheckLinkedShopChannel enforces the combined-cart provider allowlist.
func CheckLinkedShopChannel(channel gen.SalesChannelRow) error {
	if channel.PaymentMode == "merchant_of_record" {
		return invalid("checkout.shop_items_not_allowed", "This sales channel cannot sell products with tickets.")
	}
	if channel.Provider != "allpay" {
		return invalid("checkout.shop_items_not_allowed", "This payment provider cannot sell products with tickets.")
	}
	return nil
}

func loadLinkedSelection(ctx context.Context, q *gen.Queries, checkout gen.CheckoutSessionRow, sel *linkedSelection, currency string) error {
	session, err := q.LockLinkedShopSession(ctx, checkout.ID, sel.sessionID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !session.Admits) {
		return invalid("checkout.shop_items_without_ticket", "An entry ticket for the pickup session is required.")
	}
	if err != nil {
		return err
	}
	if session.Status != "scheduled" {
		return invalid("checkout.shop_items_closed", "Products are no longer available for this session.")
	}
	if session.Currency != currency || (checkout.Currency != nil && *checkout.Currency != currency) {
		return invalid("checkout.shop_items_not_allowed", "The shop and tickets must use the same currency.")
	}
	sel.session = session
	sel.offers, err = q.ListEventShopOffers(ctx, session.EventID, checkout.OrgID)
	return err
}

func priceLinkedSelections(selections []*linkedSelection,
	variants []gen.ShopCheckoutVariantRow, pricing SalePricing, ownHold map[uuid.UUID]int, maxLineQty int,
) error {
	byID := make(map[uuid.UUID]gen.ShopCheckoutVariantRow, len(variants))
	for _, v := range variants {
		byID[v.ID] = v
	}
	now := time.Now()
	requested := make(map[uuid.UUID]int)
	for _, sel := range selections {
		if len(sel.items) == 0 {
			continue
		}
		if err := priceLinkedSelection(sel, sel.session.StartAt, now, sel.offers, byID, pricing, maxLineQty, requested); err != nil {
			return err
		}
	}

	var short []shortage
	for _, v := range variants {
		if !v.TrackStock {
			continue
		}
		available := max(0, int(v.Stock)-int(v.Held)+ownHold[v.ID])
		if qty := requested[v.ID]; qty > available {
			short = append(short, shortage{VariantID: v.ID, Requested: qty, Available: available})
		}
	}
	if len(short) != 0 {
		e := newErr(http.StatusConflict, "shop.out_of_stock", "Some products are unavailable in the requested quantities.")
		e.Details = map[string]any{"items": short}
		return e
	}
	return nil
}

func priceLinkedSelection(sel *linkedSelection, start, now time.Time, offers []gen.EventShopOfferRow,
	variants map[uuid.UUID]gen.ShopCheckoutVariantRow, pricing SalePricing, maxLineQty int, requested map[uuid.UUID]int,
) error {
	byProduct := make(map[uuid.UUID]gen.EventShopOfferRow, len(offers))
	for _, offer := range offers {
		byProduct[offer.ProductID] = offer
	}
	productQty := make(map[uuid.UUID]int)
	variantQty := make(map[uuid.UUID]int)
	for _, item := range sel.items {
		v := variants[item.VariantID]
		offer, offered := byProduct[v.ProductID]
		if !offered || v.ProductStatus != ProductActive || v.ProductKind != KindPhysical {
			return invalid("shop.invalid_item", "A product is no longer available for this session.")
		}
		if !now.Before(OfferOrderUntil(start, offer.CutoffMinutes)) {
			return invalid("checkout.shop_items_closed", "Products are no longer available for this session.")
		}
		variantQty[v.ID] += item.Qty
		productQty[v.ProductID] += item.Qty
		if variantQty[v.ID] > maxLineQty || productQty[v.ProductID] > int(offer.MaxPerOrder) {
			return invalid("shop.invalid_items", "A product exceeds the quantity limit.")
		}
	}
	for _, item := range sel.items {
		qty := variantQty[item.VariantID]
		if qty == 0 {
			continue
		}
		delete(variantQty, item.VariantID)
		v := variants[item.VariantID]
		price := PriceAt(v.ShopVariantRow, pricing.Sales, pricing.ServerNow)
		if price.PriceMinor > (math.MaxInt64-sel.total)/int64(qty) {
			return invalid("shop.invalid_items", "The product total is too large.")
		}
		total := price.PriceMinor * int64(qty)
		sel.total += total
		requested[v.ID] += qty
		line := gen.ShopOrderItemRow{
			VariantID: &v.ID, ProductTitle: v.ProductTitle, VariantTitle: v.Title, SKU: v.SKU,
			Qty: int32(qty), UnitPriceMinor: price.PriceMinor, TotalMinor: total, //nolint:gosec // qty <= 99
			Ordinal: int32(len(sel.lines) + 1), ProductKind: KindPhysical, //nolint:gosec // bounded by the validated product quantities
		}
		if price.Sale != nil {
			line.ListPriceMinor = &v.PriceMinor
			line.SaleID = &price.Sale.ID
		}
		sel.lines = append(sel.lines, line)
	}
	return nil
}

func writeLinkedSelection(ctx context.Context, q *gen.Queries, checkout gen.CheckoutSessionRow, ticketOrder gen.OrderRow,
	sel *linkedSelection, currency string, version int64,
) (*LinkedOrder, error) {
	order := sel.order
	if len(sel.lines) == 0 && order.Status != StatusPendingPayment {
		return nil, nil
	}
	if order.Status == StatusPendingPayment {
		if err := q.JournalShopOrderHold(ctx, order.ID, checkout.OrgID, MoveRelease); err != nil {
			return nil, err
		}
	}
	if order.ID != uuid.Nil {
		if err := q.DeleteLinkedShopOrderItems(ctx, order.ID); err != nil {
			return nil, err
		}
	}
	order.BuyerLocale = checkout.BuyerLocale
	if ticketOrder.ID != uuid.Nil {
		order.TicketOrderID = &ticketOrder.ID
		order.CustomerID = ticketOrder.CustomerID
		order.BuyerEmail = linkedBuyerField(ticketOrder.BuyerEmail)
		order.BuyerName = linkedBuyerField(ticketOrder.BuyerName)
		order.BuyerPhone = linkedBuyerField(ticketOrder.BuyerPhone)
	}
	order.Total = sel.total
	order.Status = StatusPendingPayment
	if len(sel.lines) == 0 {
		order.Status = StatusCancelled
	}
	var err error
	if order.ID == uuid.Nil {
		order.OrderToken, err = NewOrderToken()
		if err != nil {
			return nil, err
		}
		order.OrgID, order.Currency = checkout.OrgID, currency
		order.CheckoutSessionID, order.PickupSessionID = &checkout.ID, &sel.sessionID
		order, err = q.InsertLinkedShopOrder(ctx, order, version)
	} else {
		order, err = q.UpdateLinkedShopOrder(ctx, order, version)
	}
	if err != nil {
		return nil, err
	}
	for _, line := range sel.lines {
		line.OrderID = order.ID
		if err := q.InsertShopOrderItem(ctx, line); err != nil {
			return nil, err
		}
	}
	if len(sel.lines) > 0 {
		if err := q.JournalShopOrderHold(ctx, order.ID, checkout.OrgID, MoveReserve); err != nil {
			return nil, err
		}
	}
	return &order, nil
}

func linkedBuyerField(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
