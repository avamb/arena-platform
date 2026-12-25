// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: (inline) the payment configuration a payment was started with
// (migration 0265).

package gen

import (
	"context"

	"github.com/google/uuid"
)

// PaymentConfigRef is the payment configuration a payment was started with.
// Only a configuration of the same mode may settle the payment later
// (platform/paymentmode). The zero value: none is known.
type PaymentConfigRef struct {
	ID   uuid.UUID
	Mode string // "test" or "live"
}

// Ref is the reference of the configuration.
func (r PaymentProviderConfigRow) Ref() PaymentConfigRef {
	return PaymentConfigRef{ID: r.ID, Mode: r.Mode}
}

func (r PaymentConfigRef) id() *uuid.UUID {
	if r.ID == uuid.Nil {
		return nil
	}
	return &r.ID
}

func (r PaymentConfigRef) mode() *string {
	if r.Mode == "" {
		return nil
	}
	return &r.Mode
}

const setPaymentIntentConfig = `-- name: SetPaymentIntentConfig :exec
UPDATE payment_intents
   SET provider_config_id = $4, provider_mode = $5, updated_at = now()
 WHERE org_id = $1 AND provider = $2 AND provider_payment_id = $3
   AND state = 'created' AND hosted_checkout_url IS NULL
   AND (provider_config_id, provider_mode) IS DISTINCT FROM ($4::uuid, $5::text)`

// SetPaymentIntentConfig records the configuration a recorded attempt without
// a page is asked for with: the one in use may have changed since the attempt
// was recorded. An attempt whose page is known keeps its configuration.
func (q *Queries) SetPaymentIntentConfig(ctx context.Context, orgID uuid.UUID, provider, providerPaymentID string, cfg PaymentConfigRef) error {
	if cfg.ID == uuid.Nil {
		return nil
	}
	_, err := q.db.Exec(ctx, setPaymentIntentConfig, orgID, provider, providerPaymentID, cfg.id(), cfg.mode())
	return err
}
