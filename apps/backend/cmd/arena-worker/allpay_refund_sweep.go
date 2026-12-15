// allpay_refund_sweep.go — refund.allpay_dashboard_sweep
// (internal/platform/allpayrefundsweep, spec 39 §8): the hourly job that finds
// refunds made in the AllPay dashboard, which AllPay never announces, and
// records them through the same dashboard-refund path and ticket policy as a
// provider's refund event (hcheckout's DashboardApply).
package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayrefundsweep"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/clock"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// allPayRefundSweepOptions assembles the sweep's dependencies. The engine and
// the module source are built exactly as refund.sweep's (buildRefundEngine);
// the apply step comes from a minimal hcheckout Handler holding only what
// DashboardApply touches (refund, ticket and inventory queries, the engine).
func allPayRefundSweepOptions(pool *pgxpool.Pool, cfg *config.Config, metrics *observability.Metrics, notifier opsalert.Notifier, logger *slog.Logger) allpayrefundsweep.Options {
	q := gen.New(pool)
	engine := buildRefundEngine(pool, cfg, metrics, logger)
	apply := hcheckout.New(
		nil,  // checkoutQ
		nil,  // reservationQ
		q,    // inventoryQ — capacity restore of cancelled tickets
		nil,  // paymentIntentQ
		q,    // refundQ — ticket cancellation
		nil,  // promoQ
		nil,  // tierQ
		q,    // ticketQ — review hold, artifact revocation
		nil,  // channelQ
		nil,  // orgQ
		pool, // pool (TxStarter)
		logger,
		hcheckout.PricingRules{},
		"", "", // webhook secrets: not used
		nil, nil, nil,
	).WithRefundEngine(engine).DashboardApply()
	return allpayrefundsweep.Options{
		Store:  allpayrefundsweep.NewPGStore(pool),
		Engine: engine,
		Modules: hcheckout.NewRefundModuleSource(q, payments.Options{
			AllPayAPIBaseURL: cfg.AllPayAPIBaseURL,
		}),
		Apply: apply,
		// One alert per payment and kind, repeated at most daily; the ops
		// bot, never the sales bot.
		Alerts: &opswatchdog.AlertEngine{
			Store:            opswatchdog.NewPGAlertStore(pool),
			Notifier:         notifier,
			Clock:            clock.New(),
			RenotifyInterval: allpayrefundsweep.AlertRenotify,
			Logger:           logger,
		},
		Scheduler: allpayrefundsweep.NewPGScheduler(pool),
		Logger:    logger,
	}
}

// registerAllPayRefundSweepHandler registers refund.allpay_dashboard_sweep.
func registerAllPayRefundSweepHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, metrics *observability.Metrics, notifier opsalert.Notifier, logger *slog.Logger) {
	reg.Register(allpayrefundsweep.JobType, allpayrefundsweep.NewHandler(allPayRefundSweepOptions(pool, cfg, metrics, notifier, logger)))
}

// scheduleAllPayRefundSweep seeds the first pass at start-up. Non-fatal: a
// late first pass only delays finding a dashboard refund.
func scheduleAllPayRefundSweep(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := allpayrefundsweep.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial AllPay refund sweep job", "error", err.Error())
	}
}
