// allpay_reconcile.go — payment.allpay_reconcile
// (internal/platform/allpayreconcile, spec 39 §8): the hourly job that reads
// AllPay's own list of money movements and tells the operator what arena does
// not know, that a live login is in test mode, or that a configuration is not
// read any more. It only reads from AllPay and changes no payment, refund, dispute,
// order or ticket.
package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpayreconcile"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/clock"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// allPayReconcileOptions assembles the job's dependencies. Each configuration
// is read with its OWN credentials (an organization may have a test and a live
// one), and the job sees the adapter only as a Lister.
func allPayReconcileOptions(pool *pgxpool.Pool, cfg *config.Config, notifier opsalert.Notifier, logger *slog.Logger) allpayreconcile.Options {
	return allpayreconcile.Options{
		Store: allpayreconcile.NewPGStore(pool),
		Lister: func(c allpayreconcile.Config) allpayreconcile.Lister {
			return allpay.New(allpay.Config{
				Login:   c.Secrets[allpay.SecretMerchantID],
				APIKey:  c.Secrets[allpay.SecretKey],
				BaseURL: cfg.AllPayAPIBaseURL,
			})
		},
		// The ops bot, never the sales bot; one message per movement.
		Alerts: allpayreconcile.EngineAlerts{Engine: &opswatchdog.AlertEngine{
			Store:            opswatchdog.NewPGAlertStore(pool),
			Notifier:         notifier,
			Clock:            clock.New(),
			RenotifyInterval: allpayreconcile.AlertRenotify,
			Logger:           logger,
		}},
		// One open alert per configuration and cause, repeated at most daily.
		Standing: &opswatchdog.AlertEngine{
			Store:            opswatchdog.NewPGAlertStore(pool),
			Notifier:         notifier,
			Clock:            clock.New(),
			RenotifyInterval: allpayreconcile.StandingRenotify,
			Logger:           logger,
		},
		Scheduler: allpayreconcile.NewPGScheduler(pool),
		Logger:    logger,
	}
}

// registerAllPayReconcileHandler registers payment.allpay_reconcile.
func registerAllPayReconcileHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, notifier opsalert.Notifier, logger *slog.Logger) {
	reg.Register(allpayreconcile.JobType, allpayreconcile.NewHandler(allPayReconcileOptions(pool, cfg, notifier, logger)))
}

// scheduleAllPayReconcile seeds the first pass at start-up. Non-fatal: a late
// first pass only delays a report.
func scheduleAllPayReconcile(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := allpayreconcile.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial AllPay reconcile job", "error", err.Error())
	}
}
