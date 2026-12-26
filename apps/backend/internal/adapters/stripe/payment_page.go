package stripe

import (
	"context"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// ReadPaymentPage reads a Checkout Session and judges its money. The session's
// own payment_status decides: `complete` alone also covers a delayed payment
// method whose money has not arrived.
//
// Implements payments.PaymentPageReader.
func (a *Adapter) ReadPaymentPage(ctx context.Context, providerPaymentID string) (payments.PaymentPage, error) {
	if !strings.HasPrefix(strings.TrimSpace(providerPaymentID), "cs_") {
		return payments.PaymentPage{}, payments.ErrNotAPaymentPage
	}
	cs, err := a.ReadCheckoutSessionPayment(ctx, providerPaymentID)
	if err != nil {
		return payments.PaymentPage{}, err
	}
	switch {
	case cs.Settlement == payments.SessionSettlementPaid:
		return payments.PaymentPage{State: payments.PaymentPagePaid, ChargeRef: cs.PaymentID, AmountMinor: cs.AmountMinor, Currency: cs.Currency}, nil
	case cs.Status == payments.EmbeddedSessionExpired,
		cs.Settlement == payments.SessionSettlementNotRequired:
		return payments.PaymentPage{State: payments.PaymentPageClosedUnpaid}, nil
	}
	return payments.PaymentPage{State: payments.PaymentPageOpen}, nil
}

var _ payments.PaymentPageReader = (*Adapter)(nil)
