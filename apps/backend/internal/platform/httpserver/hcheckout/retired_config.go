// retired_config.go — what a payment configuration that takes no new payments
// (switched off, incomplete, deleted) may still do: settle and read back the
// payments that were made on it.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// deletionGrace covers a checkout that read the configuration just before it
// was deleted and recorded its payment after.
const deletionGrace = 10 * time.Minute

// startedAfterDeletion reports whether a payment was started after the
// configuration that verified the event was deleted (deletionGrace on). Such a payment belongs to
// a configuration the organization uses now, which receives its own events.
func (h *Handler) startedAfterDeletion(route WebhookRoute, paymentIntentID uuid.UUID, createdAt time.Time) bool {
	if route.ConfigDeletedAt == nil || !createdAt.After(route.ConfigDeletedAt.Add(deletionGrace)) {
		return false
	}
	configID := ""
	if route.ConfigID != nil {
		configID = route.ConfigID.String()
	}
	h.logger.Warn("webhook: a deleted payment config received an event of a payment started after its deletion; nothing is written",
		slog.String("config_id", configID),
		slog.String("payment_intent_id", paymentIntentID.String()),
		slog.String("provider", route.Provider),
	)
	return true
}

// namesPaymentAfterDeletion is startedAfterDeletion for a refund or dispute
// event, which names its payment by the provider's charge reference. A payment
// that is not known by it is left to the refund and dispute paths.
func (h *Handler) namesPaymentAfterDeletion(ctx context.Context, route WebhookRoute) (bool, error) {
	ev := route.Event
	if route.ConfigDeletedAt == nil || route.ExpectedOrgID == nil || ev == nil ||
		(ev.Kind != payments.EventRefundUpdated && !isDisputeEvent(ev)) {
		return false, nil
	}
	var id uuid.UUID
	var createdAt time.Time
	err := h.paymentIntentQueries.DB().QueryRow(ctx, `
		SELECT pi.id, pi.created_at FROM payment_intents pi
		 WHERE pi.org_id = $1 AND pi.provider = $2
		   AND ((NULLIF($3, '') IS NOT NULL AND (pi.provider_charge_ref = $3 OR pi.provider_payment_id = $3))
		        OR (NULLIF($4, '') IS NOT NULL AND EXISTS (SELECT 1 FROM refunds rf
		              WHERE rf.payment_intent_id = pi.id AND rf.provider = $2 AND rf.provider_refund_id = $4)))
		 ORDER BY pi.created_at LIMIT 1`,
		*route.ExpectedOrgID, route.Provider, strings.TrimSpace(ev.ProviderChargeRef), strings.TrimSpace(ev.ProviderRefundID)).
		Scan(&id, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return h.startedAfterDeletion(route, id, createdAt), nil
}

// readBackModule is everything a verified event is read back with. Only a
// module that implements all of it gets a second key.
type readBackModule interface {
	payments.Module
	payments.RefundLookup
	payments.ChargeRefResolver
	payments.DisputeResponder
	payments.ReceiptFetcher
}

// retiredModule reads back with a retired configuration, and with the ones the
// organization uses now when the provider refuses the retired key. The other
// key may belong to another provider account: only an answer that found the
// object counts, anything else leaves the first refusal as the outcome.
type retiredModule struct {
	readBackModule
	inUse func(ctx context.Context) []readBackModule
}

func keyRefused(err error) bool {
	return errors.Is(err, payments.ErrCredentialRefused) || errors.Is(err, payments.ErrDisputeNotWritable)
}

func withSecondKey[T any](ctx context.Context, m *retiredModule, call func(readBackModule) (T, error)) (T, error) {
	out, err := call(m.readBackModule)
	if err == nil || !keyRefused(err) {
		return out, err
	}
	for _, other := range m.inUse(ctx) {
		if second, serr := call(other); serr == nil {
			return second, nil
		}
	}
	return out, err
}

func (m *retiredModule) RefundStatus(ctx context.Context, id string) (payments.RefundResult, error) {
	return withSecondKey(ctx, m, func(p readBackModule) (payments.RefundResult, error) { return p.RefundStatus(ctx, id) })
}

func (m *retiredModule) ResolveChargeRef(ctx context.Context, id string) (string, error) {
	return withSecondKey(ctx, m, func(p readBackModule) (string, error) { return p.ResolveChargeRef(ctx, id) })
}

func (m *retiredModule) GetDispute(ctx context.Context, id string) (payments.Dispute, error) {
	return withSecondKey(ctx, m, func(p readBackModule) (payments.Dispute, error) { return p.GetDispute(ctx, id) })
}

func (m *retiredModule) ChargeFacts(ctx context.Context, id string) (payments.ChargeFacts, error) {
	return withSecondKey(ctx, m, func(p readBackModule) (payments.ChargeFacts, error) { return p.ChargeFacts(ctx, id) })
}

// ResponderForDispute implements payments.DisputeKeyChooser. An answer to a
// dispute (its files, then the evidence that names them) goes through one key,
// so uploads and evidence have no second key of their own here.
func (m *retiredModule) ResponderForDispute(ctx context.Context, id string) (payments.DisputeResponder, error) {
	_, err := m.readBackModule.GetDispute(ctx, id)
	if err == nil {
		return m.readBackModule, nil
	}
	if keyRefused(err) {
		for _, other := range m.inUse(ctx) {
			if _, serr := other.GetDispute(ctx, id); serr == nil {
				return other, nil
			}
		}
	}
	return nil, err
}

func (m *retiredModule) CloseDispute(ctx context.Context, id, key string) (payments.Dispute, error) {
	return withSecondKey(ctx, m, func(p readBackModule) (payments.Dispute, error) { return p.CloseDispute(ctx, id, key) })
}

// retiredModuleFor wraps the module of a retired configuration. An active one,
// and a module without read-backs, is returned as it is.
func (s *RefundModuleSource) retiredModuleFor(cfg gen.PaymentProviderConfigRow, module payments.Module) payments.Module {
	own, ok := module.(readBackModule)
	if !ok || retiredConfigReason(cfg) == "" {
		return module
	}
	return &retiredModule{readBackModule: own, inUse: func(ctx context.Context) []readBackModule {
		rows, err := s.queries.ListPaymentProviderConfigsByOrg(ctx, cfg.OrgID)
		if err != nil {
			return nil
		}
		// The configuration of the same mode first: a test refund is not in a
		// live account.
		var same, others []readBackModule
		for _, row := range rows {
			if row.ID == cfg.ID || !strings.EqualFold(row.Provider, cfg.Provider) || retiredConfigReason(row) != "" {
				continue
			}
			m, err := paymodules.Registry().Build(row.Provider, payments.SecretsFromJSON(row.Secrets), s.optsFor(row.Mode))
			if err != nil {
				continue
			}
			if r, ok := m.(readBackModule); !ok {
				continue
			} else if row.Mode == cfg.Mode {
				same = append(same, r)
			} else {
				others = append(others, r)
			}
		}
		return append(same, others...)
	}}
}

var (
	_ readBackModule             = (*retiredModule)(nil)
	_ payments.DisputeKeyChooser = (*retiredModule)(nil)
)

// buildFromConfig builds the module from one named configuration of the
// organization (the one that verified a webhook), also when it was switched
// off or deleted since: the money moved through that provider account.
func (s *RefundModuleSource) buildFromConfig(ctx context.Context, orgID uuid.UUID, provider string, configID uuid.UUID) (payments.Module, error) {
	if s.queries == nil {
		return nil, fmt.Errorf("refunds: payment configurations are not available")
	}
	cfg, err := s.queries.GetPaymentProviderConfigByIDUnscoped(ctx, configID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (cfg.OrgID != orgID || !strings.EqualFold(cfg.Provider, provider))) {
		return nil, configGone()
	}
	if err != nil {
		return nil, fmt.Errorf("refunds: load payment configuration: %w", err)
	}
	module, err := paymodules.Registry().Build(provider, payments.SecretsFromJSON(cfg.Secrets), s.optsFor(cfg.Mode))
	if err != nil {
		return nil, err
	}
	return s.retiredModuleFor(cfg, module), nil
}
