package refunds

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentmode"
)

type providerConfigKey struct{}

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
