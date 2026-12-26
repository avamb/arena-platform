// unknown_order.go: a payment parked because AllPay did not know its order
// (allpay_order_not_found). That answer proves nothing by itself: the key of
// the day may have been another account's. So before such a payment is sold or
// returned, its order is read again. Closing it as failed is refused only when
// the order is paid: with keys that work no more nobody could ever close it.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// What is about to be done with a payment askUnknownOrder asks about.
const (
	unknownOrderSell   = "succeeded"
	unknownOrderClose  = "failed"
	unknownOrderRefund = "refund"
)

// unknownOrderTimeout bounds the provider calls: a provider that hangs must
// leave time to close the payment.
const unknownOrderTimeout = 10 * time.Second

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
func (h *Handler) askUnknownOrder(w http.ResponseWriter, r *http.Request, paymentID uuid.UUID, purpose string) (_ *http.Request, ok bool) {
	ctx := r.Context()
	pi, err := h.paymentIntentQueries.GetPaymentIntentByID(ctx, paymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, true // the caller answers its own 404
	}
	if err == nil {
		if pi.State != "manual_review" || derefStr(pi.FailureCode) != allpay.FailureOrderNotFound {
			return r, true
		}
		if err = h.readUnknownOrder(ctx, pi, purpose); err == nil {
			if purpose == unknownOrderClose {
				return r, true
			}
			return r.WithContext(context.WithValue(ctx, foundPaidKey{}, pi.ID)), true
		}
	}
	if !h.writeReviewConflict(w, r, err) {
		h.logger.Error("payment review: payment not read", slog.String("id", paymentID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("payment_intent.fetch_failed", "failed to retrieve payment intent", r))
	}
	return r, false
}

// readUnknownOrder returns nil when the payment may go on to purpose, a
// refusal for writeReviewConflict or a database error otherwise. A dispute
// comes before every refusal of a refund and before the advice to return the
// money at the provider: the buyer would get it twice.
func (h *Handler) readUnknownOrder(ctx context.Context, pi gen.PaymentIntentRow, purpose string) error {
	askCtx, cancel := context.WithTimeout(ctx, unknownOrderTimeout)
	defer cancel()
	res, err := h.lookupPayment(askCtx, pi)
	if err != nil {
		h.logger.Warn("payment review: the order could not be read again",
			slog.String("id", pi.ID.String()), slog.String("error", err.Error()))
	}
	if purpose == unknownOrderClose {
		if err != nil || !takenAtProvider(res) {
			return nil
		}
		hold, err := h.disputesOf(ctx, pi.ID)
		if err != nil {
			return err
		}
		if hold.Lost > 0 && hold.Lost >= res.Event.AmountMinor {
			return nil // the bank took it, whatever the provider's status says
		}
		return errProviderHasItPaid
	}
	refusal := errProviderSilent
	if err == nil {
		refusal = unknownOrderRefusal(pi, res)
	}
	if refusal == nil || (purpose != unknownOrderRefund && !errors.Is(refusal, errOtherAmountTaken)) {
		return refusal
	}
	hold, err := h.disputesOf(ctx, pi.ID)
	if err != nil {
		return err
	}
	if ref := refunds.DisputeRefusal(hold, 0, pi.Amount, pi.Amount); ref != nil {
		return ref
	}
	return refusal
}

// disputesOf reads the disputes of a payment outside any other transaction.
func (h *Handler) disputesOf(ctx context.Context, paymentID uuid.UUID) (refunds.DisputeHold, error) {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return refunds.DisputeHold{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	hold, err := refunds.DisputeHoldOf(ctx, tx, paymentID)
	if err != nil {
		return hold, fmt.Errorf("read the disputes: %w", err)
	}
	return hold, nil
}

// takenAtProvider: the provider has the order paid, whatever the amount, and
// nothing of it was returned.
func takenAtProvider(res payments.HostedPaymentLookupResult) bool {
	return res.State == payments.HostedPaymentSettled &&
		(res.Event.Kind == payments.EventPaymentSucceeded || res.Event.FailureCode == allpay.FailureChargeCurrency)
}

// unknownOrderRefusal says why an order read again is neither sold nor
// returned; nil: it is paid with exactly the payment's amount.
func unknownOrderRefusal(pi gen.PaymentIntentRow, res payments.HostedPaymentLookupResult) error {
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
		return errOtherAmountTaken
	}
}

var (
	errProviderSilent = reviewConflict("provider_unreachable",
		"the payment provider does not say now whether this order was paid, try again later")
	errOtherAmountTaken = reviewConflict("refund_at_provider",
		"the provider knows this order, but charged another amount or currency, or has returned a part of it: return the money in the provider's dashboard, then set the payment to failed")
	errProviderHasItPaid = reviewConflict("provider_reports_paid",
		"the payment provider has this order as paid: set the payment to succeeded or return the money first")
)

// lookupPayment asks the provider about the payment. "No such order" counts
// only from the configuration the payment was started with, unchanged since: the
// keys may be those of another merchant now (hfeed.LookupPaymentAttempt).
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
	res, err := m.LookupHostedPayment(ctx, *pi.ProviderPaymentID)
	if err == nil && (res.NotFound || res.State == payments.HostedPaymentUnknown) &&
		(!cfg.Recorded || cfg.UpdatedAt.After(pi.CreatedAt)) {
		return none, fmt.Errorf("configuration %s does not know the order, and it may not be the account of the payment", cfg.ID)
	}
	return res, err
}
