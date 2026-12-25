package flitt

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// ReadPaymentPage reads an order's status by its order_id
// (POST /api/status/order_id).
//
//   - approved: paid.
//   - expired: closed unpaid. reversed: the whole payment already went back to
//     the buyer, nobody waits for tickets.
//   - declined, created, processing: the order stays open for another card
//     (the rule of NormalizeCallback).
//   - "order not found" is an error: Flitt has every order arena got a page
//     for, so these keys are another merchant's.
//
// Implements payments.PaymentPageReader.
func (a *Adapter) ReadPaymentPage(ctx context.Context, providerPaymentID string) (payments.PaymentPageState, error) {
	merchantID, err := strconv.ParseInt(a.cfg.MerchantID, 10, 64)
	if err != nil || merchantID <= 0 {
		return "", errors.New("flitt: ReadPaymentPage: merchant_id is not a number")
	}
	orderID := strings.TrimSpace(providerPaymentID)
	if orderID == "" {
		return "", payments.ErrNotAPaymentPage
	}
	out, _, err := a.post(ctx, "/status/order_id", map[string]any{
		"merchant_id": merchantID,
		"order_id":    orderID,
	})
	if err != nil {
		return "", fmt.Errorf("flitt: ReadPaymentPage: %w", err)
	}
	switch out.Response.OrderStatus {
	case StatusApproved:
		return payments.PaymentPagePaid, nil
	case StatusExpired, StatusReversed:
		return payments.PaymentPageClosedUnpaid, nil
	case StatusDeclined, StatusCreated, StatusProcessing:
		return payments.PaymentPageOpen, nil
	}
	return "", fmt.Errorf("flitt: ReadPaymentPage: unknown order_status %q", truncate(out.Response.OrderStatus, 40))
}

var _ payments.PaymentPageReader = (*Adapter)(nil)
