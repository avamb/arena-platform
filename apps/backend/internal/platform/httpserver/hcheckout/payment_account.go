// payment_account.go — a second way into the provider account of a payment
// whose own configuration is deleted and has no working key any more.
package hcheckout

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// ErrCodeProviderKeyRefused: the provider refuses the key of the deleted
// configuration a payment was made with, and no other one sees the payment.
const ErrCodeProviderKeyRefused = "payment.provider_key_refused"

// ResolvePaymentAccount is ResolvePaymentConfig for a call about to be made to
// the provider. An organizer may delete a configuration, revoke its key and add
// the same account again as a new one: a deleted configuration cannot be
// repaired. So when the payment's own one is deleted and has no key, or the
// provider REFUSES the key, the configuration in use of the same provider and
// mode is taken, but only after it has read this very payment at the provider:
// another merchant account does not have it.
//
// Every other failure to read is Transient, never a reason to switch. It makes
// provider calls: never call it inside a transaction. A payment whose own
// configuration is not deleted costs no call.
func ResolvePaymentAccount(ctx context.Context, q *gen.Queries, opts payments.Options, paymentID uuid.UUID) (PaymentConfig, *ProviderConfigError) {
	own, cfgErr := ResolvePaymentConfig(ctx, q, paymentID)
	if own.DeletedAt == nil || (cfgErr != nil && cfgErr.Code != ErrCodeProviderMissingFields) {
		return own, cfgErr
	}
	unread := func(err error) (PaymentConfig, *ProviderConfigError) {
		return PaymentConfig{}, &ProviderConfigError{Code: ErrCodeProviderNotConfigured, Transient: true,
			Message: "the provider account of the payment could not be checked: " + err.Error()}
	}
	pi, err := q.GetPaymentIntentByID(ctx, paymentID)
	if err != nil {
		return unread(err)
	}
	if cfgErr == nil {
		_, err := readsPayment(ctx, own.PaymentProviderConfigRow, opts, pi)
		switch {
		case err == nil, errors.Is(err, errPaymentNotReadable):
			return own, nil
		case !errors.Is(err, payments.ErrCredentialRefused):
			return unread(err)
		}
		cfgErr = &ProviderConfigError{Code: ErrCodeProviderKeyRefused,
			Message: "the provider refuses the key of the deleted payment config the payment was made with (" + own.ID.String() + ")",
			Details: map[string]any{"provider": pi.Provider}}
	}
	rows, err := q.ListPaymentProviderConfigsByOrg(ctx, own.OrgID)
	if err != nil {
		return unread(err)
	}
	for _, row := range rows {
		if row.Provider != own.Provider || row.Mode != own.Mode || retiredConfigReason(row) != "" {
			continue
		}
		known, err := readsPayment(ctx, row, opts, pi)
		switch {
		case err == nil && known:
			return PaymentConfig{PaymentProviderConfigRow: row, Recorded: true, Replaced: true}, nil
		case err != nil && !errors.Is(err, payments.ErrCredentialRefused) && !errors.Is(err, errPaymentNotReadable):
			return unread(err)
		}
	}
	cfgErr.Message += "; no payment config in use sees this payment, settle it in the provider's dashboard"
	return PaymentConfig{}, cfgErr
}

// errPaymentNotReadable: the provider, or the shape of the payment's id, gives
// no way to read the payment.
var errPaymentNotReadable = errors.New("the payment cannot be read at its provider")

// readsPayment asks the account of cfg about the payment. known: the account
// has it. An error is a refused key (payments.ErrCredentialRefused),
// errPaymentNotReadable or an answer that says nothing.
func readsPayment(ctx context.Context, cfg gen.PaymentProviderConfigRow, opts payments.Options, pi gen.PaymentIntentRow) (known bool, err error) {
	ref := derefStr(pi.ProviderPaymentID)
	if ref == "" {
		return false, errPaymentNotReadable
	}
	opts.Mode = cfg.Mode
	module, err := paymodules.Registry().Build(cfg.Provider, payments.SecretsFromJSON(cfg.Secrets), opts)
	if err != nil {
		return false, err
	}
	switch m := module.(type) {
	case payments.HostedPaymentLookup:
		var res payments.HostedPaymentLookupResult
		if res, err = m.LookupHostedPayment(ctx, ref); err == nil {
			return res.State != payments.HostedPaymentUnknown && !res.NotFound, nil
		}
	case payments.PaymentPageReader:
		var page payments.PaymentPage
		if page, err = m.ReadPaymentPage(ctx, ref); err == nil {
			return page.State != payments.PaymentPageNoPayment, nil
		}
	default:
		return false, errPaymentNotReadable
	}
	switch {
	case errors.Is(err, payments.ErrNotAPaymentPage):
		return false, errPaymentNotReadable
	case errors.Is(err, payments.ErrPaymentOrderNotFound):
		return false, nil
	}
	return false, err
}

// refundChecksBooks reports whether a module compares the provider's own
// refunded total before it sends a refund.
func refundChecksBooks(provider string) bool {
	return slices.Contains(paymodules.Registry().NamesWhere(func(d payments.Descriptor) bool {
		return d.Capabilities.RefundChecksTotal
	}), provider)
}
