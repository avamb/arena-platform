// payment_unconfirmed.go — payment.unconfirmed_check
// (internal/platform/paymentunconfirmed): asks the providers about payments
// arena holds as not paid. It only writes its own table; ops.watchdog alerts.
package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/paymentunconfirmed"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// registerPaymentUnconfirmedHandler registers payment.unconfirmed_check.
func registerPaymentUnconfirmedHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	reg.Register(paymentunconfirmed.JobType, paymentunconfirmed.NewHandler(paymentunconfirmed.Options{
		Store:     paymentunconfirmed.NewPGStore(pool),
		Scheduler: paymentunconfirmed.NewPGScheduler(pool),
		Modules: payments.Options{
			StripeAPIBaseURL:  cfg.StripeAPIBaseURL,
			FlittAPIBaseURL:   cfg.FlittAPIBaseURL,
			AllPayAPIBaseURL:  cfg.AllPayAPIBaseURL,
			PayPlusAPIBaseURL: cfg.PayPlusAPIBaseURL,
		},
		Logger: logger,
	}))
}

// schedulePaymentUnconfirmed seeds the first run at start-up. Non-fatal: the
// job settles nothing, only alerts wait.
func schedulePaymentUnconfirmed(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := paymentunconfirmed.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial payment check job", "error", err.Error())
	}
}
