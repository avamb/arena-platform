//go:build integration

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

func seedTestPool(t *testing.T) (*pgxpool.Pool, *config.Config, *slog.Logger) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cfg := &config.Config{AppEnv: config.EnvDevelopment, DefaultLocale: "en", BillingCollectSince: time.Now().Add(-24 * time.Hour)}
	return pool, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestSeedPeriodicJobs: every expected job is seeded, one whose only row is
// failed is seeded again, and a live chain never gets a second run.
func TestSeedPeriodicJobs(t *testing.T) {
	pool, cfg, lg := seedTestPool(t)
	ctx := context.Background()
	types := periodicJobTypes(cfg)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	wipe := func() { exec(`DELETE FROM worker_jobs WHERE job_type = ANY($1)`, types) }
	wantLive := func(what string) {
		t.Helper()
		for _, jt := range types {
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status IN ('pending', 'claimed')`, jt).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("%s: %s has %d live rows, want 1", what, jt, n)
			}
		}
	}
	wipe()
	t.Cleanup(wipe)
	seedPeriodicJobs(ctx, pool, cfg, lg)
	wantLive("empty queue")
	seedPeriodicJobs(ctx, pool, cfg, lg)
	wantLive("pending run")
	exec(`UPDATE worker_jobs SET status = 'claimed', claimed_at = now() WHERE job_type = ANY($1)`, types)
	seedPeriodicJobs(ctx, pool, cfg, lg)
	wantLive("claimed run")
	exec(`UPDATE worker_jobs SET status = 'failed' WHERE job_type = ANY($1)`, types)
	seedPeriodicJobs(ctx, pool, cfg, lg)
	wantLive("failed run")
}

// oneTypeQueue is the real queue restricted to one job type.
type oneTypeQueue struct {
	*worker.PGQueue
	pool    *pgxpool.Pool
	jobType string
}

func (q *oneTypeQueue) ClaimNext(ctx context.Context, id string) (*worker.Job, error) {
	j := &worker.Job{}
	err := q.pool.QueryRow(ctx, `
		UPDATE worker_jobs SET status = 'claimed', attempts = attempts + 1, claimed_at = now(), claimed_by = $1
		WHERE  id = (SELECT id FROM worker_jobs WHERE status = 'pending' AND scheduled_at <= now() AND job_type = $2
		             ORDER BY scheduled_at FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING id::text, job_type, payload, attempts, max_attempts`, id, q.jobType).
		Scan(&j.ID, &j.Type, &j.Payload, &j.Attempts, &j.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

func (q *oneTypeQueue) ReclaimStale(context.Context, time.Duration) (int, error) { return 0, nil }

// TestKeepPeriodicJobsSeeded_PanicsDoNotEndTheChain: a job that queues its next
// run after its work dies with its last attempt; the repeated seeding starts it
// again without a restart.
func TestKeepPeriodicJobsSeeded_PanicsDoNotEndTheChain(t *testing.T) {
	pool, cfg, lg := seedTestPool(t)
	types := periodicJobTypes(cfg)
	wipe := func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE job_type = ANY($1)`, types)
		_, _ = pool.Exec(context.Background(), `DELETE FROM worker_dead_letter WHERE job_type = $1`, refunds.JobType)
	}
	wipe()
	t.Cleanup(wipe)
	var calls atomic.Int32
	healthy := make(chan struct{}, 1)
	reg := worker.NewRegistry()
	reg.Register(refunds.JobType, func(context.Context, []byte) error {
		if calls.Add(1) <= 3 {
			panic("a pass died")
		}
		select {
		case healthy <- struct{}{}:
		default:
		}
		return nil
	})
	w, err := worker.New(worker.Options{
		Queue: &oneTypeQueue{PGQueue: worker.NewPGQueue(pool), pool: pool, jobType: refunds.JobType}, Registry: reg, Logger: lg,
		PollInterval: 10 * time.Millisecond, RetryBackoffBase: 10 * time.Millisecond, RetryBackoffMax: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	seedingEnded := make(chan struct{})
	go func() { _ = w.Run(ctx) }()
	go func() {
		keepPeriodicJobsSeeded(ctx, 100*time.Millisecond, func(ctx context.Context) { seedPeriodicJobs(ctx, pool, cfg, lg) })
		close(seedingEnded)
	}()
	select {
	case <-healthy:
	case <-time.After(30 * time.Second):
		t.Errorf("the chain ended after %d runs", calls.Load())
	}
	cancel()
	_ = w.Stop()
	select {
	case <-seedingEnded:
	case <-time.After(10 * time.Second):
		t.Error("the seeding did not stop with the context")
	}
}
