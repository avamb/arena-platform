// job_retention.go — worker_jobs.cleanup (internal/platform/jobretention):
// the self-scheduling job that deletes finished worker_jobs rows after their
// retention period, so the queue table does not grow without bound.
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/jobretention"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/marketing"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/promoattempts"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// registerJobRetentionHandler registers worker_jobs.cleanup.
func registerJobRetentionHandler(reg *worker.Registry, pool *pgxpool.Pool, logger *slog.Logger) {
	reg.Register(jobretention.JobType, jobretention.NewHandler(jobretention.Options{
		Store:     jobretention.NewPGStore(pool),
		Scheduler: jobretention.NewPGScheduler(pool),
		Logger:    logger,
		// promo_code_attempts older than 90 days (migration 0166), guest list
		// deliveries whose moment is older than 90 days (migration 0187), and the
		// marketing consents whose evidence is no longer kept (spec 51-1, В-7).
		Extra: func(ctx context.Context, now time.Time) (string, int64, error) {
			if n, err := marketing.Purge(ctx, pool, now); err != nil {
				logger.Warn("worker jobs cleanup: marketing consent purge failed", "error", err.Error())
			} else if n > 0 {
				logger.Info("worker jobs cleanup: marketing consents purged", "deleted", n)
			}
			// The scanner app's copy journal (7 days) and download records (30 days), spec 69 MA-15.
			if n, err := scannerapp.PurgeCopyJournal(ctx, pool, now); err != nil {
				logger.Warn("worker jobs cleanup: scanner copy journal purge failed", "error", err.Error())
			} else if n > 0 {
				logger.Info("worker jobs cleanup: scanner copy journal purged", "deleted", n)
			}
			n, err := promoattempts.Purge(ctx, pool, now)
			if err != nil {
				return "promo_code_attempts", n, err
			}
			m, err := gen.New(pool).PurgeGuestListDeliveries(ctx, now)
			return "promo_code_attempts+guest_list_deliveries", n + m, err
		},
	}))
}

// scheduleJobRetention seeds the first worker_jobs.cleanup run at startup.
// Non-fatal: a delayed run only means finished rows stay a little longer.
func scheduleJobRetention(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) {
	if err := jobretention.ScheduleInitialJob(ctx, pool); err != nil {
		logger.Warn("could not schedule initial worker jobs cleanup job", "error", err.Error())
	}
}
