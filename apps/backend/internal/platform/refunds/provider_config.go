package refunds

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentmode"
)

type providerConfigKey struct{}

type (
	paymentKey        struct{}
	earlierAttemptKey struct{}
)

// withEarlierAttempt marks a refund call an earlier one of which had no
// answer: a ModuleSource must not send it through another configuration unless
// the module itself finds out whether the earlier one went through.
func withEarlierAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, earlierAttemptKey{}, true)
}

// EarlierAttempt reports whether an earlier call of the refund had no answer.
func EarlierAttempt(ctx context.Context) bool {
	earlier, _ := ctx.Value(earlierAttemptKey{}).(bool)
	return earlier
}

// WithPayment names the payment a provider call is about: a ModuleSource then
// builds from the configuration the payment was started with, never from the
// one the organization happens to use now. It replaces the configuration of an
// event (WithProviderConfig).
func WithPayment(ctx context.Context, paymentID uuid.UUID) context.Context {
	return context.WithValue(WithProviderConfig(ctx, uuid.Nil), paymentKey{}, paymentID)
}

// WithPaymentUnlessEvent is WithPayment for a read-back: a configuration that
// verified an event about the object is kept, it is known to see it.
func WithPaymentUnlessEvent(ctx context.Context, paymentID uuid.UUID) context.Context {
	if _, ok := ProviderConfigFromContext(ctx); ok {
		return ctx
	}
	return WithPayment(ctx, paymentID)
}

// PaymentFromContext returns the payment named by WithPayment, if any.
func PaymentFromContext(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(paymentKey{}).(uuid.UUID)
	return id, ok && id != uuid.Nil
}

// WithProviderConfig names the payment configuration a provider call must be
// made with. A refund webhook carries the configuration whose URL and secret
// verified it: reading the refund back with another configuration of the same
// organization (a live key for a test refund) would find nothing.
func WithProviderConfig(ctx context.Context, configID uuid.UUID) context.Context {
	return context.WithValue(ctx, providerConfigKey{}, configID)
}

// spokenForSQL limits payments (alias pi) to those the configuration of an
// event speaks for. arg is the placeholder of configArg(ctx).
func spokenForSQL(arg string) string {
	return ` AND (` + arg + `::uuid IS NULL OR ` + paymentmode.AcceptsConfigSQL("pi", arg) + `)`
}

// configArg is the configuration that verified the event, nil without one.
func configArg(ctx context.Context) *uuid.UUID {
	if id, ok := ProviderConfigFromContext(ctx); ok {
		return &id
	}
	return nil
}

// ProviderConfigFromContext returns the configuration named by
// WithProviderConfig, if any. A ModuleSource builds from it when present.
func ProviderConfigFromContext(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(providerConfigKey{}).(uuid.UUID)
	return id, ok && id != uuid.Nil
}
