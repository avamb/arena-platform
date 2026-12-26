package payplus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// LookupHostedPayment reads the transactions of a payment link for the buyer's
// cancel (PaymentPages/ipn).
//
//   - An approved charge: settled, with the event the signed callback would
//     have been. A link that also shows a refund goes to an operator. A charge
//     without an amount or a currency, and an approved transaction that is not
//     a charge (a reservation), are pending.
//   - Declined attempts only, no transaction, or "not found": unpaid. PayPlus
//     answers "not found" for a link of another merchant too, so the last two
//     carry NotFound: the caller must ask with the configuration the link was
//     created with, unchanged since.
//   - An answer with data but no transaction arena can read is an error.
//
// Implements payments.HostedPaymentLookup.
func (a *Adapter) LookupHostedPayment(ctx context.Context, reference string) (payments.HostedPaymentLookupResult, error) {
	ref := strings.TrimSpace(reference)
	if ref == "" {
		return payments.HostedPaymentLookupResult{}, errors.New("payplus: LookupHostedPayment: no payment link id")
	}
	unpaid := payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnpaid}
	notFound := payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnpaid, NotFound: true}
	pending := payments.HostedPaymentLookupResult{State: payments.HostedPaymentPending}
	env, err := a.call(ctx, http.MethodPost, "PaymentPages/ipn", map[string]any{"payment_request_uid": ref})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && !apiErr.authRefusal() && apiErr.notFound() {
			return notFound, nil
		}
		if apiErr != nil && apiErr.authRefusal() {
			err = fmt.Errorf("%w: %w", payments.ErrCredentialRefused, err)
		}
		return payments.HostedPaymentLookupResult{}, fmt.Errorf("payplus: LookupHostedPayment: %w", err)
	}
	txs := transactionsFromData(env.Data)
	if len(txs) == 0 {
		// A plain "success" without a word about transactions is an answer
		// only when it says so itself: an empty list, object or null.
		switch string(bytes.TrimSpace(env.Data)) {
		case "[]", "{}", "null":
			return notFound, nil
		}
		return payments.HostedPaymentLookupResult{}, errors.New("payplus: LookupHostedPayment: no transactions arena can read in the answer")
	}
	var charge *Transaction
	refunded, reserved := false, false
	for i, tx := range txs {
		switch kind := strings.ToLower(tx.Type); {
		case !tx.Approved():
		case tx.IsRefund():
			refunded = true
		case kind != "" && kind != "charge":
			reserved = true
		case charge == nil:
			charge = &txs[i]
		}
	}
	switch {
	case charge == nil && (reserved || refunded):
		return pending, nil
	case charge == nil:
		return unpaid, nil
	case charge.AmountMinor <= 0 || charge.Currency == "":
		return pending, nil
	}
	tx := *charge
	tx.PaymentRequestUID = ref
	raw, _ := json.Marshal(map[string]any{
		"source": "payplus.ipn", "payment_request_uid": ref, "transaction_uid": tx.UID, "status_code": tx.StatusCode,
	})
	ev := NormalizeCallback(&Callback{TransactionType: "Charge", Transaction: tx}, raw)
	if refunded {
		ev.Kind = payments.EventPaymentManualReview
		ev.FailureCode = "payplus_refunded_before_confirmed"
		ev.FailureMessage = "PayPlus reports the link paid and money already returned"
	}
	return payments.HostedPaymentLookupResult{State: payments.HostedPaymentSettled, Event: ev}, nil
}

var _ payments.HostedPaymentLookup = (*Adapter)(nil)
