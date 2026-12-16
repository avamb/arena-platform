// shop_subscription.go — the worker side of the shop subscription (spec
// 08_architecture/73_shop_subscription_execution_ru.md, stage S2):
// shop_subscription.capture_card reads the card of a paid first payment and
// saves it sealed. Nothing here charges a card: the charge sweep comes with
// stage S4.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// registerShopSubscriptionHandlers registers shop_subscription.capture_card.
// Without SHOP_CARD_TOKEN_ENC_KEY the job still runs and switches the
// subscription to payment by link (no card can be stored).
func registerShopSubscriptionHandlers(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	vault, err := shopsub.NewCardVault(cfg.ShopCardTokenEncKey)
	if err != nil {
		logger.Error("shop subscription: SHOP_CARD_TOKEN_ENC_KEY is invalid; saved cards are switched off")
		vault = nil
	}
	reg.Register(shopsub.JobCaptureCard, shopsub.NewCaptureCardHandler(shopsub.CardJobOptions{
		DB:    pool,
		Vault: vault,
		Modules: tokenModules{q: gen.New(pool), opts: payments.Options{
			StripeAPIBaseURL:  cfg.StripeAPIBaseURL,
			FlittAPIBaseURL:   cfg.FlittAPIBaseURL,
			AllPayAPIBaseURL:  cfg.AllPayAPIBaseURL,
			PayPlusAPIBaseURL: cfg.PayPlusAPIBaseURL,
		}},
		Logger: logger,
	}))
}

// tokenModules builds an organization's card-saving module from the payment
// configuration the payment was made on (the one whose webhook confirmed it),
// never from whatever configuration is current when the job runs: a token
// belongs to the integration that issued it.
type tokenModules struct {
	q    *gen.Queries
	opts payments.Options
}

func (m tokenModules) TokenModule(ctx context.Context, orgID, configID uuid.UUID) (shopsub.TokenModule, error) {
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
