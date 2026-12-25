// payment_attempt_account.go — one recorded payment attempt and the provider
// configuration that can speak about it, for payment.allpay_cancel_links
// (internal/platform/allpaylinkcancel): close its link, or settle the payment
// the provider turned out to have taken.
package hfeed

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// linkCanceller is a module that can close an unpaid payment link.
type linkCanceller interface {
	CancelPayment(ctx context.Context, orderRef string) (payments.CancelOutcome, error)
}

// AttemptAccount is the provider account of one payment attempt.
type AttemptAccount struct {
	starter *StripePaymentStarter
	apply   ConfirmedPaymentApplier
	entry   payments.Entry
	cfg     gen.PaymentProviderConfigRow
	ref     string
}

// AttemptAccount opens the account of a recorded attempt. It is the
// configuration the attempt was started with, switched off or deleted included.
// With current it is the one the organization sells with now, when there is one
// of the same mode: the keys of the first may be dead for good after the
// organizer set the account up again.
func (p *PaymentRecoverer) AttemptAccount(ctx context.Context, paymentIntentID uuid.UUID, current bool) (*AttemptAccount, error) {
	starter, ok := p.Provider.(*StripePaymentStarter)
	if !ok || starter == nil || starter.orgQueries == nil || p.Apply == nil {
		return nil, errors.New("hfeed: payment recoverer is not wired")
	}
	q := starter.orgQueries
	pi, err := q.GetPaymentIntentByID(ctx, paymentIntentID)
	if err != nil {
		return nil, fmt.Errorf("hfeed: read payment attempt %s: %w", paymentIntentID, err)
	}
	entry, ok := hostedEntry(pi.Provider)
	if !ok || derefOr(pi.ProviderPaymentID) == "" {
		return nil, fmt.Errorf("hfeed: attempt %s of %s cannot be asked about", pi.ID, pi.Provider)
	}
	a := &AttemptAccount{starter: starter, apply: p.Apply, entry: entry, ref: *pi.ProviderPaymentID}
	var configID *uuid.UUID
	var mode *string
	if err := q.DB().QueryRow(ctx, `SELECT provider_config_id, provider_mode FROM payment_intents WHERE id = $1`, pi.ID).Scan(&configID, &mode); err != nil {
		return nil, fmt.Errorf("hfeed: read the configuration of attempt %s: %w", pi.ID, err)
	}
	if current || configID == nil {
		cfg, cfgErr := hcheckout.ResolveProviderConfig(ctx, q, pi.OrgID, entry.Descriptor.Name)
		switch {
		case cfgErr == nil && (mode == nil || *mode == cfg.Mode):
			a.cfg = cfg
			return a, nil
		case configID == nil && cfgErr != nil:
			return nil, fmt.Errorf("hfeed: %s config of org %s: %s", pi.Provider, pi.OrgID, cfgErr.Message)
		case configID == nil:
			return nil, fmt.Errorf("hfeed: org %s has no %s config of the mode of attempt %s", pi.OrgID, pi.Provider, pi.ID)
		}
	}
	a.cfg, err = starter.recordedConfig(ctx, pi, entry, *configID)
	return a, err
}

// CancelPayment closes the link of the attempt.
func (a *AttemptAccount) CancelPayment(ctx context.Context, orderRef string) (payments.CancelOutcome, error) {
	opts := a.starter.opts
	opts.Mode = a.cfg.Mode
	module, err := a.entry.Build(payments.SecretsFromJSON(a.cfg.Secrets), opts)
	if err != nil {
		return "", err
	}
	c, ok := module.(linkCanceller)
	if !ok {
		return "", fmt.Errorf("module %T cannot cancel a payment link", module)
	}
	return c.CancelPayment(ctx, orderRef)
}

// SettlePaid reads the attempt back from the provider and runs what it says
// through the webhook's own state machine, which also settles a late payment.
// nil means the answer was applied, not that the payment moved: the state
// machine acknowledges an event it has no use for.
func (a *AttemptAccount) SettlePaid(ctx context.Context) error {
	lk, err := a.starter.lookupWithConfig(ctx, a.entry, a.cfg, a.ref)
	if err != nil {
		return err
	}
	if lk.Result.State != payments.HostedPaymentSettled {
		return fmt.Errorf("%w: hfeed: %s does not confirm the payment %s as paid", payments.ErrProviderUnreachable, a.entry.Descriptor.Name, a.ref)
	}
	return a.apply(ctx, hcheckout.ConfirmedPaymentSource{OrgID: a.cfg.OrgID, ConfigID: lk.ConfigID, Provider: lk.Provider}, lk.Result.Event)
}
