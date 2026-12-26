// payment_recover.go — the checkout.payment_recover job's work (П-19, spec 62
// §5.4 п. 2.4).
//
// checkout/start records the payment attempt BEFORE it calls a provider that
// files the payment under arena's own reference (AllPay: order_id = the
// checkout session id; startHostedPayment). If the provider's answer is lost
// or the process dies mid-call, that row stays without a payment page. This
// file finds such rows and asks the provider by the same reference:
//
//   - paid (or paid and already refunded): the event goes through the webhook's
//     own state machine (hcheckout.ApplyProviderConfirmedPayment), so the
//     purchase completes exactly as if the webhook had arrived; a webhook that
//     does arrive later is a no-op;
//   - unknown (no order at the provider): the payment page is asked for
//     again WITH THE SAME reference and stored, so GET
//     /v1/public/checkout/{token} offers it as payment_url;
//   - unpaid (the order exists, nothing charged): the page is NEVER asked for
//     again — a second payable document at the provider could be paid twice.
//     The URL is re-stored when the status answer carries it; otherwise the
//     attempt stays stalled (logged once per process) and expires with its
//     hold;
//   - anything else (pending, unreachable): left alone, asked again on the
//     next run while the hold lives.
//
// Only providers declaring Capabilities.ReferenceIsPaymentID are looked at;
// for the others the payment id is only known from the provider's answer,
// so there is nothing to ask about.
package hfeed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// Defaults of PaymentRecoverer.
const (
	// DefaultRecoverMinAge is how old an attempt without a page must be
	// before it is treated as lost: well past any provider call the request
	// itself could still be waiting on.
	DefaultRecoverMinAge = 2 * time.Minute
	// DefaultRecoverMinWindow is the least payment window a page asked for
	// again must still offer the buyer.
	DefaultRecoverMinWindow = 2 * time.Minute
)

// PaymentRecoverStore lists stalled attempts and revalidates one before using its page.
type PaymentRecoverStore interface {
	ListStalledHostedPaymentAttempts(ctx context.Context, provider string, createdBefore time.Time, limit int32) ([]gen.StalledHostedPaymentAttemptRow, error)
	WithOpenHostedAttempt(context.Context, gen.StalledHostedPaymentAttemptRow, func(recoverAttemptQueries, openHostedAttempt) error) error
}

type openHostedAttempt struct {
	checkout      gen.CheckoutSessionRow
	holdExpiresAt time.Time
	pageExpiresAt *time.Time
}

type recoverAttemptQueries interface {
	hostedLineStore
	SetPaymentIntentHostedURL(ctx context.Context, id uuid.UUID, hostedCheckoutURL string) (bool, error)
}

// HostedPaymentLookup is a provider's answer about one recorded attempt,
// with the configuration that read it.
type HostedPaymentLookup struct {
	Result   payments.HostedPaymentLookupResult
	Provider string
	ConfigID uuid.UUID
	// Mode is the configuration's mode.
	Mode string
}

// PaymentRecoverProvider is the provider side (StripePaymentStarter).
type PaymentRecoverProvider interface {
	LookupHostedPayment(ctx context.Context, orgID uuid.UUID, provider, reference string) (HostedPaymentLookup, error)
	StartHostedCheckout(ctx context.Context, req HostedCheckoutRequest) (*HostedCheckoutResult, error)
}

// ConfirmedPaymentApplier runs a read-back payment event through the
// webhook's state machine (hcheckout.Handler.ApplyProviderConfirmedPayment).
type ConfirmedPaymentApplier func(ctx context.Context, src hcheckout.ConfirmedPaymentSource, ev payments.NormalizedEvent) error

// PaymentRecoverer finds recorded payment attempts that never got their
// payment page and settles them with the provider.
type PaymentRecoverer struct {
	Store    PaymentRecoverStore
	Provider PaymentRecoverProvider
	Apply    ConfirmedPaymentApplier
	// ReturnURLs re-validates the stored return page (checkout_sessions.
	// return_url) before it goes to the provider again.
	ReturnURLs ReturnURLPolicy
	// Grace is the widget payment grace: the page expires that long before
	// the hold (WIDGET_PAYMENT_GRACE_SECONDS).
	Grace     time.Duration
	MinAge    time.Duration
	MinWindow time.Duration
	// Providers limits the recovery to these registry names; empty means
	// every hosted provider declaring Capabilities.ReferenceIsPaymentID.
	Providers []string
	Logger    *slog.Logger
	Now       func() time.Time

	// stalledLogged remembers the attempts already reported as an unpaid
	// provider order without a page, so the per-minute job says it once.
	stalledLogged sync.Map
}

// recoverAction is what the job does with one stalled attempt.
type recoverAction int

const (
	recoverLeave    recoverAction = iota // pending or unrecognised: ask again next run
	recoverApply                         // settled: run it through the webhook path
	recoverRecreate                      // no order at the provider: ask for the page again
	recoverStoreURL                      // the order exists and the provider named its page
	recoverStalled                       // the order exists, no page known: never recreate
)

// decideRecover maps the provider's answer onto the job's action. An order
// that exists but is unpaid is never created again: the provider would then
// hold two payable documents for one cart.
func decideRecover(res payments.HostedPaymentLookupResult) recoverAction {
	switch res.State {
	case payments.HostedPaymentSettled:
		return recoverApply
	case payments.HostedPaymentUnknown:
		return recoverRecreate
	case payments.HostedPaymentUnpaid:
		if strings.TrimSpace(res.URL) != "" {
			return recoverStoreURL
		}
		return recoverStalled
	default:
		return recoverLeave
	}
}

// RecoverStats counts what one run did.
type RecoverStats struct {
	Examined int
	Applied  int
	Relinked int
	Pending  int
	TooLate  int
	Failed   int
}

// RecoverableProviders lists the hosted providers whose attempts can be read
// back by reference.
func RecoverableProviders() []string {
	return paymodules.Registry().NamesWhere(func(d payments.Descriptor) bool {
		return d.Capabilities.HostedCheckout && d.Capabilities.ReferenceIsPaymentID
	})
}

// RecoverStalledPayments runs one pass over at most limit attempts per
// provider. A failure on one attempt is logged and counted, never fatal: the
// next run asks again while the hold lives.
func (p *PaymentRecoverer) RecoverStalledPayments(ctx context.Context, limit int32) (RecoverStats, error) {
	var stats RecoverStats
	if p == nil || p.Store == nil || p.Provider == nil {
		return stats, errors.New("hfeed: payment recoverer is not wired")
	}
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	minAge, minWindow := p.MinAge, p.MinWindow
	if minAge <= 0 {
		minAge = DefaultRecoverMinAge
	}
	if minWindow <= 0 {
		minWindow = DefaultRecoverMinWindow
	}
	providers := p.Providers
	if len(providers) == 0 {
		providers = RecoverableProviders()
	}

	for _, provider := range providers {
		rows, err := p.Store.ListStalledHostedPaymentAttempts(ctx, provider, now().Add(-minAge), limit)
		if err != nil {
			return stats, fmt.Errorf("hfeed: list stalled %s payment attempts: %w", provider, err)
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			stats.Examined++
			p.recoverOne(ctx, logger, now, minWindow, row, &stats)
		}
	}
	return stats, nil
}

func (p *PaymentRecoverer) recoverOne(
	ctx context.Context,
	logger *slog.Logger,
	now func() time.Time,
	minWindow time.Duration,
	row gen.StalledHostedPaymentAttemptRow,
	stats *RecoverStats,
) {
	log := logger.With(
		slog.String("payment_intent_id", row.PaymentIntentID.String()),
		slog.String("checkout_session_id", row.CheckoutSessionID.String()),
		slog.String("provider", row.Provider),
	)

	lk, err := p.Provider.LookupHostedPayment(ctx, row.OrgID, row.Provider, row.ProviderPaymentID)
	if err != nil {
		stats.Failed++
		log.Warn("payment_recover: the provider could not be asked about the attempt", slog.String("error", err.Error()))
		return
	}

	action := decideRecover(lk.Result)
	switch action {
	case recoverApply:
		if p.Apply == nil {
			stats.Failed++
			log.Error("payment_recover: a paid attempt was found but nothing applies payments here")
			return
		}
		src := hcheckout.ConfirmedPaymentSource{OrgID: row.OrgID, ConfigID: lk.ConfigID, Provider: lk.Provider}
		if err := p.Apply(ctx, src, lk.Result.Event); err != nil {
			stats.Failed++
			log.Error("payment_recover: applying the provider's paid answer failed", slog.String("error", err.Error()))
			return
		}
		stats.Applied++
		log.Info("payment_recover: the provider reports the attempt paid; processed as its webhook",
			slog.String("event_kind", string(lk.Result.Event.Kind)))
		return
	case recoverStoreURL, recoverRecreate:
		// Recheck the attempt and cart under locks before asking for a page or saving it.
	case recoverStalled:
		stats.Pending++
		if _, seen := p.stalledLogged.LoadOrStore(row.PaymentIntentID, struct{}{}); !seen {
			log.Warn("payment_recover: the provider holds an unpaid order without a known page; it is not created again and the attempt stays stalled")
		}
		return
	default:
		stats.Pending++
		return
	}

	var tooLate, stored bool
	err = p.Store.WithOpenHostedAttempt(ctx, row, func(q recoverAttemptQueries, attempt openHostedAttempt) error {
		url := strings.TrimSpace(lk.Result.URL)
		config := gen.PaymentConfigRef{ID: lk.ConfigID, Mode: lk.Mode}
		if action == recoverRecreate {
			pageExpires := attempt.holdExpiresAt.Add(-p.Grace)
			// Reconciliation uses the original deadline even after a lost response.
			if attempt.pageExpiresAt != nil && attempt.pageExpiresAt.Before(pageExpires) {
				pageExpires = *attempt.pageExpiresAt
			}
			if pageExpires.Before(now().Add(minWindow)) {
				tooLate = true
				return nil
			}
			var err error
			url, config, err = p.recreateHostedPage(ctx, q, attempt.checkout, row, pageExpires)
			if err != nil {
				return err
			}
		}
		// The page is the one of the configuration that just answered, which may
		// be another one than the attempt was recorded with.
		if config.ID != uuid.Nil {
			if err := gen.New(q.DB()).SetPaymentIntentConfig(ctx, row.OrgID, row.Provider, row.ProviderPaymentID, config); err != nil {
				return err
			}
		}
		var err error
		stored, err = q.SetPaymentIntentHostedURL(ctx, row.PaymentIntentID, url)
		return err
	})
	switch {
	case err != nil:
		stats.Failed++
		log.Warn("payment_recover: restoring the payment page failed", slog.String("error", err.Error()))
	case tooLate:
		stats.TooLate++
	case stored:
		stats.Relinked++
		log.Info("payment_recover: the payment page was restored under the recorded reference")
	}
}

func (p *PaymentRecoverer) recreateHostedPage(ctx context.Context, q recoverAttemptQueries, cs gen.CheckoutSessionRow, row gen.StalledHostedPaymentAttemptRow, pageExpires time.Time) (string, gen.PaymentConfigRef, error) {
	returnBase, err := p.ReturnURLs.Resolve(derefOr(row.ReturnURL))
	if err != nil {
		return "", gen.PaymentConfigRef{}, fmt.Errorf("resolve payment return URL: %w", err)
	}
	productName := strings.TrimSpace(row.EventName)
	if productName == "" {
		productName = "Tickets"
	}
	var lines []payments.HostedCheckoutLine
	if row.ShopAmount > 0 {
		ticketPart := row.Amount - row.ShopAmount
		if cs.Total == nil || ticketPart < 0 || *cs.Total != ticketPart {
			return "", gen.PaymentConfigRef{}, errors.New("stored payment amount disagrees with checkout pricing")
		}
		lines, err = loadHostedLines(ctx, q, cs, ticketPart, row.ShopAmount)
		if err != nil {
			return "", gen.PaymentConfigRef{}, fmt.Errorf("rebuild payment lines: %w", err)
		}
	}
	provider := p.Provider
	if starter, ok := provider.(*StripePaymentStarter); ok {
		if txq, ok := q.(*gen.Queries); ok {
			bound := *starter
			bound.orgQueries, bound.channelQueries = txq, txq
			provider = &bound
		}
	}
	orderID := row.OrderID
	callCtx, cancel := context.WithTimeout(ctx, hostedPaymentStartTimeout)
	defer cancel()
	res, err := provider.StartHostedCheckout(callCtx, HostedCheckoutRequest{
		OrgID:             row.OrgID,
		ChannelID:         row.ChannelID,
		CheckoutSessionID: row.CheckoutSessionID,
		CheckoutToken:     row.CheckoutToken,
		OrderID:           &orderID,
		Amount:            row.Amount,
		Lines:             lines,
		Currency:          strings.TrimSpace(row.Currency),
		ProductName:       productName,
		BuyerEmail:        derefOr(row.BuyerEmail),
		BuyerName:         derefOr(row.BuyerName),
		BuyerPhone:        derefOr(row.BuyerPhone),
		ReturnURL:         returnBase,
		ExpiresAtUnix:     pageExpires.Unix(),
		BuyerLocale:       derefOr(row.BuyerLocale),
		ExpectProvider:    row.Provider,
	})
	if err != nil {
		return "", gen.PaymentConfigRef{}, fmt.Errorf("ask the provider for the payment page: %w", err)
	}
	if res == nil || res.SessionID != row.ProviderPaymentID || strings.TrimSpace(res.RedirectURL) == "" {
		return "", gen.PaymentConfigRef{}, errors.New("the provider did not return a page under the recorded reference")
	}
	return res.RedirectURL, res.Config, nil
}

// LookupHostedPayment implements PaymentRecoverProvider: it reads one
// recorded attempt back from the provider it is filed under, with the
// configuration the attempt was started with.
func (s *StripePaymentStarter) LookupHostedPayment(ctx context.Context, orgID uuid.UUID, provider, reference string) (HostedPaymentLookup, error) {
	if s == nil || s.orgQueries == nil {
		return HostedPaymentLookup{}, errors.New("hfeed: payment lookup is not configured")
	}
	entry, ok := hostedEntry(provider)
	if !ok || !entry.Descriptor.Capabilities.ReferenceIsPaymentID {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: %s payments cannot be read back by reference", provider)
	}
	pi, err := s.orgQueries.GetPaymentIntentByProviderID(ctx, reference)
	if err != nil {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: load the %s attempt %s: %w", provider, reference, err)
	}
	if pi.OrgID != orgID {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: attempt %s is not one of org %s", reference, orgID)
	}
	cfg, cfgErr := hcheckout.ResolvePaymentAccount(ctx, s.orgQueries, s.opts, pi.ID)
	if cfgErr != nil {
		return HostedPaymentLookup{}, fmt.Errorf("hfeed: %s config of org %s: %w", provider, orgID, cfgErr)
	}
	return s.lookupWithConfig(ctx, entry, cfg.PaymentProviderConfigRow, reference)
}

// lookupWithConfig asks the provider about reference with one configuration.
func (s *StripePaymentStarter) lookupWithConfig(ctx context.Context, entry payments.Entry, cfg gen.PaymentProviderConfigRow, reference string) (HostedPaymentLookup, error) {
	provider := entry.Descriptor.Name
	opts := s.opts
	opts.Mode = cfg.Mode
	module, err := entry.Build(payments.SecretsFromJSON(cfg.Secrets), opts)
	if err != nil {
		return HostedPaymentLookup{}, fmt.Errorf("%s lookup (config %s, mode %s): %w", provider, cfg.ID, cfg.Mode, err)
	}
	var res payments.HostedPaymentLookupResult
	switch m := module.(type) {
	case payments.HostedPaymentLookup:
		res, err = m.LookupHostedPayment(ctx, reference)
	case payments.PaymentPageReader:
		var page payments.PaymentPage
		if page, err = m.ReadPaymentPage(ctx, reference); err == nil {
			res = pageAnswer(reference, page)
		}
	default:
		err = fmt.Errorf("module %T cannot read a payment back", module)
	}
	if err != nil {
		return HostedPaymentLookup{}, fmt.Errorf("%s lookup (config %s, mode %s): %w", provider, cfg.ID, cfg.Mode, err)
	}
	return HostedPaymentLookup{Result: res, Provider: entry.Descriptor.Name, ConfigID: cfg.ID, Mode: cfg.Mode}, nil
}
