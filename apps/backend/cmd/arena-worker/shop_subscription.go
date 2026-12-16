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
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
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
	// The same modules arena-api's buyer routes build (httpserver).
	modules := httpserver.NewSubscriptionTokenModules(gen.New(pool), cfg)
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
	webhookURL := httpserver.SubscriptionWebhookURL(cfg)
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

// registerShopSubscriptionEmailHandler registers shop_subscription.email (spec
// 73 §7, stage S7b): the letters share the sender, templates and media of the
// other buyer letters; the unpaid-pause message goes to the organization's own
// sales chats through the sales bot (none without SALES_TELEGRAM_BOT_TOKEN).
// Without SHOP_SUBSCRIPTION_LINK_KEY the letters link the sign-in page instead
// of a signed link.
func registerShopSubscriptionEmailHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, deliveryOpts delivery.HandlerOptions, logger *slog.Logger) {
	reg.Register(shopsub.JobEmail, delivery.NewShopSubEmailHandler(delivery.ShopSubEmailOptions{
		HandlerOptions: deliveryOpts,
		DB:             pool,
		ShopBaseURL:    cfg.ShopPublicBaseURL,
		LinkKey:        cfg.ShopSubscriptionLinkKey,
		SalesChat:      buildSalesNotifier(pool, cfg, logger),
	}))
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
