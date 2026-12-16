// shop_subscription.go — the worker side of the shop subscription (spec
// 08_architecture/73_shop_subscription_execution_ru.md, stages S2 and S4):
// shop_subscription.capture_card reads the card of a paid first payment and
// saves it sealed; shop_subscription.cycle_sweep creates the cycles, charges
// the saved cards of the due ones and reads unknown charges back. Every
// charge outcome is applied through the payment webhook's own state machine
// (hcheckout.ApplyProviderEventTx).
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

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	paymodules "github.com/abhteam/arena_new/apps/backend/internal/app/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hshop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// registerShopSubscriptionHandlers registers shop_subscription.capture_card.
// Without SHOP_CARD_TOKEN_ENC_KEY the job still runs and switches the
// subscription to payment by link (no card can be stored).
func registerShopSubscriptionHandlers(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, alerts opsalert.Notifier, logger *slog.Logger) {
	vault, err := shopsub.NewCardVault(cfg.ShopCardTokenEncKey)
	if err != nil {
		logger.Error("shop subscription: SHOP_CARD_TOKEN_ENC_KEY is invalid; saved cards are switched off")
		vault = nil
	}
	modules := tokenModules{q: gen.New(pool), opts: payments.Options{
		StripeAPIBaseURL:  cfg.StripeAPIBaseURL,
		FlittAPIBaseURL:   cfg.FlittAPIBaseURL,
		AllPayAPIBaseURL:  cfg.AllPayAPIBaseURL,
		PayPlusAPIBaseURL: cfg.PayPlusAPIBaseURL,
	}}
	reg.Register(shopsub.JobCaptureCard, shopsub.NewCaptureCardHandler(shopsub.CardJobOptions{
		DB:      pool,
		Vault:   vault,
		Modules: modules,
		Logger:  logger,
	}))

	// shop_subscription.cycle_sweep (spec 73 §5.2, stage S4). The outcome of
	// every charge goes through the payment webhook's state machine, which
	// hands the attempt to the subscription core on the same transaction;
	// only what that path touches is wired.
	shopService := shop.New(pool, logger)
	q := gen.New(pool)
	apply := hcheckout.New(
		q, q, q, q, // checkoutQ, reservationQ, inventoryQ, paymentIntentQ
		nil, nil, nil, nil, nil, nil, // refundQ, promoQ, tierQ, ticketQ, channelQ, orgQ
		pool,
		logger,
		hcheckout.PricingRules{},
		"", "", // legacy-route webhook secrets: unused here
		nil, nil, nil,
	).WithShopPayments(shopService).WithCardVault(vault)
	base := strings.TrimRight(cfg.APIPublicBaseURL(), "/")
	webhookURL := func(configID uuid.UUID) string {
		if base == "" {
			return ""
		}
		return base + "/v1/payment-intents/webhook/" + configID.String()
	}
	reg.Register(shopsub.JobCycleSweep, shopsub.NewSweepHandler(shopsub.NewSweeper(shopsub.SweepOptions{
		Service: shopsub.NewService(shopsub.Options{DB: pool, Shop: shopService, Vault: vault, Modules: modules,
			Links: subscriptionLinkStarter(pool, cfg, shopService, logger), WebhookURL: webhookURL, Logger: logger}),
		Modules:       modules,
		Events:        chargeEvents{h: apply},
		WebhookURL:    webhookURL,
		Alerts:        alerts,
		DeclineAction: allpay.DeclineAction,
		// VERIFY-5 (gate G0) has not confirmed that AllPay's "no such order"
		// is final: such an attempt stays unknown for an operator.
		NotFoundIsFinal: false,
		Scheduler:       shopsub.PGSweepScheduler{DB: pool},
		Logger:          logger,
	})))
}

// subscriptionLinkStarter builds the payment-page starter of subscription
// links (spec 73 §6.1) from the same pieces arena-api uses for a storefront
// payment: the shop handler's own starter, return policy and receipt lines,
// with the per-organization credentials and the per-config callback URL.
// The worker has no localization bundle, so the page's purpose line is in
// English.
func subscriptionLinkStarter(pool *pgxpool.Pool, cfg *config.Config, shopService *shop.Service, logger *slog.Logger) shopsub.LinkStarter {
	q := gen.New(pool)
	starter := hfeed.NewStripePaymentStarter(q, q, cfg.StripeAPIBaseURL).
		WithFlitt(cfg.FlittAPIBaseURL, cfg.APIPublicBaseURL()).
		WithAllPay(cfg.AllPayAPIBaseURL).
		WithPayPlus(cfg.PayPlusAPIBaseURL)
	return hshop.New(hshop.Options{
		Service:      shopService,
		Logger:       logger,
		Payments:     starter,
		ReturnPolicy: httpserver.CheckoutReturnURLPolicy(cfg),
		Window:       httpserver.WidgetPaymentWindow(cfg),
		Grace:        httpserver.WidgetPaymentGrace(cfg),
	}).SubscriptionLinks()
}

// scheduleShopSubscriptionSweep seeds the first cycle sweep at start-up.
// Non-fatal: a late first run only delays the next charges.
func scheduleShopSubscriptionSweep(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := shopsub.ScheduleInitialSweep(ctx, pool); err != nil {
		logger.Warn("could not schedule the initial shop subscription cycle sweep", "error", err.Error())
	}
}

// chargeEvents applies a charge outcome arena learned itself through the
// per-configuration webhook route's state machine, scoped exactly like that
// route (only this organization's AllPay payments can move).
type chargeEvents struct {
	h *hcheckout.Handler
}

func (c chargeEvents) ApplyChargeEventTx(ctx context.Context, tx pgx.Tx, orgID, configID uuid.UUID, ev payments.NormalizedEvent) (bool, error) {
	res, err := c.h.ApplyProviderEventTx(ctx, tx, hcheckout.WebhookRoute{
		Kind:             observability.RouteKindConfig,
		ExpectedOrgID:    &orgID,
		ForeignEventIsOK: true,
		ExpectedProvider: shopsub.CardProvider,
		ConfigID:         &configID,
		Provider:         shopsub.CardProvider,
	}, ev)
	if err != nil {
		return false, err
	}
	return res.Outcome == hcheckout.ApplyProcessed, nil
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

// CurrentTokenModule is the AllPay configuration the organization takes
// payments on now (the same selection as every other payment of the org).
func (m tokenModules) CurrentTokenModule(ctx context.Context, orgID uuid.UUID) (shopsub.TokenModule, error) {
	cfg, perr := hcheckout.ResolveProviderConfig(ctx, m.q, orgID, shopsub.CardProvider)
	if perr != nil {
		if perr.Transient {
			return shopsub.TokenModule{}, fmt.Errorf("shop subscription: resolve the %s configuration: %s", shopsub.CardProvider, perr.Message)
		}
		return shopsub.TokenModule{}, fmt.Errorf("%w: %s", shopsub.ErrNoTokenModule, perr.Code)
	}
	return m.TokenModule(ctx, orgID, cfg.ID)
}
