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
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentmode"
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

// configSpeaksFor reports whether the configuration that verified the event
// (or read the answer back) speaks for the payment: same organization,
// provider and mode (paymentmode). An event no configuration of an
// organization verified (the platform secret, dev mode) is not judged.
func (h *Handler) configSpeaksFor(ctx context.Context, q *gen.Queries, route WebhookRoute, paymentIntentID uuid.UUID) (bool, error) {
	configID := route.ConfigID
	if configID == nil {
		configID = route.SignerConfigID
	}
	if configID == nil {
		return true, nil
	}
	var speaks bool
	err := q.DB().QueryRow(ctx, `SELECT `+paymentmode.AcceptsConfigSQL("pi", "$2")+` FROM payment_intents pi WHERE pi.id = $1`,
		paymentIntentID, *configID).Scan(&speaks)
	if err == nil && !speaks {
		h.warnOtherMode(*configID, paymentIntentID)
	}
	return speaks, err
}

func (h *Handler) warnOtherMode(configID, paymentIntentID uuid.UUID) {
	h.logger.Warn("webhook: the payment was started with a payment config of the other mode; nothing is written",
		slog.String("config_id", configID.String()),
		slog.String("payment_intent_id", paymentIntentID.String()),
	)
}

// otherModeResult answers like an unknown payment and is counted as rejected.
func otherModeResult(req webhookPaymentIntentRequest) *ApplyResult {
	return &ApplyResult{Outcome: ApplyNotOurs, EventType: req.EventType, Reason: "not an arena payment",
		ProviderPaymentID: req.ProviderPaymentID, metric: webhookOutcomeRejected}
}

// namesForeignPayment applies startedAfterDeletion and the mode rule to a
// refund or dispute event, which names its payment by the provider's charge
// reference. nil: the event may go on. A payment that is not known by the
// reference is left to the refund and dispute paths, which apply the mode rule
// to the payments they look at.
func (h *Handler) namesForeignPayment(ctx context.Context, route WebhookRoute, req webhookPaymentIntentRequest) (*ApplyResult, error) {
	ev := route.Event
	if route.ConfigID == nil || route.ExpectedOrgID == nil || ev == nil ||
		(ev.Kind != payments.EventRefundUpdated && !isDisputeEvent(ev)) {
		return nil, nil
	}
	var id uuid.UUID
	var createdAt time.Time
	var speaks bool
	err := h.paymentIntentQueries.DB().QueryRow(ctx, `
		SELECT pi.id, pi.created_at, `+paymentmode.AcceptsConfigSQL("pi", "$5")+` AS speaks FROM payment_intents pi
		 WHERE pi.org_id = $1 AND pi.provider = $2
		   AND ((NULLIF($3, '') IS NOT NULL AND (pi.provider_charge_ref = $3 OR pi.provider_payment_id = $3))
		        OR (NULLIF($4, '') IS NOT NULL AND EXISTS (SELECT 1 FROM refunds rf
		              WHERE rf.payment_intent_id = pi.id AND rf.provider = $2 AND rf.provider_refund_id = $4)))
		 ORDER BY speaks, pi.created_at LIMIT 1`,
		*route.ExpectedOrgID, route.Provider, strings.TrimSpace(ev.ProviderChargeRef), strings.TrimSpace(ev.ProviderRefundID), *route.ConfigID).
		Scan(&id, &createdAt, &speaks)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !speaks {
		h.warnOtherMode(*route.ConfigID, id)
		return otherModeResult(req), nil
	}
	if h.startedAfterDeletion(route, id, createdAt) {
		return &ApplyResult{Outcome: ApplyNotOurs, EventType: req.EventType, Reason: "not an arena payment", ProviderPaymentID: req.ProviderPaymentID}, nil
	}
	return nil, nil
}

// readBackModule is everything a verified event is read back with. Only a
// module that implements all of it gets a second key. The second group moves
// money or changes the payment: retiredModule passes it on to its own key only.
type readBackModule interface {
	payments.Module
	payments.RefundLookup
	payments.ChargeRefResolver
	payments.DisputeResponder
	payments.ReceiptFetcher

	payments.Refunder
	payments.HostedCheckoutExpirer
	payments.BalanceReader
	payments.ReceiptEmailUpdater
}

// retiredModule reads back with a retired configuration, and with the ones of
// the same mode the organization uses now when the provider refuses the
// retired key. The other key may belong to another provider account: only an
// answer that found the object counts.
type retiredModule struct {
	readBackModule
	inUse func(ctx context.Context) ([]readBackModule, error)
}

func keyRefused(err error) bool {
	return errors.Is(err, payments.ErrCredentialRefused) || errors.Is(err, payments.ErrDisputeNotWritable)
}

// finalAnswer reports whether the provider answered for good: the key is
// refused, or its account does not have the object. Anything else (no answer,
// 5xx, 429) may pass.
func finalAnswer(err error) bool {
	_, _, declined := payments.RefundDeclined(err)
	return declined || keyRefused(err) || errors.Is(err, payments.ErrDisputeNotFound) || errors.Is(err, payments.ErrRefundNotFound)
}

// withSecondKey makes the call with the retired key and, when that is
// refused, with the keys in use. The refusal is the outcome only when every
// key gave a final answer; a failure that may pass is returned as it is, so
// that the provider delivers the event again.
func withSecondKey[T any](ctx context.Context, m *retiredModule, call func(readBackModule) (T, error)) (T, error) {
	out, err := call(m.readBackModule)
	if err == nil || !keyRefused(err) {
		return out, err
	}
	others, lerr := m.inUse(ctx)
	if lerr != nil {
		return out, lerr
	}
	var temporary error
	for _, other := range others {
		second, serr := call(other)
		if serr == nil {
			return second, nil
		}
		if temporary == nil && !finalAnswer(serr) {
			temporary = serr
		}
	}
	if temporary != nil {
		return out, temporary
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
	r, err := withSecondKey(ctx, m, func(p readBackModule) (readBackModule, error) {
		_, err := p.GetDispute(ctx, id)
		return p, err
	})
	if err != nil {
		return nil, err
	}
	return r, nil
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
	return &retiredModule{readBackModule: own, inUse: func(ctx context.Context) ([]readBackModule, error) {
		rows, err := s.queries.ListPaymentProviderConfigsByOrg(ctx, cfg.OrgID)
		if err != nil {
			return nil, fmt.Errorf("payments: list the configurations in use: %w", err)
		}
		// Only the same mode: a test key does not speak for a live payment.
		var out []readBackModule
		for _, row := range rows {
			if row.ID == cfg.ID || !strings.EqualFold(row.Provider, cfg.Provider) || row.Mode != cfg.Mode || retiredConfigReason(row) != "" {
				continue
			}
			m, err := paymodules.Registry().Build(row.Provider, payments.SecretsFromJSON(row.Secrets), s.optsFor(row.Mode))
			if err != nil {
				continue
			}
			if r, ok := m.(readBackModule); ok {
				out = append(out, r)
			}
		}
		return out, nil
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
