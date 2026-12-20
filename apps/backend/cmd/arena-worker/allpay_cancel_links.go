// allpay_cancel_links.go — payment.allpay_cancel_links
// (internal/platform/allpaylinkcancel, spec 39 §7): the job that closes the
// AllPay payment links of cancelled and expired orders. It runs after the
// seats and goods are already free and changes no payment, order or hold.
package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/allpaylinkcancel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// allPayCancelLinksOptions assembles the job's dependencies. The module comes
// from the same configuration choice a payment page is created with.
func allPayCancelLinksOptions(pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) allpaylinkcancel.Options {
	modules := hcheckout.NewRefundModuleSource(gen.New(pool), payments.Options{AllPayAPIBaseURL: cfg.AllPayAPIBaseURL})
	return allpaylinkcancel.Options{
		Store: allpaylinkcancel.NewPGStore(pool),
		Canceller: func(ctx context.Context, orgID uuid.UUID) (allpaylinkcancel.Canceller, error) {
			mod, err := modules.Build(ctx, orgID, allpay.Name)
			if err != nil {
				return nil, err
			}
			c, ok := mod.(allpaylinkcancel.Canceller)
			if !ok {
				return nil, fmt.Errorf("module %T cannot cancel a payment link", mod)
			}
			return c, nil
		},
		Scheduler: allpaylinkcancel.NewPGScheduler(pool),
		Logger:    logger,
	}
}

// registerAllPayCancelLinksHandler registers payment.allpay_cancel_links.
func registerAllPayCancelLinksHandler(reg *worker.Registry, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	reg.Register(allpaylinkcancel.JobType, allpaylinkcancel.NewHandler(allPayCancelLinksOptions(pool, cfg, logger)))
}

// scheduleAllPayCancelLinks seeds the first pass at start-up. Non-fatal: an
// unclosed link only lives until its own expiry time.
func scheduleAllPayCancelLinks(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := allpaylinkcancel.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial AllPay link cancel job", "error", err.Error())
	}
}
