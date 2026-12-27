//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scanreport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// brokenDB fails every query (cancelled context) while it is on, except the
// queue's own INSERT INTO worker_jobs and the lock some jobs take around it:
// "the job's tables are unavailable, the queue works".
type brokenDB struct{ on atomic.Bool }

func (b *brokenDB) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	s := strings.ToLower(strings.TrimSpace(d.SQL))
	if !b.on.Load() || strings.Contains(s, "insert into worker_jobs") ||
		s == "select pg_advisory_xact_lock(hashtext($1))" || strings.HasPrefix(s, "begin") ||
		strings.HasPrefix(s, "commit") || strings.HasPrefix(s, "rollback") {
		return ctx
	}
	c, cancel := context.WithCancel(ctx)
	cancel()
	return c
}

func (b *brokenDB) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestPeriodicJobs_SurviveFailures runs every self-scheduling handler of the
// worker through three failures in a row and a recovery: the chain must go on
// and there must be exactly one next run, never two. It also keeps
// periodicJobTypes equal to what the handlers really schedule.
func TestPeriodicJobs_SurviveFailures(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	broken := &brokenDB{}
	pc.ConnConfig.Tracer = broken
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{AppEnv: config.EnvDevelopment, DefaultLocale: "en", BillingCollectSince: time.Now().Add(-24 * time.Hour)}
	metrics, err := observability.New(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	reg := worker.NewRegistry()
	ops := opsalert.New("", "", "", lg)
	registerBuiltinHandlers(reg, pool, cfg, metrics, nil, lg)
	registerOpsWatchdogHandler(reg, pool, cfg, ops, lg)
	sales := buildSalesNotifier(pool, cfg, lg)
	registerEventWatchHandler(reg, pool, cfg, sales, lg)
	reg.Register(scanreport.JobType, scanreport.New(scanreport.Options{Pool: pool, Announcer: sales, Logger: lg, Interval: scanreport.DefaultInterval}).Handler())
	registerDoorReminderHandler(reg, pool, cfg, lg)
	registerSalesAlertWatch(reg, pool, sales, lg)
	registerContactFormHandler(reg, pool, cfg, sales, ops, lg)
	registerOnboardingHandlers(reg, pool, cfg, ops, lg)
	registerRefundSweepHandler(reg, pool, cfg, metrics, ops, lg)
	registerAllPayRefundSweepHandler(reg, pool, cfg, metrics, ops, lg)
	registerAllPayReconcileHandler(reg, pool, cfg, ops, lg)
	registerAllPayCancelLinksHandler(reg, pool, cfg, lg)
	registerShopSubscriptionHandlers(reg, pool, cfg, ops, lg)
	registerReferralHandlers(reg, pool, cfg, metrics, sales, lg)
	registerDisputeHandlers(reg, pool, cfg, sales, ops, buildEmailSender(cfg, lg), lg)
	registerPaymentDomainsHandlers(reg, pool, cfg, lg)
	registerVenuePlanGenerateHandler(reg, pool, cfg, nil, lg)
	registerPaymentRecoverHandler(reg, pool, cfg, lg)
	registerPaymentUnconfirmedHandler(reg, pool, cfg, lg)
	registerHoldCloseHandlers(reg, pool, cfg, metrics, lg)
	registerBillingReconcileHandler(reg, pool, cfg, metrics, ops, lg)
	registerJobRetentionHandler(reg, pool, lg)
	registerAnalyticsHandlers(reg, pool, cfg, metrics, ops, lg)

	pending := func(jt string) (n int) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status = 'pending'`, jt).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	wipe := func(jt string) {
		if _, err := pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1`, jt); err != nil {
			t.Fatal(err)
		}
	}
	call := func(jt string) (err error) {
		h, ok := reg.Lookup(jt)
		if !ok {
			t.Fatalf("%s is expected to be periodic but has no handler", jt)
		}
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		c, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		return h(c, []byte(`{}`))
	}

	expected := periodicJobTypes(cfg)
	for _, jt := range expected {
		wipe(jt)
		if err := call(jt); err != nil {
			t.Errorf("%s: healthy run: %v", jt, err)
		}
		if n := pending(jt); n != 1 {
			t.Errorf("%s: %d next runs after a healthy run, want 1", jt, n)
		}

		wipe(jt)
		broken.on.Store(true)
		for range 3 {
			_ = call(jt)
		}
		broken.on.Store(false)
		if n := pending(jt); n != 1 {
			t.Errorf("%s: %d next runs after three failures, want 1", jt, n)
		}
		if err := call(jt); err != nil {
			t.Errorf("%s: run after the recovery: %v", jt, err)
		}
		if n := pending(jt); n != 1 {
			t.Errorf("%s: %d next runs after the recovery, want 1", jt, n)
		}
	}

	// Nothing else schedules itself: a periodic job missing from the list
	// would never be watched.
	for _, jt := range reg.Types() {
		if slices.Contains(expected, jt) {
			continue
		}
		wipe(jt)
		_ = call(jt)
		if n := pending(jt); n != 0 {
			t.Errorf("%s schedules itself but is not in periodicJobTypes", jt)
		}
	}
	for _, jt := range expected {
		wipe(jt)
	}
	for _, jt := range letterJobTypes() {
		if _, ok := reg.Lookup(jt); !ok {
			t.Errorf("letterJobTypes names %s, which has no handler", jt)
		}
	}
}

// TestPeriodicJobTypes_FollowBillingSwitch: without the date X the billing
// jobs are not seeded, so the watchdog must not expect them.
func TestPeriodicJobTypes_FollowBillingSwitch(t *testing.T) {
	off := periodicJobTypes(&config.Config{})
	on := periodicJobTypes(&config.Config{BillingCollectSince: time.Now()})
	if len(on) != len(off)+7 {
		t.Fatalf("billing adds %d jobs, want 7", len(on)-len(off))
	}
	for _, jt := range off {
		if strings.HasPrefix(jt, "billing.") {
			t.Errorf("%s is expected although billing is off", jt)
		}
	}
}
