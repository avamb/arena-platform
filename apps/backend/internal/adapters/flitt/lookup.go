package flitt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// LookupHostedPayment reads an order's status by its order_id for the buyer's
// cancel (POST /api/status/order_id).
//
//   - approved: settled, with the event the signed callback would have been. An
//     order already reversed in part goes to an operator. Without an amount or
//     a currency it cannot be compared with the payment: pending.
//   - created, declined, expired, reversed (the whole payment is back with the
//     buyer): unpaid. The order may still take another card.
//   - processing: pending.
//   - anything else is an error, "order not found" too: Flitt has every order
//     arena got a page for, so these keys are another merchant's.
//
// Implements payments.HostedPaymentLookup. It does not make Flitt a provider
// with Capabilities.ReferenceIsPaymentID: its attempts are recorded after the
// page exists, so checkout.payment_recover has nothing to recover.
func (a *Adapter) LookupHostedPayment(ctx context.Context, reference string) (payments.HostedPaymentLookupResult, error) {
	merchantID, err := strconv.ParseInt(a.cfg.MerchantID, 10, 64)
	if err != nil || merchantID <= 0 {
		return payments.HostedPaymentLookupResult{}, errors.New("flitt: LookupHostedPayment: merchant_id is not a number")
	}
	orderID := strings.TrimSpace(reference)
	out, _, err := a.post(ctx, "/status/order_id", map[string]any{"merchant_id": merchantID, "order_id": orderID})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			switch apiErr.Code {
			case errCodeOrderNotFound:
				err = fmt.Errorf("%w: %w", payments.ErrPaymentOrderNotFound, err)
			case errCodeInvalidSignature, errCodeMerchantNotFound:
				err = fmt.Errorf("%w: %w", payments.ErrCredentialRefused, err)
			}
		}
		return payments.HostedPaymentLookupResult{}, fmt.Errorf("flitt: LookupHostedPayment: %w", err)
	}
	r := out.Response
	if got := string(r.OrderID); got != "" && got != orderID {
		return payments.HostedPaymentLookupResult{}, fmt.Errorf("flitt: LookupHostedPayment: asked for order %s, the answer names %q", orderID, truncate(got, 60))
	}
	switch r.OrderStatus {
	case StatusCreated, StatusDeclined, StatusExpired, StatusReversed:
		return payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnpaid}, nil
	case StatusProcessing:
		return payments.HostedPaymentLookupResult{State: payments.HostedPaymentPending}, nil
	case StatusApproved:
	default:
		return payments.HostedPaymentLookupResult{}, fmt.Errorf("flitt: LookupHostedPayment: unknown order_status %q", truncate(r.OrderStatus, 40))
	}
	amount, _ := strconv.ParseInt(string(r.Amount), 10, 64)
	if amount <= 0 || r.Currency == "" {
		return payments.HostedPaymentLookupResult{State: payments.HostedPaymentPending}, nil
	}
	raw, _ := json.Marshal(map[string]any{
		"source": "flitt.status", "order_id": orderID, "order_status": r.OrderStatus, "payment_id": string(r.PaymentID),
	})
	ev := NormalizeCallback(&Callback{
		OrderID: orderID, OrderStatus: r.OrderStatus, PaymentID: string(r.PaymentID),
		Amount: amount, Currency: strings.ToUpper(r.Currency),
	}, raw)
	if back, _ := strconv.ParseInt(string(r.ReversalAmount), 10, 64); back > 0 {
		ev.Kind = payments.EventPaymentManualReview
		ev.FailureCode = "flitt_refunded_before_confirmed"
		ev.FailureMessage = "Flitt reports the order paid and already reversed in part"
	}
	return payments.HostedPaymentLookupResult{State: payments.HostedPaymentSettled, Event: ev}, nil
}

var _ payments.HostedPaymentLookup = (*Adapter)(nil)
