// allpay_cancel_links.go — payment.allpay_cancel_links
// (internal/platform/allpaylinkcancel, spec 39 §7): the job that closes the
// AllPay payment links of cancelled and expired orders. It runs after the
// seats and goods are already free. A payment AllPay turns out to have taken is
// settled like its lost notification (httpserver.AllPayCancelLinksOptions).
package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// registerAllPayCancelLinksHandler registers payment.allpay_cancel_links.
func registerAllPayCancelLinksHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	reg.Register(allpaylinkcancel.JobType, allpaylinkcancel.NewHandler(
		httpserver.AllPayCancelLinksOptions(pool, httpserver.NewPaymentRecoverer(pool, cfg, logger), logger)))
}

// scheduleAllPayCancelLinks seeds the first pass at start-up. Non-fatal: the
// next start seeds it again.
func scheduleAllPayCancelLinks(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := allpaylinkcancel.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial AllPay link cancel job", "error", err.Error())
	}
}
