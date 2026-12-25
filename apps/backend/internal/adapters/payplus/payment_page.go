package payplus

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// ReadPaymentPage reads the transactions of a payment link
// (PaymentPages/ipn). An approved charge is a paid link; declined attempts
// leave it open. PayPlus answers "not found" for a link nobody paid and for a
// link of another merchant alike: PaymentPageNoPayment.
//
// Implements payments.PaymentPageReader.
func (a *Adapter) ReadPaymentPage(ctx context.Context, providerPaymentID string) (payments.PaymentPageState, error) {
	ref := strings.TrimSpace(providerPaymentID)
	if ref == "" {
		return "", payments.ErrNotAPaymentPage
	}
	txs, err := a.PaymentRequestTransactions(ctx, ref)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && !apiErr.authRefusal() && apiErr.notFound() {
			return payments.PaymentPageNoPayment, nil
		}
		return "", fmt.Errorf("payplus: ReadPaymentPage: %w", err)
	}
	if len(txs) == 0 {
		return payments.PaymentPageNoPayment, nil
	}
	for _, tx := range txs {
		if tx.Approved() && !tx.IsRefund() {
			return payments.PaymentPagePaid, nil
		}
	}
	return payments.PaymentPageOpen, nil
}

var _ payments.PaymentPageReader = (*Adapter)(nil)
