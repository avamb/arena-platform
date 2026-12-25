package httpserver

// shop_subscription_service.go — the shop subscription core as arena-api
// builds it for the buyer's routes (spec 73 §8, stage S6b), with the SAME
// pieces arena-worker gives its sweep: the card vault (SHOP_CARD_TOKEN_ENC_KEY),
// the per-configuration card-saving modules, the per-configuration callback
// URL and the logger. The payment-link starter is the shop handler's own
// (hshop fills it). Both processes build the modules through
// NewSubscriptionTokenModules, so a card is read and charged the same way
// wherever the call starts.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// SubscriptionTokenModules builds an organization's card-saving module from
// the payment configuration the payment was made on (the one whose webhook
// confirmed it), never from whatever configuration is current when the job
// runs: a token belongs to the integration that issued it.
type SubscriptionTokenModules struct {
	q    *gen.Queries
	opts payments.Options
}

// NewSubscriptionTokenModules builds the modules over q with the provider
// test seams of cfg.
func NewSubscriptionTokenModules(q *gen.Queries, cfg *config.Config) SubscriptionTokenModules {
	m := SubscriptionTokenModules{q: q}
	if cfg != nil {
		m.opts = payments.Options{
			StripeAPIBaseURL:  cfg.StripeAPIBaseURL,
			FlittAPIBaseURL:   cfg.FlittAPIBaseURL,
			AllPayAPIBaseURL:  cfg.AllPayAPIBaseURL,
			PayPlusAPIBaseURL: cfg.PayPlusAPIBaseURL,
		}
	}
	return m
}

// TokenModule is the module of one configuration (shopsub.TokenModules).
func (m SubscriptionTokenModules) TokenModule(ctx context.Context, orgID, configID uuid.UUID) (shopsub.TokenModule, error) {
	cfg, err := m.q.GetPaymentProviderConfigByID(ctx, configID, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return shopsub.TokenModule{}, fmt.Errorf("%w: configuration %s is gone", shopsub.ErrNoTokenModule, configID)
	}
	if err != nil {
		return shopsub.TokenModule{}, fmt.Errorf("shop subscription: read payment configuration %s: %w", configID, err)
	}
	if cfg.DeletedAt != nil || !cfg.IsActive || !strings.EqualFold(cfg.Provider, shopsub.CardProvider) {
		return shopsub.TokenModule{}, fmt.Errorf("%w: configuration %s is deleted, inactive or not %s",
			shopsub.ErrNoTokenModule, configID, shopsub.CardProvider)
	}
	opts := m.opts
	opts.Mode = cfg.Mode
	module, err := paymodules.Registry().Build(shopsub.CardProvider, payments.SecretsFromJSON(cfg.Secrets), opts)
	if err != nil {
		return shopsub.TokenModule{}, fmt.Errorf("shop subscription: build the %s module (config %s): %w", shopsub.CardProvider, cfg.ID, err)
	}
	charger, ok := module.(payments.TokenCharger)
	if !ok {
		return shopsub.TokenModule{}, fmt.Errorf("%w: module %T cannot save cards", shopsub.ErrNoTokenModule, module)
	}
	return shopsub.TokenModule{Charger: charger, ConfigID: cfg.ID, Live: strings.EqualFold(cfg.Mode, "live")}, nil
}

// CurrentTokenModule is the AllPay configuration the organization takes
// payments on now: the sale selection, for a new card and for a renewal
// charge alike, because both sell goods.
func (m SubscriptionTokenModules) CurrentTokenModule(ctx context.Context, orgID uuid.UUID) (shopsub.TokenModule, error) {
	return m.resolvedTokenModule(ctx, orgID, hcheckout.ResolveSaleProviderConfig)
}

// IssuedLinkModule is the AllPay configuration payment links that already
// exist are closed through.
func (m SubscriptionTokenModules) IssuedLinkModule(ctx context.Context, orgID uuid.UUID) (shopsub.TokenModule, error) {
	return m.resolvedTokenModule(ctx, orgID, hcheckout.ResolveProviderConfig)
}

func (m SubscriptionTokenModules) resolvedTokenModule(ctx context.Context, orgID uuid.UUID,
	resolve func(context.Context, *gen.Queries, uuid.UUID, string) (gen.PaymentProviderConfigRow, *hcheckout.ProviderConfigError),
) (shopsub.TokenModule, error) {
	cfg, perr := resolve(ctx, m.q, orgID, shopsub.CardProvider)
	if perr != nil {
		if perr.Transient {
			return shopsub.TokenModule{}, fmt.Errorf("shop subscription: resolve the %s configuration: %s", shopsub.CardProvider, perr.Message)
		}
		return shopsub.TokenModule{}, fmt.Errorf("%w: %s", shopsub.ErrNoTokenModule, perr.Code)
	}
	return m.TokenModule(ctx, orgID, cfg.ID)
}

// SubscriptionWebhookURL is the per-configuration callback a capture page or
// a charge reports to ("" without a public API address).
func SubscriptionWebhookURL(cfg *config.Config) func(configID uuid.UUID) string {
	base := ""
	if cfg != nil {
		base = strings.TrimRight(cfg.APIPublicBaseURL(), "/")
	}
	return func(configID uuid.UUID) string {
		if base == "" {
			return ""
		}
		return base + "/v1/payment-intents/webhook/" + configID.String()
	}
}

// shopSubscriptionOptions are the subscription core's options for the
// buyer's routes; nil without a raw pool (unit-test servers answer 503).
func (s *Server) shopSubscriptionOptions() *shopsub.Options {
	if s.pgxPool == nil {
		return nil
	}
	return &shopsub.Options{
		DB:         s.pgxPool,
		Shop:       shop.New(s.pgxPool, s.logger),
		Vault:      s.shopCardVault(),
		Modules:    NewSubscriptionTokenModules(gen.New(s.pgxPool), s.cfg),
		WebhookURL: SubscriptionWebhookURL(s.cfg),
		Logger:     s.logger,
	}
}

// shopSubscriptionLinkKey is SHOP_SUBSCRIPTION_LINK_KEY ("" without a config).
func (s *Server) shopSubscriptionLinkKey() string {
	if s.cfg == nil {
		return ""
	}
	return s.cfg.ShopSubscriptionLinkKey
}
