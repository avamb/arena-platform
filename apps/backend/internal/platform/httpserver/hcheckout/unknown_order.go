// unknown_order.go: a payment parked because AllPay did not know its order
// (allpay_order_not_found). That answer proves nothing by itself: the key of
// the day may have been another account's. So before such a payment is sold or
// returned, its order is read again.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// foundPaidKey carries, in the request's context, the id of the payment whose
// order the provider has just reported paid with exactly the payment's amount.
type foundPaidKey struct{}

func foundPaid(ctx context.Context, paymentID uuid.UUID) bool {
	id, ok := ctx.Value(foundPaidKey{}).(uuid.UUID)
	return ok && id == paymentID
}

// askUnknownOrder reads the order of a payment parked as unknown to its
// provider and returns the request to go on with. ok=false: the answer is
// written. It calls the provider: never inside a transaction. Any other payment
// costs one read of its row.
func (h *Handler) askUnknownOrder(w http.ResponseWriter, r *http.Request, paymentID uuid.UUID) (_ *http.Request, ok bool) {
	ctx := r.Context()
	pi, err := h.paymentIntentQueries.GetPaymentIntentByID(ctx, paymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, true // the caller answers its own 404
	}
	if err == nil {
		if pi.State != "manual_review" || derefStr(pi.FailureCode) != allpay.FailureOrderNotFound {
			return r, true
		}
		if err = h.readUnknownOrder(ctx, pi); err == nil {
			return r.WithContext(context.WithValue(ctx, foundPaidKey{}, pi.ID)), true
		}
	}
	if !h.writeReviewConflict(w, r, err) {
		h.logger.Error("payment review: payment not read", slog.String("id", paymentID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.fetch_failed", "failed to retrieve payment intent", r))
	}
	return r, false
}

// readUnknownOrder returns nil when the provider now reports the order paid
// with the payment's amount, a ReviewConflictError otherwise.
func (h *Handler) readUnknownOrder(ctx context.Context, pi gen.PaymentIntentRow) error {
	res, err := h.lookupPayment(ctx, pi)
	if err != nil {
		h.logger.Warn("payment review: the order could not be read again",
			slog.String("id", pi.ID.String()), slog.String("error", err.Error()))
		return errProviderSilent
	}
	switch ev := res.Event; {
	case res.State == payments.HostedPaymentUnknown, res.State == payments.HostedPaymentUnpaid:
		return errNoMoney
	case res.State != payments.HostedPaymentSettled:
		return errProviderSilent
	case ev.Kind == payments.EventPaymentSucceeded && ev.AmountMinor == pi.Amount && sameCurrency(ev.Currency, pi.Currency):
		return nil
	case ev.FailureCode == allpay.FailureTestPayment:
		return errNoMoney
	default:
		return reviewConflict("refund_at_provider",
			"the provider knows this order, but charged another amount or currency, or has returned a part of it: return the money in the provider's dashboard, then set the payment to failed")
	}
}

var errProviderSilent = reviewConflict("provider_unreachable",
	"the payment provider does not say now whether this order was paid, try again later")

func (h *Handler) lookupPayment(ctx context.Context, pi gen.PaymentIntentRow) (payments.HostedPaymentLookupResult, error) {
	var none payments.HostedPaymentLookupResult
	if h.orgQueries == nil || derefStr(pi.ProviderPaymentID) == "" {
		return none, errPaymentNotReadable
	}
	cfg, cfgErr := ResolvePaymentAccount(ctx, h.orgQueries, h.moduleOptions, pi.ID)
	if cfgErr != nil {
		return none, cfgErr
	}
	opts := h.moduleOptions
	opts.Mode = cfg.Mode
	module, err := paymodules.Registry().Build(pi.Provider, payments.SecretsFromJSON(cfg.Secrets), opts)
	if err != nil {
		return none, fmt.Errorf("build the provider module: %w", err)
	}
	m, ok := module.(payments.HostedPaymentLookup)
	if !ok {
		return none, errPaymentNotReadable
	}
	return m.LookupHostedPayment(ctx, *pi.ProviderPaymentID)
}
