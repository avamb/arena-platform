// checkout_cancel_ask.go — was this order paid? The question POST
// /v1/public/checkout/{checkout_token}/cancel asks the payment provider before
// it cancels anything (checkout_buyer_cancel.go).
//
// The rule (owner, 2026-12-25): an order is cancelled, and its places go back,
// only when the provider SAID that nobody paid. Every attempt of the checkout
// is asked about, all at once; one paid attempt settles the order whatever the
// others say, and one attempt nobody can tell about is enough to refuse.
package hfeed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

const (
	// cancelAskTimeout bounds all provider calls of one cancel request, so a
	// provider that hangs costs the buyer this long and not the 30 s of the
	// whole request (hostedPaymentStartTimeout is for a call that must not be
	// lost; this one is simply asked again).
	cancelAskTimeout = 10 * time.Second
	// cancelAskAttempts is how often one request asks when a payment event is
	// being written at the very moment of the cancel.
	cancelAskAttempts = 3
	// cancelAskPause is the wait before the next of them.
	cancelAskPause = 300 * time.Millisecond
)

// precheckVerdict is what the provider pre-check decided.
type precheckVerdict int

const (
	// precheckCancel: the provider said that nobody paid.
	precheckCancel precheckVerdict = iota
	// precheckPaid: the order is paid and completed.
	precheckPaid
	// precheckInProgress: a payment is being processed, a page may still take
	// one, or the money was taken and waits for an operator.
	precheckInProgress
	// precheckUnreachable: nobody could say whether the order was paid.
	precheckUnreachable
)

// attemptReader reads one recorded payment attempt back from its provider
// (StripePaymentStarter).
type attemptReader interface {
	LookupPaymentAttempt(ctx context.Context, pi gen.PaymentIntentRow) (HostedPaymentLookup, error)
}

// attemptReadable says how payments of the provider can be read back: open
// means at any time (AllPay, Flitt, PayPlus), ended means only that the page
// can be read once it is over (Stripe: an open page is not asked about, the
// buyer may be paying on it).
func attemptReadable(provider string) (open, ended bool) {
	entry, ok := paymodules.Registry().Get(provider)
	if !ok || entry.New == nil {
		return false, false
	}
	module, err := entry.Build(nil, payments.Options{})
	if err != nil {
		return false, false
	}
	_, open = module.(payments.HostedPaymentLookup)
	_, page := module.(payments.PaymentPageReader)
	return open, open || page
}

// pageReadBackType is the event type of a payment read from its page. It is
// not one of the provider's own: an earlier "completed" event without the
// money (a delayed payment method) must not make this one a repeat.
const pageReadBackType = "payment_page.read_back_paid"

// pageAnswer turns what a provider says about a payment page into the answer
// of a lookup. A page still open is pending: it may take a payment. A paid page
// without its amount, currency or payment id cannot be applied, so it is
// pending too: the provider's own notice settles it.
func pageAnswer(reference string, page payments.PaymentPage) payments.HostedPaymentLookupResult {
	switch page.State {
	case payments.PaymentPageClosedUnpaid:
		return payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnpaid}
	case payments.PaymentPageNoPayment:
		return payments.HostedPaymentLookupResult{State: payments.HostedPaymentUnknown}
	case payments.PaymentPagePaid:
		if page.AmountMinor > 0 && page.Currency != "" && page.ChargeRef != "" {
			raw, _ := json.Marshal(map[string]any{
				"source": "payment_page", "id": reference, "payment": page.ChargeRef, "amount": page.AmountMinor, "currency": page.Currency,
			})
			return payments.HostedPaymentLookupResult{State: payments.HostedPaymentSettled, Event: payments.NormalizedEvent{
				Kind: payments.EventPaymentSucceeded, Type: pageReadBackType,
				ProviderPaymentID: reference, ProviderChargeRef: page.ChargeRef, Status: string(page.State),
				AmountMinor: page.AmountMinor, Currency: page.Currency, Raw: raw,
			}}
		}
	}
	return payments.HostedPaymentLookupResult{State: payments.HostedPaymentPending}
}

// LookupPaymentAttempt asks the provider about pi with the configuration the
// attempt was started with, switched off or deleted included: another merchant
// account does not know the payment, and its "no such payment" says nothing.
// An attempt recorded without one is asked about with the configuration the
// organization sells with. Every error means "not known".
func (s *StripePaymentStarter) LookupPaymentAttempt(ctx context.Context, pi gen.PaymentIntentRow) (HostedPaymentLookup, error) {
	if s == nil || s.orgQueries == nil {
		return HostedPaymentLookup{}, errors.New("hfeed: payment lookup is not configured")
	}
	if pi.ProviderPaymentID == nil || *pi.ProviderPaymentID == "" {
		return HostedPaymentLookup{}, errors.New("hfeed: the payment attempt has no reference")
	}
	entry, ok := hostedEntry(pi.Provider)
	if !ok {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: %s payments cannot be read back", pi.Provider)
	}
	var configID *uuid.UUID
	if err := s.orgQueries.DB().QueryRow(ctx, `SELECT provider_config_id FROM payment_intents WHERE id = $1`, pi.ID).Scan(&configID); err != nil {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: read the configuration of attempt %s: %w", pi.ID, err)
	}
	if configID != nil {
		cfg, err := s.recordedConfig(ctx, pi, entry, *configID)
		if err != nil {
			return HostedPaymentLookup{}, err
		}
		lk, err := s.lookupWithConfig(ctx, entry, cfg, *pi.ProviderPaymentID)
		if err == nil && lk.Result.NotFound && cfg.UpdatedAt.After(pi.CreatedAt) {
			// The keys may be those of another merchant now, who does not know
			// the payment. updated_at moves with any edit of the configuration:
			// asking once too often is the safe side.
			return HostedPaymentLookup{}, fmt.Errorf("hfeed: configuration %s was changed after attempt %s and does not know its payment", cfg.ID, pi.ID)
		}
		return lk, err
	}
	cfg, cfgErr := hcheckout.ResolveProviderConfig(ctx, s.orgQueries, pi.OrgID, entry.Descriptor.Name)
	if cfgErr != nil {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: %s config of org %s: %s", pi.Provider, pi.OrgID, cfgErr.Message)
	}
	lk, err := s.lookupWithConfig(ctx, entry, cfg, *pi.ProviderPaymentID)
	if err == nil && lk.Result.NotFound {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: nobody recorded whose attempt %s is, and configuration %s does not know its payment", pi.ID, cfg.ID)
	}
	return lk, err
}

// recordedConfig loads the configuration attempt pi was started with, switched
// off or deleted included.
func (s *StripePaymentStarter) recordedConfig(ctx context.Context, pi gen.PaymentIntentRow, entry payments.Entry, id uuid.UUID) (gen.PaymentProviderConfigRow, error) {
	cfg, err := s.orgQueries.GetPaymentProviderConfigByIDUnscoped(ctx, id)
	if err != nil {
		return cfg, fmt.Errorf("hfeed: load the configuration of attempt %s: %w", pi.ID, err)
	}
	if cfg.OrgID != pi.OrgID || cfg.Provider != entry.Descriptor.Name {
		return cfg, fmt.Errorf("hfeed: configuration %s is not one of attempt %s", cfg.ID, pi.ID)
	}
	return cfg, nil
}

// attemptAnswer is what the provider said about one attempt.
type attemptAnswer struct {
	pi  gen.PaymentIntentRow
	lk  HostedPaymentLookup
	err error
}

// unpaid reports a definite "nobody paid". "No such payment" is one only for
// an attempt whose page was never handed out and whose start is over: a
// provider that does not know a page it gave out is not answering about it.
func (a attemptAnswer) unpaid(now time.Time) bool {
	if a.err != nil {
		return false
	}
	switch a.lk.Result.State {
	case payments.HostedPaymentUnpaid:
		return true
	case payments.HostedPaymentUnknown:
		return derefOr(a.pi.HostedCheckoutURL) == "" && now.Sub(a.pi.CreatedAt) > hostedPaymentStartTimeout
	}
	return false
}

// precheckOpenPayments asks the provider about every payment attempt of the
// checkout and applies a payment it reports. With precheckCancel it also names
// the attempts nobody paid (never nil). askCtx bounds the provider calls; ctx
// is the request's.
func (h *Handler) precheckOpenPayments(ctx, askCtx context.Context, cs gen.CheckoutSessionRow) (precheckVerdict, []uuid.UUID) {
	log := h.logger.With(slog.String("checkout_session_id", cs.ID.String()))
	unpaid := []uuid.UUID{}
	if cs.State == "manual_review" {
		// An operator holds the order; the cancel reads that under its locks
		// and writes nothing.
		return precheckCancel, unpaid
	}
	intents, err := h.checkoutQueries.ListPaymentIntentsByCheckout(ctx, cs.ID)
	if err != nil {
		log.Warn("public_checkout_cancel: payment attempts could not be listed; not cancelling", slog.String("error", err.Error()))
		return precheckUnreachable, nil
	}
	var pages map[uuid.UUID]paymentPage
	silent, inProgress := false, false
	if len(intents) > 0 {
		if pages, err = h.paymentPages(ctx, cs.ID); err != nil {
			log.Warn("public_checkout_cancel: the state of the payment pages could not be read; not cancelling", slog.String("error", err.Error()))
			silent = true
		}
	}

	var ask, embedded []gen.PaymentIntentRow
	for _, pi := range intents {
		readable, readableOnceEnded := attemptReadable(pi.Provider)
		hosted := derefOr(pi.HostedCheckoutURL) != ""
		switch {
		case pi.State == "succeeded":
			return precheckPaid, nil
		case pi.State == "manual_review":
			inProgress = true
		case pi.State == "failed" || intentSuperseded(pi):
			// A superseded session was expired at the provider before the
			// hosted page replaced it (payment_hosted_fallback.go).
			unpaid = append(unpaid, pi.ID)
		case isEmbeddedIntent(pi):
			embedded = append(embedded, pi)
		case readable && derefOr(pi.ProviderPaymentID) != "":
			ask = append(ask, pi)
		case hosted && !pages[pi.ID].ended:
			// A hosted page of Stripe that still takes a payment.
			inProgress = true
		case hosted && readableOnceEnded:
			ask = append(ask, pi)
		case hosted:
			// It has ended and nobody can say whether it was paid.
			silent = true
		default:
			// No page was ever handed out: nobody could pay.
			unpaid = append(unpaid, pi.ID)
		}
	}

	now := time.Now()
	paid := false
	for _, a := range h.askAttempts(askCtx, ask) {
		alog := log.With(slog.String("payment_intent_id", a.pi.ID.String()), slog.String("provider", a.pi.Provider))
		switch {
		case a.unpaid(now):
			unpaid = append(unpaid, a.pi.ID)
		case a.err != nil:
			alog.Warn("public_checkout_cancel: the provider did not answer; not cancelling", slog.String("error", a.err.Error()))
			silent = true
		case a.lk.Result.State == payments.HostedPaymentSettled:
			// Paid, or paid with a reason for an operator to look at it.
			if state, ok := h.applyReadBack(ctx, alog, a); ok && state == "completed" {
				paid = true
			}
			inProgress = true
		case a.lk.Result.State == payments.HostedPaymentPending:
			inProgress = true
		default:
			alog.Warn("public_checkout_cancel: the provider does not know the payment of a page it gave out; not cancelling")
			silent = true
		}
	}
	switch {
	case paid:
		return precheckPaid, nil
	case silent:
		return precheckUnreachable, nil
	case inProgress:
		return precheckInProgress, nil
	}

	// Last, because it closes the form: an open embedded session is a page the
	// buyer may be paying on right now. It is EXPIRED at the provider (spec 65
	// early order: the widget cancels a prepared order on sheet close); only a
	// session the provider closed lets the cancel go on.
	for _, pi := range embedded {
		v, err := askOnce(askCtx, h.logger, "expire:"+pi.ID.String(), func() (precheckVerdict, error) {
			return h.expireEmbeddedForCancel(askCtx, cs, pi), nil
		})
		if err != nil {
			v = precheckUnreachable
		}
		if v != precheckCancel {
			return v, nil
		}
		unpaid = append(unpaid, pi.ID)
	}
	return precheckCancel, unpaid
}

// entryRecordsFirst reports whether the provider's attempts are recorded before
// their page exists (AllPay): without a page address there may be a page.
func entryRecordsFirst(provider string) bool {
	entry, ok := hostedEntry(provider)
	return ok && entry.Descriptor.Capabilities.ReferenceIsPaymentID
}

// cancelAsks joins the questions about one attempt that are asked at the same
// moment. It belongs to the process: a Handler is built for every request.
var cancelAsks singleflight.Group

// askOnce runs ask, or waits for the same question another request is asking
// right now: a button pressed many times is one call to the provider. The
// answer of a call that is over is never used again. A payment module that
// panics has not answered: the panic is logged and becomes an error, it must
// not end the process.
func askOnce[T any](ctx context.Context, logger *slog.Logger, key string, ask func() (T, error)) (T, error) {
	var none T
	answers := cancelAsks.DoChan(key, func() (answer any, err error) {
		defer func() {
			if p := recover(); p != nil {
				logger.Error("public_checkout_cancel: the payment module panicked",
					slog.String("question", key), slog.Any("panic", p), slog.String("stack", string(debug.Stack())))
				answer, err = none, fmt.Errorf("hfeed: the payment module panicked: %v", p)
			}
		}()
		return ask()
	})
	select {
	case r := <-answers:
		answer, _ := r.Val.(T)
		return answer, r.Err
	case <-ctx.Done():
		return none, ctx.Err()
	}
}

// askAttempts asks about all attempts at once, so that one provider that hangs
// does not take the time of the others.
func (h *Handler) askAttempts(ctx context.Context, intents []gen.PaymentIntentRow) []attemptAnswer {
	out := make([]attemptAnswer, len(intents))
	reader, canRead := h.paymentStarter.(attemptReader)
	var wg sync.WaitGroup
	for i, pi := range intents {
		out[i].pi = pi
		if !canRead {
			out[i].err = errors.New("hfeed: no payment starter that can read a payment back")
			continue
		}
		wg.Go(func() {
			out[i].lk, out[i].err = askOnce(ctx, h.logger, "read:"+pi.ID.String(), func() (HostedPaymentLookup, error) {
				return reader.LookupPaymentAttempt(ctx, pi)
			})
		})
	}
	wg.Wait()
	return out
}

// applyReadBack runs a payment the provider reports through the webhook's
// state machine and answers the state the checkout has after it; false: it
// could not be applied. Only "completed" is paid: the order may as well be
// parked for an operator, or the payment may not be this order's.
func (h *Handler) applyReadBack(ctx context.Context, log *slog.Logger, a attemptAnswer) (string, bool) {
	if h.paymentApplier == nil {
		return "", false
	}
	// The buyer who closes the page now has paid all the same.
	ctx = context.WithoutCancel(ctx)
	src := hcheckout.ConfirmedPaymentSource{OrgID: a.pi.OrgID, ConfigID: a.lk.ConfigID, Provider: a.lk.Provider}
	if err := h.paymentApplier(ctx, src, a.lk.Result.Event); err != nil {
		log.Error("public_checkout_cancel: the provider reports the order paid, applying it failed", slog.String("error", err.Error()))
		return "", false
	}
	cs, err := h.checkoutQueries.GetCheckoutSessionByID(ctx, *a.pi.CheckoutSessionID)
	if err != nil {
		log.Error("public_checkout_cancel: reading the checkout after its payment failed", slog.String("error", err.Error()))
		return "", false
	}
	return cs.State, true
}

// precheckExpiredOrder asks about an order that ended with its hold. The buyer
// may have paid in another tab with the notice still on its way, and the
// caller starts a new order on the answer "expired". A payment the provider
// reports is applied as the late payment it is: with the places taken again
// the order is paid, else the money goes back and the order stays expired.
// precheckCancel: answer "expired".
//
// Only for ReconcileMargin after the order ended, so a provider that never
// answers does not keep the buyer from a new order for ever.
func (h *Handler) precheckExpiredOrder(ctx, askCtx context.Context, cs gen.CheckoutSessionRow) precheckVerdict {
	if cs.ExpiredAt == nil || time.Since(*cs.ExpiredAt) > ReconcileMargin {
		return precheckCancel
	}
	log := h.logger.With(slog.String("checkout_session_id", cs.ID.String()))
	intents, err := h.checkoutQueries.ListPaymentIntentsByCheckout(ctx, cs.ID)
	if err != nil {
		log.Warn("public_checkout_cancel: payment attempts of an expired order could not be listed", slog.String("error", err.Error()))
		return precheckUnreachable
	}
	var ask []gen.PaymentIntentRow
	for _, pi := range intents {
		// A payment that arrived already was settled as a late one.
		_, readable := attemptReadable(pi.Provider)
		if isOpenIntent(pi) && readable && (derefOr(pi.HostedCheckoutURL) != "" || isEmbeddedIntent(pi) || entryRecordsFirst(pi.Provider)) {
			ask = append(ask, pi)
		}
	}
	now := time.Now()
	verdict := precheckCancel
	for _, a := range h.askAttempts(askCtx, ask) {
		alog := log.With(slog.String("payment_intent_id", a.pi.ID.String()), slog.String("provider", a.pi.Provider))
		switch {
		case a.unpaid(now):
		case a.err == nil && a.lk.Result.State == payments.HostedPaymentSettled:
			state, ok := h.applyReadBack(ctx, alog, a)
			if state == "completed" {
				return precheckPaid
			}
			if !ok {
				verdict = max(verdict, precheckInProgress)
			}
		case a.err == nil && a.lk.Result.State == payments.HostedPaymentPending:
			verdict = max(verdict, precheckInProgress)
		default:
			alog.Warn("public_checkout_cancel: nobody could say whether an expired order was paid", slog.Any("error", a.err))
			verdict = max(verdict, precheckUnreachable)
		}
	}
	return verdict
}

// expireEmbeddedForCancel closes an open embedded session at the provider
// before a cancel. precheckCancel: the session is expired (now, or it already
// was) and can no longer be paid, so the cancel may release the places; its
// intent is failed by the provider's checkout.session.expired webhook as for
// any expired session. precheckInProgress: the provider refused (paid, or a
// payment is being processed on it). precheckUnreachable: it did not answer or
// cannot be asked. Only the first cancels anything.
func (h *Handler) expireEmbeddedForCancel(ctx context.Context, cs gen.CheckoutSessionRow, pi gen.PaymentIntentRow) precheckVerdict {
	log := h.logger.With(slog.String("checkout_session_id", cs.ID.String()), slog.String("payment_intent_id", pi.ID.String()))
	es, ok := h.paymentStarter.(EmbeddedPaymentStarter)
	if !ok {
		return precheckUnreachable
	}
	sessionID := *pi.ProviderPaymentID
	expErr := es.ExpireEmbeddedCheckout(ctx, cs.OrgID, cs.ChannelID, pi.Provider, sessionID)
	if expErr == nil {
		log.Info("public_checkout_cancel: the embedded session was expired before the cancel")
		return precheckCancel
	}
	if !errors.Is(expErr, payments.ErrCheckoutSessionNotExpirable) {
		log.Warn("public_checkout_cancel: the provider did not confirm the expiry of the embedded session; not cancelling",
			slog.String("error", expErr.Error()))
		return precheckUnreachable
	}
	// Refused: already expired is fine (a repeated cancel, or Stripe's own
	// expiry); paid or a payment being processed is not.
	sess, _, readErr := es.ReadEmbeddedCheckout(ctx, cs.OrgID, cs.ChannelID, pi.Provider, sessionID)
	if readErr != nil {
		log.Warn("public_checkout_cancel: the embedded session could not be read; not cancelling", slog.String("error", readErr.Error()))
		return precheckUnreachable
	}
	if sess.Status == payments.EmbeddedSessionExpired {
		return precheckCancel
	}
	log.Info("public_checkout_cancel: the embedded session cannot be expired; a payment is in progress")
	return precheckInProgress
}
