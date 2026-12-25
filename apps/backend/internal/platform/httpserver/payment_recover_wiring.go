// payment_recover_wiring.go — the checkout.payment_recover job as arena-worker
// runs it. The constructor lives here, not in cmd/arena-worker, so that the
// integration tests of this package exercise the worker's own wiring.
package httpserver

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hfeed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// NewPaymentRecoverer assembles the recovery from the same pieces arena-api
// uses: the hosted payment starter (per-organization credentials, provider
// test seams, the per-config callback URL) and the payment webhook handler.
func NewPaymentRecoverer(pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) *hfeed.PaymentRecoverer {
	q := gen.New(pool)
	starter := hfeed.NewStripePaymentStarter(q, q, cfg.StripeAPIBaseURL).
		WithFlitt(cfg.FlittAPIBaseURL, cfg.APIPublicBaseURL()).
		WithAllPay(cfg.AllPayAPIBaseURL).
		WithPayPlus(cfg.PayPlusAPIBaseURL)
	// Wired is everything applying a payment touches in arena-api
	// (checkoutHandler): the queries and the pool, the shop for the goods of
	// the cart, the life of a re-acquired hold, and orgQ with the module
	// options, which close the other open payment pages of a paid checkout.
	// Not wired, because a read-back payment never reaches it: disputes,
	// refund events and saved cards have their own events, promo attempts and
	// row access belong to HTTP routes, and the webhook metrics count
	// provider deliveries. A late payment only records its refund here;
	// refund.sweep sends it. Tickets and letters are jobs and outbox events
	// written on the payment's transaction.
	webhook := hcheckout.New(
		q, q, q, q, // checkoutQ, reservationQ, inventoryQ, paymentIntentQ
		nil, nil, nil, nil, nil, // refundQ, promoQ, tierQ, ticketQ, channelQ
		q, // orgQ
		pool,
		logger,
		hcheckout.PricingRules{},
		"", "", // legacy-route webhook secrets: unused here
		nil, nil, nil,
	).WithShopPayments(shop.New(pool, logger)).
		WithLatePaymentHold(WidgetPaymentWindow(cfg), WidgetPaymentGrace(cfg)).
		WithModuleOptions(payments.Options{
			StripeAPIBaseURL:  cfg.StripeAPIBaseURL,
			FlittAPIBaseURL:   cfg.FlittAPIBaseURL,
			AllPayAPIBaseURL:  cfg.AllPayAPIBaseURL,
			PayPlusAPIBaseURL: cfg.PayPlusAPIBaseURL,
		})
	return &hfeed.PaymentRecoverer{
		Store:    hfeed.NewPaymentRecoverStore(pool),
		Provider: starter,
		Apply: func(ctx context.Context, src hcheckout.ConfirmedPaymentSource, ev payments.NormalizedEvent) error {
			_, _, err := webhook.ApplyProviderConfirmedPayment(ctx, src, ev)
			return err
		},
		ReturnURLs: CheckoutReturnURLPolicy(cfg),
		Grace:      WidgetPaymentGrace(cfg),
		Logger:     logger,
	}
}
