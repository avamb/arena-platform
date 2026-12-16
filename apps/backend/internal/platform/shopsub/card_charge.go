package shopsub

// card_charge.go — the one place a saved card is charged (spec 73 §5.3, the
// call after step B). The token is opened from its sealed column here and
// handed straight to the provider module; it never leaves this function in
// the clear (tests/staticanalysis TestNoAllPayTokenOutsideAllowedFiles
// allows the token only in shopsub/card*.go).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// errCardUnreadable: the saved card's sealed token could not be opened (a
// key rotated away, a damaged row). Nothing was sent; the card cannot be
// charged until it is replaced.
var errCardUnreadable = errors.New("shopsub: the saved card cannot be opened")

// errNoCharger: no card-charging module. Nothing was sent.
var errNoCharger = errors.New("shopsub: no card-charging module")

// cardChargeRequest is one charge of a saved card for a permitted attempt.
type cardChargeRequest struct {
	Charge gen.ShopSubscriptionChargeRow
	Card   gen.ShopSubscriptionCardRow
	Order  gen.ShopOrderRow
	Items  []gen.ShopOrderItemRow
	// ProductName labels the receipt when the lines do not add up.
	ProductName string
	CallbackURL string
	// NotAfter is the permit's deadline (less a safety margin): at or after
	// it nothing is sent.
	NotAfter time.Time
}

// chargeSavedCard charges the card of a permitted attempt once. The error is
// payments.ErrTokenChargeNotSent (wrapped) when nothing left the process;
// every answer, and every missing answer, is a TokenChargeResult.
func chargeSavedCard(ctx context.Context, vault *CardVault, charger payments.TokenCharger, req cardChargeRequest) (payments.TokenChargeResult, error) {
	if charger == nil {
		return payments.TokenChargeResult{}, fmt.Errorf("%w: %w", payments.ErrTokenChargeNotSent, errNoCharger)
	}
	token, err := vault.Open(req.Card)
	if err == nil && strings.TrimSpace(token.Reveal()) == "" {
		err = errors.New("the opened card token is empty")
	}
	if err != nil {
		return payments.TokenChargeResult{}, fmt.Errorf("%w: %w", payments.ErrTokenChargeNotSent, errCardUnreadable)
	}
	return charger.ChargeToken(ctx, payments.TokenChargeRequest{
		OrderRef:      req.Charge.ID.String(),
		Token:         token,
		Amount:        req.Order.Total,
		Currency:      req.Order.Currency,
		ProductName:   req.ProductName,
		Lines:         chargeLines(req.Order, req.Items),
		CallbackURL:   req.CallbackURL,
		CustomerEmail: req.Order.BuyerEmail, CustomerName: req.Order.BuyerName, CustomerPhone: req.Order.BuyerPhone,
		Locale:   derefString(req.Order.BuyerLocale),
		NotAfter: req.NotAfter,
	})
}

// chargeLines are the receipt lines of an attempt's order: every priced
// line and the delivery fee. The module falls back to one line named
// ProductName when they do not add up to the total.
func chargeLines(o gen.ShopOrderRow, items []gen.ShopOrderItemRow) []payments.HostedCheckoutLine {
	var out []payments.HostedCheckoutLine
	for _, it := range items {
		if it.TotalMinor <= 0 {
			continue
		}
		name := strings.TrimSpace(it.ProductTitle)
		if v := strings.TrimSpace(it.VariantTitle); v != "" && v != name {
			name += " - " + v
		}
		out = append(out, payments.HostedCheckoutLine{Name: name, Amount: it.TotalMinor, Quantity: it.Qty})
	}
	if o.ShippingFee > 0 {
		out = append(out, payments.HostedCheckoutLine{Name: "Delivery", Amount: o.ShippingFee})
	}
	return out
}
