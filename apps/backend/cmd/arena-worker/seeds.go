package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	billingcollect "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/collect"
	billingrate "github.com/abhteam/arena_new/apps/backend/internal/platform/billing/rate"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/cartreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/contactform"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/conversions"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/doorreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventwatch"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/guestlist"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/guestlistteam"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/idempotency"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/onboarding"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/reservationexpiry"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanreport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/tierchain"
	venueplangenerate "github.com/abhteam/arena_new/apps/backend/internal/platform/venueplan/generate"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

const (
	// reseedInterval is how soon a periodic job whose chain ended runs again.
	reseedInterval = 5 * time.Minute
	// seedTimeout bounds one pass over all seeds.
	seedTimeout = time.Minute
)

// seedPeriodicJobs queues a run of every periodic job that has no pending or
// claimed row. A live chain always has one, so repeating the pass adds nothing
// to it. No failure is fatal: the next pass tries again. A new periodic job
// goes here and into periodicJobTypes (TestSeedPeriodicJobs compares them).
func seedPeriodicJobs(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, seedTimeout)
	defer cancel()
	seeds := []struct {
		job  string
		seed func(context.Context, *pgxpool.Pool) error
	}{
		{idempotency.CleanupJobType, idempotency.ScheduleInitialCleanupJob},
		{ordering.ExpireSweepJobType, ordering.ScheduleInitialExpireSweepJob},
		{conversions.JobType, conversions.ScheduleInitialJob},
		{reservationexpiry.JobType, reservationexpiry.ScheduleInitialJob},
		{delivery.JobTypeRedeliverSweep, func(ctx context.Context, pool *pgxpool.Pool) error {
			return worker.ScheduleInitial(ctx, pool, delivery.JobTypeRedeliverSweep)
		}},
		{cartreminder.JobTypeSweep, cartreminder.ScheduleInitialJob},
		{tierchain.JobType, tierchain.ScheduleInitialJob},
		{onboarding.JobTypeSweep, onboarding.ScheduleInitialSweep},
		{venueplangenerate.JobTypeSweep, venueplangenerate.ScheduleInitialSweep},
		{contactform.PurgeJobType, contactform.ScheduleInitialPurge},
		{eventwatch.JobType, eventwatch.ScheduleInitialJob},
		{salesalert.JobType, salesalert.ScheduleInitialJob},
		{guestlist.JobType, guestlist.ScheduleInitialJob},
		{guestlistteam.JobType, guestlistteam.ScheduleInitialJob},
		{scanreport.JobType, scanreport.ScheduleInitialJob},
		{doorreminder.JobType, doorreminder.ScheduleInitialJob},
		{opswatchdog.JobType, opswatchdog.ScheduleInitialJob},
	}
	for _, s := range seeds {
		if err := s.seed(ctx, pool); err != nil {
			logger.Warn("could not seed a periodic job", "job_type", s.job, "error", err.Error())
		}
	}
	scheduleRefundSweep(ctx, pool, logger)
	scheduleAllPayRefundSweep(ctx, pool, logger)
	scheduleAllPayReconcile(ctx, pool, logger)
	scheduleAllPayCancelLinks(ctx, pool, logger)
	schedulePaymentRecover(ctx, pool, logger)
	schedulePaymentUnconfirmed(ctx, pool, logger)
	scheduleHoldClose(ctx, pool, logger)
	scheduleAnalyticsJobs(ctx, pool, logger)
	scheduleReferralSweep(ctx, pool, logger)
	scheduleDisputeWatch(ctx, pool, logger)
	schedulePaymentDomainsSweep(ctx, pool, cfg, logger)
	scheduleShopSweep(ctx, pool, logger)
	scheduleShopSubscriptionSweep(ctx, pool, logger)
	scheduleJobRetention(ctx, pool, logger)

	// The billing jobs run only once the owner names the date X
	// (BILLING_COLLECT_SINCE); without it nothing is seeded.
	if !cfg.BillingCollectSince.IsZero() {
		if err := billingcollect.ScheduleInitialJob(ctx, pool); err != nil {
			logger.Warn("could not schedule initial billing collect job", "error", err.Error())
		}
		if err := billingrate.ScheduleInitialJob(ctx, pool); err != nil {
			logger.Warn("could not schedule initial billing rate job", "error", err.Error())
		}
	}
	scheduleBillingReconcile(ctx, pool, cfg, logger)
}

// keepPeriodicJobsSeeded runs seed at once and then every interval until the
// context ends.
func keepPeriodicJobsSeeded(ctx context.Context, interval time.Duration, seed func(context.Context)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for ctx.Err() == nil {
		seed(ctx)
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}
