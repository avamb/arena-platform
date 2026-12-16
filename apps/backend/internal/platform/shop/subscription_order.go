package shop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// OriginSubscription is shop_orders.origin of the order of one payment
// attempt of a subscription cycle (migration 0248, spec 73 §3.2).
const OriginSubscription = "subscription"

// Reasons a subscription order cannot be built. They equal the
// shop_subscription_cycles.block_reason values, so the subscription core
// blocks the cycle with the reason as is (spec 73 §5.3 A).
const (
	SubscriptionBlockOutOfStock      = "out_of_stock"
	SubscriptionBlockModuleClosed    = "module_closed"
	SubscriptionBlockShopDisabled    = "shop_disabled"
	SubscriptionBlockCurrencyChanged = "currency_changed"
	// SubscriptionBlockInvalidAddress: the pinned address no longer passes
	// the shop's shipping rules (ValidateShippingAddress); Code names the rule.
	SubscriptionBlockInvalidAddress = "invalid_address"
)

// SubscriptionBlocked refuses a subscription order for a reason the operator
// or the stock must resolve; nothing was written. Reason is one of the
// SubscriptionBlock* values. Items lists the short lines of out_of_stock.
type SubscriptionBlocked struct {
	Reason string
	Items  []SubscriptionShortage
	// Code is the shop refusal code behind invalid_address
	// (shop.invalid_address, shop.postal_required, shop.invalid_postal).
	Code string
}

// ValidateShippingAddress is THE check of a shipping address, shared by the
// storefront checkout rules and the subscription core: the field lengths of a
// checkout, a street, a city, a two-letter country and a postal code that
// fits the country (Israel: 7 digits; elsewhere 3-12 characters). The caller
// trims the fields and upper-cases the country. A refusal is a 422 *Error.
func ValidateShippingAddress(a Address) error {
	if !textOK(a.Name, MaxShortTextLen) || !textOK(a.Address1, MaxAddressLen) || !textOK(a.Address2, MaxAddressLen) ||
		!textOK(a.City, MaxCityLen) || !textOK(a.Postal, MaxPostalLen) {
		return invalid("shop.invalid_address", "an address field is too long")
	}
	return requireShipping(a)
}

func (e *SubscriptionBlocked) Error() string { return "shop: subscription order blocked: " + e.Reason }

// SubscriptionShortage is one line the shelf cannot serve.
type SubscriptionShortage struct {
	VariantID uuid.UUID `json:"variant_id"`
	Requested int       `json:"requested"`
	Available int       `json:"available"`
}

// AsSubscriptionBlocked unwraps a SubscriptionBlocked refusal.
func AsSubscriptionBlocked(err error) (*SubscriptionBlocked, bool) {
	var b *SubscriptionBlocked
	if errors.As(err, &b) {
		return b, true
	}
	return nil, false
}

// SubscriptionLine is one position of the pinned box version: the price is
// the version's own unit price (the regular price when the position was
// chosen), never a sale price.
type SubscriptionLine struct {
	VariantID      uuid.UUID
	Qty            int
	UnitPriceMinor int64
}

// SubscriptionOrderInput is the order of one payment attempt of a cycle. The
// box, the address, the currency and the shipping fee come from the cycle's
// pinned versions, never from shop_settings.
type SubscriptionOrderInput struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	CycleID        uuid.UUID
	CustomerID     *uuid.UUID
	Buyer          Buyer
	Ship           Address
	// Locale is the subscription's language; every order of the subscription
	// carries it so the shop letters arrive in that language.
	Locale           string
	Currency         string
	Lines            []SubscriptionLine
	ShippingFeeMinor int64
	// Gift is the plan's gift variant, set only for the FIRST cycle; GiftKeys
	// are the buyer keys that may claim it ("e:<email>" then "p:<E.164>").
	Gift     *uuid.UUID
	GiftKeys []string
	// HoldFor is how long the order holds its goods (spec 73 §5.3: 60 minutes
	// for a token charge, the link's life plus 15 minutes for a link).
	HoldFor time.Duration
	Now     time.Time
}

// SubscriptionOrder is the committed-on-the-caller's-transaction order.
// GiftAdded tells whether the gift line is in it; GiftSkipped says why not
// ("" when there was no gift to give, or one of the GiftSkipped* values).
type SubscriptionOrder struct {
	Order       gen.ShopOrderRow
	Items       []gen.ShopOrderItemRow
	GiftAdded   bool
	GiftSkipped string
}

// Gift outcomes of SubscriptionOrder.GiftSkipped.
const (
	GiftSkippedOutOfStock     = "out_of_stock"
	GiftSkippedAlreadyClaimed = "already_claimed"
	// GiftSkippedClaimFailed: a database error (not a conflict) while
	// recording the gift; it was rolled back and the order goes without it.
	GiftSkippedClaimFailed = "claim_failed"
)

// PlaceSubscriptionOrderTx builds the order of one payment attempt of a
// subscription cycle on the caller's transaction (spec 73 §5.3 A, step 4).
//
// Unlike the storefront checkout it takes NO buyer lock and does not count
// the buyer's pending orders (the buyer did not place it), applies no sale
// and no promo code, and takes the currency and the shipping fee from the
// subscription. Like the checkout it checks the shop and its module on this
// transaction, locks the variants in id order, checks every line against
// what is left and journals the hold (MoveReserve). A refusal is a
// *SubscriptionBlocked and writes nothing.
//
// The gift (first cycle only) is added when its variant has stock and BOTH
// buyer keys could be claimed, inside one SAVEPOINT: a lost claim rolls the
// SAVEPOINT back and the order goes without the gift (spec 73 §3.7).
func (s *Service) PlaceSubscriptionOrderTx(ctx context.Context, tx pgx.Tx, in SubscriptionOrderInput) (SubscriptionOrder, error) {
	if err := s.ready(); err != nil {
		return SubscriptionOrder{}, err
	}
	if in.HoldFor <= 0 {
		return SubscriptionOrder{}, fmt.Errorf("shop: subscription order without a hold duration")
	}
	if in.CycleID == uuid.Nil || in.SubscriptionID == uuid.Nil || len(in.Lines) == 0 || len(in.Lines) > MaxCheckoutLines {
		return SubscriptionOrder{}, fmt.Errorf("shop: subscription order needs a cycle, a subscription and 1-%d lines", MaxCheckoutLines)
	}
	if in.ShippingFeeMinor < 0 {
		return SubscriptionOrder{}, fmt.Errorf("shop: negative shipping fee")
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	q := s.q.WithTx(tx)

	settings, err := q.GetShopSettings(ctx, in.OrgID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !settings.Enabled) {
		return SubscriptionOrder{}, &SubscriptionBlocked{Reason: SubscriptionBlockShopDisabled}
	}
	if err != nil {
		return SubscriptionOrder{}, err
	}
	closed, err := moduleClosed(ctx, q, in.OrgID, now)
	if err != nil {
		return SubscriptionOrder{}, err
	}
	if closed {
		return SubscriptionOrder{}, &SubscriptionBlocked{Reason: SubscriptionBlockModuleClosed}
	}
	if in.Currency == "" || in.Currency != settings.Currency {
		return SubscriptionOrder{}, &SubscriptionBlocked{Reason: SubscriptionBlockCurrencyChanged}
	}

	ids := make([]uuid.UUID, 0, len(in.Lines)+1)
	seen := map[uuid.UUID]bool{}
	for _, l := range in.Lines {
		if l.VariantID == uuid.Nil || l.Qty < 1 || l.Qty > MaxLineQty || l.UnitPriceMinor < 0 || seen[l.VariantID] {
			return SubscriptionOrder{}, fmt.Errorf("shop: invalid subscription line %s", l.VariantID)
		}
		seen[l.VariantID] = true
		ids = append(ids, l.VariantID)
	}
	if in.Gift != nil && !seen[*in.Gift] {
		ids = append(ids, *in.Gift)
	}
	locked, err := q.LockShopVariantsForCheckout(ctx, in.OrgID, ids)
	if err != nil {
		return SubscriptionOrder{}, err
	}
	byID := map[uuid.UUID]gen.ShopCheckoutVariantRow{}
	for _, v := range locked {
		byID[v.ID] = v
	}

	var short []SubscriptionShortage
	lines := make([]gen.ShopOrderItemRow, 0, len(in.Lines)+1)
	var subtotal int64
	needsShipping := false
	for i, l := range in.Lines {
		v, ok := byID[l.VariantID]
		if !ok || v.ProductStatus != ProductActive {
			short = append(short, SubscriptionShortage{VariantID: l.VariantID, Requested: l.Qty, Available: 0})
			continue
		}
		if avail := Available(v.ShopVariantRow); avail >= 0 && l.Qty > avail {
			short = append(short, SubscriptionShortage{VariantID: v.ID, Requested: l.Qty, Available: avail})
			continue
		}
		if l.UnitPriceMinor > (math.MaxInt64-subtotal)/int64(l.Qty) {
			return SubscriptionOrder{}, fmt.Errorf("shop: subscription order total overflows")
		}
		total := l.UnitPriceMinor * int64(l.Qty)
		subtotal += total
		kind := v.ProductKind
		if kind == "" {
			kind = KindPhysical
		}
		if kind == KindPhysical {
			needsShipping = true
		}
		vid := v.ID
		line := gen.ShopOrderItemRow{
			ProductKind: kind,
			VariantID:   &vid, ProductTitle: v.ProductTitle, VariantTitle: v.Title, SKU: v.SKU,
			Qty: int32(l.Qty), UnitPriceMinor: l.UnitPriceMinor, TotalMinor: total, //nolint:gosec // qty <= 99
			Ordinal: int32(i + 1), //nolint:gosec // lines <= 50
		}
		if kind == KindDigital {
			line.MediaID = v.DigitalMediaID
		}
		lines = append(lines, line)
	}
	if len(short) > 0 {
		sort.Slice(short, func(a, b int) bool { return short[a].VariantID.String() < short[b].VariantID.String() })
		return SubscriptionOrder{}, &SubscriptionBlocked{Reason: SubscriptionBlockOutOfStock, Items: short}
	}

	shippingFee, deliveryKind := in.ShippingFeeMinor, "shipping"
	ship := in.Ship
	if ship.Name == "" {
		ship.Name = in.Buyer.Name
	}
	if needsShipping {
		if err := ValidateShippingAddress(ship); err != nil {
			b := &SubscriptionBlocked{Reason: SubscriptionBlockInvalidAddress}
			if se, ok := AsError(err); ok {
				b.Code = se.Code
			}
			return SubscriptionOrder{}, b
		}
	} else {
		shippingFee, deliveryKind, ship = 0, "none", Address{}
	}
	if shippingFee > math.MaxInt64-subtotal {
		return SubscriptionOrder{}, fmt.Errorf("shop: subscription order total overflows")
	}
	total := subtotal + shippingFee

	token, err := NewOrderToken()
	if err != nil {
		return SubscriptionOrder{}, err
	}
	var locale *string
	if in.Locale != "" {
		l := in.Locale
		locale = &l
	}
	expires := now.Add(in.HoldFor)
	o, err := q.InsertSubscriptionShopOrder(ctx, gen.InsertShopOrderParams{
		OrgID: in.OrgID, OrderToken: token,
		BuyerName: in.Buyer.Name, BuyerEmail: in.Buyer.Email, BuyerPhone: in.Buyer.Phone,
		ShipName: ship.Name, ShipAddress1: ship.Address1, ShipAddress2: ship.Address2,
		ShipCity: ship.City, ShipPostal: ship.Postal, ShipCountry: ship.Country,
		DeliveryKind: deliveryKind, Currency: in.Currency,
		Subtotal: subtotal, ShippingFee: shippingFee, Total: total,
		BuyerLocale: locale, ExpiresAt: &expires, CustomerID: in.CustomerID,
	}, in.CycleID)
	if err != nil {
		return SubscriptionOrder{}, err
	}
	for i := range lines {
		lines[i].OrderID = o.ID
		if err := q.InsertSubscriptionShopOrderItem(ctx, lines[i], false); err != nil {
			return SubscriptionOrder{}, err
		}
	}

	out := SubscriptionOrder{Order: o}
	if in.Gift != nil {
		gift, reason, err := s.addSubscriptionGiftTx(ctx, tx, in, o, byID, len(lines)+1)
		if err != nil {
			return SubscriptionOrder{}, err
		}
		if gift != nil {
			lines = append(lines, *gift)
			out.GiftAdded = true
		}
		out.GiftSkipped = reason
	}
	if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveReserve); err != nil {
		return SubscriptionOrder{}, err
	}
	out.Items = lines
	return out, nil
}

// addSubscriptionGiftTx adds the free gift line when the gift has stock left
// after the box (the box's own lines were checked first) and every buyer key
// claims it. The claims and the line share one SAVEPOINT: a key that already
// had a gift rolls everything of the gift back, never the order (AGENTS.md:
// non-critical writes in a money transaction sit behind a SAVEPOINT).
func (s *Service) addSubscriptionGiftTx(ctx context.Context, tx pgx.Tx, in SubscriptionOrderInput, o gen.ShopOrderRow,
	byID map[uuid.UUID]gen.ShopCheckoutVariantRow, ordinal int) (*gen.ShopOrderItemRow, string, error) {
	v, ok := byID[*in.Gift]
	if !ok || v.ProductStatus != ProductActive || len(in.GiftKeys) == 0 {
		return nil, GiftSkippedOutOfStock, nil
	}
	need := 1
	for _, l := range in.Lines {
		if l.VariantID == v.ID {
			need += l.Qty
		}
	}
	if avail := Available(v.ShopVariantRow); avail >= 0 && need > avail {
		return nil, GiftSkippedOutOfStock, nil
	}

	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	spq := gen.New(sp)
	for _, key := range in.GiftKeys {
		won, err := spq.ClaimShopSubscriptionGift(ctx, in.OrgID, key, in.SubscriptionID)
		if err != nil {
			_ = sp.Rollback(ctx)
			s.logger.Warn("shop: subscription gift claim failed and was discarded (non-fatal)",
				"org_id", in.OrgID.String(), "error", err.Error())
			return nil, GiftSkippedClaimFailed, nil
		}
		if !won {
			_ = sp.Rollback(ctx)
			return nil, GiftSkippedAlreadyClaimed, nil
		}
	}
	vid := v.ID
	kind := v.ProductKind
	if kind == "" {
		kind = KindPhysical
	}
	line := gen.ShopOrderItemRow{
		OrderID: o.ID, ProductKind: kind, VariantID: &vid, ProductTitle: v.ProductTitle, VariantTitle: v.Title,
		SKU: v.SKU, Qty: 1, UnitPriceMinor: 0, TotalMinor: 0, Ordinal: int32(ordinal), //nolint:gosec // lines <= 51
	}
	if err := spq.InsertSubscriptionShopOrderItem(ctx, line, true); err != nil {
		_ = sp.Rollback(ctx)
		s.logger.Warn("shop: subscription gift line failed and was discarded (non-fatal)",
			"org_id", in.OrgID.String(), "error", err.Error())
		return nil, GiftSkippedClaimFailed, nil
	}
	if err := sp.Commit(ctx); err != nil {
		return nil, "", err
	}
	return &line, "", nil
}
