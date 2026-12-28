package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/customers"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/referral"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/txretry"
)

// CheckoutItem is one line of the buyer's cart.
type CheckoutItem struct {
	VariantID uuid.UUID
	Qty       int
}

// Buyer is who pays.
type Buyer struct {
	Name  string
	Email string
	Phone string
}

// Address is where the goods go. Name empty means the buyer's name.
type Address struct {
	Name     string
	Address1 string
	Address2 string
	City     string
	Postal   string
	Country  string
}

// CheckoutInput is one storefront purchase.
type CheckoutInput struct {
	OrgID        uuid.UUID
	Items        []CheckoutItem
	Buyer        Buyer
	Ship         Address
	DeliveryNote string
	Locale       string
	// AgeConfirmed is the buyer's "I am old enough" tick; required when the
	// shop has an age gate.
	AgeConfirmed bool
	// PromoCode is the personal "Refer a friend" code the buyer typed (spec 52
	// section 3.5) or a one-time code of a promo batch (promo_batch.go), ""
	// for none. The shop takes no ticket promo codes.
	PromoCode string
	// ExpectedSubtotalMinor is the sum of products the buyer confirmed.
	ExpectedSubtotalMinor *int64
	// HoldFor is how long the order holds its goods: the provider's payment
	// window plus a grace, so the hold outlives the hosted page.
	HoldFor time.Duration
	// PaymentReady is the verdict of the payment pre-flight, gathered on the
	// pool BEFORE the transaction (never inside it). A non-nil value refuses
	// a cart with a total above zero before it takes any stock.
	PaymentReady error
	// ChannelID is the sales channel taking the payment, when known; it is
	// only passed on to the customer resolution.
	ChannelID uuid.UUID
	// ClientKeyHash is the salted hash of the buyer's client key (an IPv4
	// address or an IPv6 /64 prefix), "" when unknown. It is stored on the
	// order and caps the live unpaid orders per address (MaxPendingPerClient).
	ClientKeyHash string
	// Attribution is the raw attribution object the storefront sent (utm
	// labels and ad ids of the visit), nil for none. It is cleaned by
	// CleanAttribution and never refuses the order.
	Attribution json.RawMessage
	// BuyerContext is the browser context of the buyer (fbp, fbc, page URL, IP,
	// User-Agent) as conversions.CleanBuyerContext made it, nil for none. It is
	// kept beside the order for the Meta conversion, is personal data and is
	// never logged. TrackingConsent is the buyer's explicit answer to tracking,
	// nil when the storefront sent none.
	BuyerContext    []byte
	TrackingConsent *bool
	// Now is the clock (tests); zero means time.Now().
	Now   time.Time
	topUp *ticketTopUp
}

// MaxPendingPerBuyer is how many orders one buyer e-mail may have waiting
// for payment in one shop at a time; only orders whose hold is still live
// count, so an abandoned page stops counting when its hold ends. The next
// checkout answers 409 shop.too_many_pending (a generic message that does
// not say how many orders that e-mail has) until one is paid or expires.
const MaxPendingPerBuyer = 3

// MaxPendingPerClient is how many orders one client address (IPv4, or IPv6
// /64) may have waiting for payment in one shop at a time, counted in the
// database over orders whose hold is still live. Random e-mail addresses
// defeat MaxPendingPerBuyer; this cap bounds how much stock one client can
// park without paying (audit SA-05). Same answer as the e-mail cap.
const MaxPendingPerClient = 3

// MaxPromoCodeLen is the longest promo code a checkout accepts (the longest
// personal code is 9 characters; the column allows 64).
const MaxPromoCodeLen = 64

// DownloadWindow is how long after payment the files of a digital order can
// be fetched; DownloadsPerLine is how many download links one line may be
// issued. Past either, the route answers 410 shop.download_expired (audit
// SA-34, owner decision 2026-10-30: 30 days and 20 downloads per line).
const (
	DownloadWindow   = 30 * 24 * time.Hour
	DownloadsPerLine = 20
)

// ErrDownloadExpired means the order's download period is over: thirty days
// passed since payment, or every digital line used its downloads. The
// storefront words the explanation; the code is the contract.
var ErrDownloadExpired = newErr(http.StatusGone, "shop.download_expired", "the download period of this order has ended")

// PlacedOrder is the committed order with its lines. Paid is true when the
// order cost nothing and was completed inline.
type PlacedOrder struct {
	Order gen.ShopOrderRow
	Items []gen.ShopOrderItemRow
	Paid  bool
}

// normalizeCheckout validates the input and merges repeated variants.
func normalizeCheckout(in *CheckoutInput) error {
	if in.ExpectedSubtotalMinor != nil && *in.ExpectedSubtotalMinor < 0 {
		return invalid("shop.invalid_subtotal", "Send a non-negative subtotal for the products.")
	}
	if len(in.Items) == 0 || len(in.Items) > MaxCheckoutLines {
		return invalid("shop.invalid_items", "the cart must hold between 1 and 50 lines")
	}
	merged := map[uuid.UUID]int{}
	var order []uuid.UUID
	for _, it := range in.Items {
		if it.VariantID == uuid.Nil || it.Qty < 1 || it.Qty > MaxLineQty {
			return invalid("shop.invalid_items", "every line needs a variant_id and a qty between 1 and 99")
		}
		if _, ok := merged[it.VariantID]; !ok {
			order = append(order, it.VariantID)
		}
		merged[it.VariantID] += it.Qty
		if merged[it.VariantID] > MaxLineQty {
			return invalid("shop.invalid_items", "at most 99 of one variant per order")
		}
	}
	in.Items = make([]CheckoutItem, 0, len(order))
	for _, id := range order {
		in.Items = append(in.Items, CheckoutItem{VariantID: id, Qty: merged[id]})
	}

	b := &in.Buyer
	b.Name, b.Email, b.Phone = strings.TrimSpace(b.Name), strings.TrimSpace(b.Email), strings.TrimSpace(b.Phone)
	if (b.Name == "" && in.topUp == nil) || !textOK(b.Name, MaxShortTextLen) {
		return invalid("shop.invalid_buyer", "buyer.name is required and limited to 200 characters")
	}
	if !ValidEmail(b.Email) {
		return invalid("shop.invalid_buyer", "buyer.email is not a valid e-mail address")
	}
	if !textOK(b.Phone, MaxPhoneLen) {
		return invalid("shop.invalid_buyer", "buyer.phone is limited to 50 characters")
	}

	a := &in.Ship
	a.Name, a.Address1, a.Address2 = strings.TrimSpace(a.Name), strings.TrimSpace(a.Address1), strings.TrimSpace(a.Address2)
	a.City, a.Postal = strings.TrimSpace(a.City), strings.TrimSpace(a.Postal)
	a.Country = strings.ToUpper(strings.TrimSpace(a.Country))
	if a.Name == "" {
		a.Name = b.Name
	}
	if a.Country != "" && !ValidCountry(a.Country) {
		return invalid("shop.invalid_address", "ship.country must be a two-letter country code")
	}
	if !textOK(a.Name, MaxShortTextLen) || !textOK(a.Address1, MaxAddressLen) || !textOK(a.Address2, MaxAddressLen) ||
		!textOK(a.City, MaxCityLen) || !textOK(a.Postal, MaxPostalLen) {
		return invalid("shop.invalid_address", "an address field is too long")
	}
	in.DeliveryNote = strings.TrimSpace(in.DeliveryNote)
	if !textOK(in.DeliveryNote, MaxNoteLen) {
		return invalid("shop.text_too_long", "delivery_note is limited to 2000 characters")
	}
	in.PromoCode = strings.TrimSpace(in.PromoCode)
	if utf8.RuneCountInString(in.PromoCode) > MaxPromoCodeLen {
		return newErr(http.StatusUnprocessableEntity, referral.ShopPromoNotApplicable, "this promo code does not apply here")
	}
	in.Locale = strings.ToLower(strings.TrimSpace(in.Locale))
	if len(in.Locale) > 2 {
		in.Locale = in.Locale[:2]
	}
	if in.HoldFor <= 0 {
		return fmt.Errorf("shop: checkout without a hold duration")
	}
	return nil
}

// requireShipping refuses a cart with physical goods and no full address: a
// street, a city, a country and a postal code that fits the country.
func requireShipping(a Address) error {
	if a.Address1 == "" || a.City == "" || !ValidCountry(a.Country) {
		return invalid("shop.invalid_address", "ship.address1, ship.city and a two-letter ship.country are required")
	}
	return validatePostal(a.Country, a.Postal)
}

// Postal code limits. Israel moved to 7-digit codes in 2013; every other
// country just has to give something plausible (3-12 characters, which covers
// Ireland's Eircode, the UK, Canada and the 4-6 digit codes of the rest).
const (
	israelPostalDigits = 7
	minPostalLen       = 3
	maxShippingPostal  = 12
)

var israelPostalPattern = regexp.MustCompile(`^[0-9]{7}$`)

// validatePostal checks the postal code of a shipping address. Empty is 422
// shop.postal_required; a code that does not fit the country is 422
// shop.invalid_postal. The caller trims the value.
func validatePostal(country, postal string) error {
	if postal == "" {
		return invalid("shop.postal_required", "ship.postal is required when the order is shipped")
	}
	if country == "IL" {
		if !israelPostalPattern.MatchString(postal) {
			return invalid("shop.invalid_postal", fmt.Sprintf("ship.postal must be exactly %d digits for Israel", israelPostalDigits))
		}
		return nil
	}
	if n := utf8.RuneCountInString(postal); n < minPostalLen || n > maxShippingPostal {
		return invalid("shop.invalid_postal", fmt.Sprintf("ship.postal must be %d-%d characters", minPostalLen, maxShippingPostal))
	}
	return nil
}

// shortage is one line the shelf cannot serve.
type shortage struct {
	VariantID uuid.UUID `json:"variant_id"`
	Requested int       `json:"requested"`
	Available int       `json:"available"`
}

type checkoutPrice struct {
	VariantID         uuid.UUID `json:"variant_id"`
	PriceMinor        int64     `json:"price_minor"`
	RegularPriceMinor int64     `json:"regular_price_minor"`
}

// Available is what a variant can still sell: unlimited (-1) when it does not
// track stock, else stock minus what pending orders hold, never below 0.
func Available(v gen.ShopVariantRow) int {
	if !v.TrackStock {
		return -1
	}
	a := int(v.Stock) - int(v.Held)
	if a < 0 {
		return 0
	}
	return a
}

// PlaceOrder creates the order and holds its goods in one transaction: the
// variants are locked in id order, every line is checked against what is
// left, and a shortage refuses the whole cart with 409 shop.out_of_stock
// (Details["items"] lists each short line). A cart with a total above zero
// is refused with in.PaymentReady when the pre-flight failed, before any
// stock is held. A free cart is completed inline (status paid).
func (s *Service) PlaceOrder(ctx context.Context, in CheckoutInput) (PlacedOrder, error) {
	if err := s.ready(); err != nil {
		return PlacedOrder{}, err
	}
	if in.topUp == nil {
		if err := normalizeCheckout(&in); err != nil {
			return PlacedOrder{}, err
		}
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	token, err := NewOrderToken()
	if err != nil {
		return PlacedOrder{}, err
	}

	// A deadlock or serialization failure that survives the id-ordered
	// locks restarts the whole transaction (txretry), never a 500.
	var placed PlacedOrder
	err = txretry.Do(ctx, txretry.DefaultAttempts, func() error {
		return s.inTx(ctx, func(tx pgx.Tx, q *gen.Queries) error {
			return s.placeOrderTx(ctx, tx, q, in, token, now, &placed)
		})
	})
	if err != nil {
		return PlacedOrder{}, err
	}
	return placed, nil
}

// placeOrderTx is one attempt of PlaceOrder on tx.
func (s *Service) placeOrderTx(ctx context.Context, tx pgx.Tx, q *gen.Queries, in CheckoutInput, token string, now time.Time, out *PlacedOrder) error {
	var placed PlacedOrder
	err := func() error {
		var ticketOrderID, pickupSessionID *uuid.UUID
		origin := ""
		if in.topUp != nil {
			order, err := lockTopUpOrder(ctx, q, *in.topUp)
			if err != nil {
				return err
			}
			ticketOrderID, pickupSessionID, origin = &order.ID, &order.SessionID, "ticket_topup"
			in.Buyer = Buyer{Name: order.Name, Email: order.Email, Phone: order.Phone}
			in.Locale = order.Locale
			if err := normalizeCheckout(&in); err != nil {
				return err
			}
		}
		settings, err := q.GetShopSettings(ctx, in.OrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrShopNotFound
		}
		if err != nil {
			return err
		}
		if !settings.Enabled {
			return ErrShopNotFound
		}
		// The module is checked on this transaction: a shop switched off
		// today takes no new order, whatever enabled says (spec 61 4.2).
		closed, err := moduleClosed(ctx, q, in.OrgID, now)
		if err != nil {
			return err
		}
		if closed {
			return ErrShopNotFound
		}
		if settings.AgeGateMinAge != nil && !in.AgeConfirmed {
			return invalid("shop.age_confirmation_required",
				fmt.Sprintf("confirm that you are at least %d years old to buy here", *settings.AgeGateMinAge))
		}
		if limit := int(settings.MaxLineQty); limit > 0 {
			for _, it := range in.Items {
				if it.Qty > limit {
					e := invalid("shop.invalid_items", fmt.Sprintf("at most %d of one item per order", limit))
					e.Details = map[string]any{"max_line_qty": limit, "variant_id": it.VariantID.String()}
					return e
				}
			}
		}
		if err := q.LockShopBuyer(ctx, in.OrgID, in.Buyer.Email); err != nil {
			return err
		}
		pending, err := q.CountLivePendingShopOrders(ctx, in.OrgID, in.Buyer.Email)
		if err != nil {
			return err
		}
		if pending >= MaxPendingPerBuyer {
			return newErr(http.StatusConflict, "shop.too_many_pending",
				"too many orders for this e-mail are waiting for payment here; finish one or try again in half an hour")
		}

		if in.ClientKeyHash != "" {
			if err := q.LockShopBuyer(ctx, in.OrgID, "ip:"+in.ClientKeyHash); err != nil {
				return err
			}
			byClient, err := q.CountLivePendingShopOrdersByIP(ctx, in.OrgID, in.ClientKeyHash)
			if err != nil {
				return err
			}
			if byClient >= MaxPendingPerClient {
				return newErr(http.StatusConflict, "shop.too_many_pending",
					"too many orders from this address are waiting for payment here; finish one or try again in half an hour")
			}
		}

		ids := make([]uuid.UUID, len(in.Items))
		for i, it := range in.Items {
			ids[i] = it.VariantID
		}
		locked, err := q.LockShopVariantsForCheckout(ctx, in.OrgID, ids)
		if err != nil {
			return err
		}
		if ticketOrderID != nil {
			if err := checkTopUpItems(ctx, q, in.OrgID, *ticketOrderID, ids, in.Items); err != nil {
				return err
			}
		}
		pricing, err := salePricing(ctx, tx, in.OrgID, false)
		if err != nil {
			return err
		}
		byID := map[uuid.UUID]gen.ShopCheckoutVariantRow{}
		for _, v := range locked {
			byID[v.ID] = v
		}

		var short []shortage
		lines := make([]gen.ShopOrderItemRow, 0, len(in.Items))
		prices := make([]checkoutPrice, 0, len(in.Items))
		// regular is the same goods at their regular price (no sale): a
		// one-time code is weighed against the sale on it (promo_batch.go).
		var subtotal, regular int64
		needsShipping := false
		for i, it := range in.Items {
			v, ok := byID[it.VariantID]
			if !ok || v.ProductStatus != ProductActive {
				e := invalid("shop.invalid_item", "a product in the cart is no longer sold, remove it and try again")
				e.Details = map[string]any{"variant_id": it.VariantID.String()}
				return e
			}
			if avail := Available(v.ShopVariantRow); avail >= 0 && it.Qty > avail {
				short = append(short, shortage{VariantID: v.ID, Requested: it.Qty, Available: avail})
				continue
			}
			vid := v.ID
			price := PriceAt(v.ShopVariantRow, pricing.Sales, pricing.ServerNow)
			prices = append(prices, checkoutPrice{VariantID: vid, PriceMinor: price.PriceMinor, RegularPriceMinor: v.PriceMinor})
			if price.PriceMinor > (math.MaxInt64-subtotal)/int64(it.Qty) {
				return invalid("shop.invalid_items", "The cart total is too large.")
			}
			if v.PriceMinor > (math.MaxInt64-regular)/int64(it.Qty) {
				return invalid("shop.invalid_items", "The cart total is too large.")
			}
			total := price.PriceMinor * int64(it.Qty)
			subtotal += total
			regular += v.PriceMinor * int64(it.Qty)
			kind := v.ProductKind
			if kind == "" {
				kind = KindPhysical
			}
			if kind == KindPhysical {
				needsShipping = true
			}
			lines = append(lines, gen.ShopOrderItemRow{
				ProductKind: kind,
				VariantID:   &vid, ProductTitle: v.ProductTitle, VariantTitle: v.Title, SKU: v.SKU,
				Qty: int32(it.Qty), UnitPriceMinor: price.PriceMinor, TotalMinor: total, //nolint:gosec // qty <= 99
				Ordinal: int32(i + 1), //nolint:gosec // lines <= 50
			})
			if price.Sale != nil {
				lines[len(lines)-1].ListPriceMinor = &v.PriceMinor
				lines[len(lines)-1].SaleID = &price.Sale.ID
			}
			if kind == KindDigital {
				// The file the buyer pays for, fixed now: a later swap of the
				// product's file never changes what this order downloads.
				lines[len(lines)-1].MediaID = v.DigitalMediaID
			}
		}
		if len(short) > 0 {
			sort.Slice(short, func(a, b int) bool { return short[a].VariantID.String() < short[b].VariantID.String() })
			e := newErr(http.StatusConflict, "shop.out_of_stock", "some items are not available in the quantity requested")
			e.Details = map[string]any{"items": short}
			return e
		}
		if in.ExpectedSubtotalMinor != nil && *in.ExpectedSubtotalMinor != subtotal {
			e := newErr(http.StatusConflict, "shop.price_changed", "Product prices changed. Review the new subtotal and try again.")
			e.Details = map[string]any{"items": prices, "subtotal_minor": subtotal}
			return e
		}
		// Only physical goods travel: a cart of digital goods and services
		// takes no address and pays no shipping.
		shippingFee, deliveryKind := settings.ShippingFeeMinor, "shipping"
		if ticketOrderID != nil {
			shippingFee, deliveryKind = 0, "pickup"
			in.Ship = Address{}
		} else if needsShipping {
			if err := requireShipping(in.Ship); err != nil {
				return err
			}
		} else {
			shippingFee, deliveryKind = 0, "none"
			in.Ship = Address{}
		}
		var discount int64
		var promoID *uuid.UUID
		var batchCodeID *uuid.UUID
		if in.PromoCode != "" {
			// A personal "Refer a friend" code first, then a one-time code of
			// a promo batch (promo_batch.go); one code per order either way.
			promo, refusal, err := referral.CheckShopPromo(ctx, q, in.OrgID, in.PromoCode, subtotal, in.Buyer.Email, in.Buyer.Phone, now)
			if err != nil {
				return err
			}
			switch {
			case refusal == "":
				discount, promoID = promo.Discount, &promo.PromoCodeID
			case refusal == referral.ShopPromoNotApplicable && in.topUp == nil:
				bp, batchRefusal, err := checkBatchPromoTx(ctx, tx, in.OrgID, in.PromoCode, subtotal, regular)
				if err != nil {
					return err
				}
				if batchRefusal == PromoCodeBelowMinimum {
					return promoBelowMinimum(bp.MinAfter)
				}
				if batchRefusal != "" {
					return promoRefusal(batchRefusal)
				}
				discount, batchCodeID = bp.Discount, &bp.CodeID
			default:
				return promoRefusal(refusal)
			}
		}
		if shippingFee > math.MaxInt64-(subtotal-discount) {
			return invalid("shop.invalid_items", "The cart total is too large.")
		}
		total := subtotal - discount + shippingFee
		if total > 0 && in.PaymentReady != nil {
			return in.PaymentReady
		}

		var locale *string
		if in.Locale != "" {
			locale = &in.Locale
		}
		customerID := s.resolveCustomerTx(ctx, tx, in, now)
		expires := now.Add(in.HoldFor)
		var ipHash *string
		if in.ClientKeyHash != "" {
			ipHash = &in.ClientKeyHash
		}
		o, err := q.InsertShopOrder(ctx, gen.InsertShopOrderParams{
			OrgID: in.OrgID, OrderToken: token,
			BuyerName: in.Buyer.Name, BuyerEmail: in.Buyer.Email, BuyerPhone: in.Buyer.Phone,
			ShipName: in.Ship.Name, ShipAddress1: in.Ship.Address1, ShipAddress2: in.Ship.Address2,
			ShipCity: in.Ship.City, ShipPostal: in.Ship.Postal, ShipCountry: in.Ship.Country,
			DeliveryKind: deliveryKind, DeliveryNote: in.DeliveryNote, Currency: settings.Currency,
			Subtotal: subtotal, Discount: discount, ShippingFee: shippingFee, Total: total,
			BuyerLocale: locale, ExpiresAt: &expires, CustomerID: customerID, BuyerIPHash: ipHash,
			PromoCodeID: promoID, Origin: origin, TicketOrderID: ticketOrderID, PickupSessionID: pickupSessionID,
			Attribution: CleanAttribution(in.Attribution, now),
		})
		if err != nil {
			return err
		}
		for i := range lines {
			lines[i].OrderID = o.ID
			if err := q.InsertShopOrderItem(ctx, lines[i]); err != nil {
				return err
			}
		}
		if err := q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveReserve); err != nil {
			return err
		}
		if batchCodeID != nil {
			if err := reserveBatchPromoTx(ctx, tx, *batchCodeID, o.ID, o.OrgID); err != nil {
				return err
			}
		}
		if in.topUp == nil {
			s.storeBuyerContextTx(ctx, tx, o.ID, in)
		}
		placed = PlacedOrder{Order: o, Items: lines}
		if total == 0 {
			paid, err := s.markPaidTx(ctx, tx, q, o, map[string]any{"free_order": true})
			if err != nil {
				return err
			}
			placed.Order, placed.Paid = paid, true
		}
		return nil
	}()
	if err != nil {
		return err
	}
	*out = placed
	return nil
}

// promoRefusal is the 422 answer of a personal code the shop cannot take.
func promoRefusal(code string) *Error {
	msg := "this promo code does not apply here"
	switch code {
	case referral.ShopPromoOwn:
		msg = "a personal code cannot be used by the person it was issued to"
	case referral.ShopPromoNotActive:
		msg = "this promo code is not active any more"
	case referral.ShopPromoExhausted:
		msg = "this promo code has been used up"
	case PromoCodeUsedUp:
		msg = "this promo code has already been used"
	case PromoCodeInUse:
		msg = "an order waiting for its payment holds this promo code, finish that payment or try again after it expires"
	case PromoCodeNotBetterThanSale:
		msg = "The sale price already gives you a bigger discount than this promo code. Only one discount applies, so the code is not used and stays valid. Remove the code to pay the sale price."
	}
	return newErr(http.StatusUnprocessableEntity, code, msg)
}

// resolveCustomerTx finds or creates the buyer's customer (e-mail and phone
// identities) and links it to the organization, inside a SAVEPOINT of the
// checkout transaction: a failure is logged and discarded, never fails the
// order (AGENTS.md: best-effort writes inside a money transaction).
func (s *Service) resolveCustomerTx(ctx context.Context, tx pgx.Tx, in CheckoutInput, now time.Time) *uuid.UUID {
	sp, err := tx.Begin(ctx)
	if err != nil {
		s.logger.Warn("shop: customer resolution skipped, no savepoint", "error", err.Error())
		return nil
	}
	var id uuid.UUID
	err = func() error {
		store := customers.NewStoreFromQueries(gen.New(sp))
		res, err := customers.Resolve(ctx, store, customers.ResolveInput{
			Email: in.Buyer.Email, Phone: in.Buyer.Phone, Name: in.Buyer.Name,
			ChannelID: in.ChannelID, DefaultRegion: in.Ship.Country, Locale: in.Locale, Now: now.UTC(),
		})
		if err != nil {
			return fmt.Errorf("resolve customer: %w", err)
		}
		id = res.Customer.ID
		return customers.LinkOrg(ctx, store, id, in.OrgID, "order")
	}()
	if err != nil {
		_ = sp.Rollback(ctx)
		s.logger.Warn("shop: customer resolution failed and was discarded (non-fatal)", "org_id", in.OrgID.String(), "error", err.Error())
		return nil
	}
	if err := sp.Commit(ctx); err != nil {
		s.logger.Warn("shop: customer resolution savepoint did not commit (non-fatal)", "error", err.Error())
		return nil
	}
	return &id
}

// storeBuyerContextTx keeps the buyer's browser context beside the order,
// inside a SAVEPOINT of the checkout transaction: a failure is logged (never
// with the context) and discarded, a purchase does not fail over tracking.
func (s *Service) storeBuyerContextTx(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, in CheckoutInput) {
	if len(in.BuyerContext) == 0 {
		return
	}
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		_, err := sp.Exec(ctx, `
			INSERT INTO shop_order_buyer_contexts (order_id, context, tracking_consent)
			VALUES ($1, $2::jsonb, $3)`, orderID, string(in.BuyerContext), in.TrackingConsent)
		return err
	})
	if err != nil {
		s.logger.Warn("shop: buyer context not stored (non-fatal)", "order_id", orderID.String(), "error", err.Error())
	}
}

// HostedPayment is what the provider answered for an order's hosted page.
type HostedPayment struct {
	Provider          string
	ProviderPaymentID string
	URL               string
	// Config is the payment configuration the page was created with.
	Config gen.PaymentConfigRef
}

// AttachPayment records the payment intent of a hosted page and links the
// order to it, in one transaction. Until it commits a webhook for the page
// cannot find the payment, so the caller must not hand the buyer the URL
// before it returns nil.
func (s *Service) AttachPayment(ctx context.Context, o gen.ShopOrderRow, p HostedPayment) (gen.PaymentIntentRow, error) {
	var pi gen.PaymentIntentRow
	err := s.inTx(ctx, func(_ pgx.Tx, q *gen.Queries) error {
		var err error
		pi, err = q.InsertHostedPaymentIntent(ctx, nil, o.OrgID, p.Provider, p.ProviderPaymentID, o.Total, o.Currency, p.URL, p.Config)
		if err != nil {
			return err
		}
		return q.SetShopOrderPayment(ctx, o.ID, pi.ID, p.Provider)
	})
	return pi, err
}

// AbandonOrder ends a pending order whose payment page could not be started:
// it expires at once and its goods go back on sale.
func (s *Service) AbandonOrder(ctx context.Context, orderID, orgID uuid.UUID) error {
	return s.inTx(ctx, func(_ pgx.Tx, q *gen.Queries) error {
		o, err := q.GetShopOrderForUpdate(ctx, orderID, orgID)
		if err != nil {
			return err
		}
		if o.Status != StatusPendingPayment {
			return nil
		}
		if _, err := q.SetShopOrderStatus(ctx, o.ID, StatusExpired, nil, []byte(`{"abandoned":"payment_start_failed"}`)); err != nil {
			return err
		}
		if err := q.LockShopOrderVariants(ctx, o.ID); err != nil {
			return err
		}
		return q.JournalShopOrderHold(ctx, o.ID, o.OrgID, MoveRelease)
	})
}

// Download is one digital line of a paid order and the file it sold.
type Download struct {
	OrderID      uuid.UUID
	ItemID       uuid.UUID
	ProductTitle string
	VariantTitle string
	MediaID      uuid.UUID
}

// Downloads lists the files a buyer bought, by order token: only for an
// order whose payment went through (paid, shipped or partially refunded),
// only its digital lines, and each line's own file as it was when bought
// (shop_order_items.media_id). Any other order answers ErrOrderNotFound, so
// an unpaid order cannot be told from a missing one.
//
// The period is bounded (audit SA-34): thirty days after payment
// (DownloadWindow) and DownloadsPerLine downloads per line. Past the window, or
// when every digital line used its downloads, the answer is ErrDownloadExpired.
// A line that used its downloads is left out while others still have some.
// The list counts nothing and signs nothing (SB-05): looking at the order page
// or refreshing the links is not a download. A download is counted when the
// file is actually served, by Download and ConsumeDownload.
func (s *Service) Downloads(ctx context.Context, token string) ([]Download, time.Time, error) {
	v, rows, until, err := s.downloadRows(ctx, token)
	if err != nil {
		return nil, time.Time{}, err
	}
	out := make([]Download, 0, len(rows))
	exhausted := 0
	for _, r := range rows {
		if r.MediaID == nil {
			continue
		}
		if r.DownloadCount >= DownloadsPerLine {
			exhausted++
			continue
		}
		out = append(out, Download{OrderID: v.ID, ItemID: r.ItemID, ProductTitle: r.ProductTitle,
			VariantTitle: r.VariantTitle, MediaID: *r.MediaID})
	}
	if len(out) == 0 && exhausted > 0 {
		return nil, time.Time{}, ErrDownloadExpired
	}
	return out, until, nil
}

// DownloadOf is the one line itemID of the order the token names, as it is
// offered for download right now: same checks as Downloads. A line that is not
// a digital line of the order, or has no file, is ErrOrderNotFound; one that
// used its DownloadsPerLine downloads is ErrDownloadExpired. It counts nothing:
// the caller signs the file's URL first and then calls ConsumeDownload.
func (s *Service) DownloadOf(ctx context.Context, token string, itemID uuid.UUID) (Download, error) {
	v, rows, _, err := s.downloadRows(ctx, token)
	if err != nil {
		return Download{}, err
	}
	for _, r := range rows {
		if r.ItemID != itemID || r.MediaID == nil {
			continue
		}
		if r.DownloadCount >= DownloadsPerLine {
			return Download{}, ErrDownloadExpired
		}
		return Download{OrderID: v.ID, ItemID: r.ItemID, ProductTitle: r.ProductTitle,
			VariantTitle: r.VariantTitle, MediaID: *r.MediaID}, nil
	}
	return Download{}, ErrOrderNotFound
}

// downloadRows loads the order of a token and its digital lines, enforcing
// the payment status and the download window. until is the end of the window.
func (s *Service) downloadRows(ctx context.Context, token string) (OrderView, []gen.ShopOrderDownload, time.Time, error) {
	v, err := s.OrderByToken(ctx, token)
	if err != nil {
		return OrderView{}, nil, time.Time{}, err
	}
	switch v.Status {
	case StatusPaid, StatusShipped, StatusPartiallyRefunded:
	default:
		return OrderView{}, nil, time.Time{}, ErrOrderNotFound
	}
	paidAt := v.CreatedAt
	if v.PaidAt != nil {
		paidAt = *v.PaidAt
	}
	rows, err := s.q.ListShopOrderDownloads(ctx, v.ID)
	if err != nil {
		return OrderView{}, nil, time.Time{}, err
	}
	until := paidAt.Add(DownloadWindow)
	if len(rows) > 0 && time.Now().After(until) {
		return OrderView{}, nil, time.Time{}, ErrDownloadExpired
	}
	return v, rows, until, nil
}

// ConsumeDownload counts one download on a line, atomically; false when the
// line used its DownloadsPerLine downloads in the meantime. Call it only when
// the file is about to be served.
func (s *Service) ConsumeDownload(ctx context.Context, d Download) (bool, error) {
	if err := s.ready(); err != nil {
		return false, err
	}
	return s.q.ConsumeShopOrderDownload(ctx, d.ItemID, d.OrderID, DownloadsPerLine)
}

// OrderByToken reads the order a buyer holds the token of, with its lines and
// payment page.
func (s *Service) OrderByToken(ctx context.Context, token string) (OrderView, error) {
	if err := s.ready(); err != nil {
		return OrderView{}, err
	}
	token = strings.TrimSpace(token)
	if len(token) != 64 {
		return OrderView{}, ErrOrderNotFound
	}
	o, err := s.q.GetShopOrderByToken(ctx, token)
	if errors.Is(err, pgx.ErrNoRows) {
		return OrderView{}, ErrOrderNotFound
	}
	if err != nil {
		return OrderView{}, err
	}
	return s.view(ctx, s.q, o)
}
