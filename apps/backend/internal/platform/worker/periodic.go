package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Execer is the narrow write surface of a pool, a transaction or gen.DBTX.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// periodicMaxAttempts is max_attempts of one run of a periodic job. A run that
// spends them all ends only that run: the next one is already queued.
const periodicMaxAttempts = 3

// ScheduleNext queues the next run of a self-scheduling job unless a run of
// that type is already pending. A periodic handler calls it BEFORE its work,
// so a failing run never ends the chain, and the guard keeps a retry or a run
// repeated after a crash from starting a second chain. Two chains, if a race
// ever makes them, merge at the next run that finds the other one pending.
func ScheduleNext(ctx context.Context, db Execer, jobType string, at time.Time) error {
	const q = `
		INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		SELECT $1::text, '{}', $3, 'pending', $2::timestamptz
		WHERE  NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1 AND status = 'pending')`
	if _, err := db.Exec(ctx, q, jobType, at, periodicMaxAttempts); err != nil {
		return fmt.Errorf("worker: schedule next %s: %w", jobType, err)
	}
	return nil
}

// ScheduleInitial seeds the first run of a self-scheduling job at worker start
// unless one is already pending or running.
func ScheduleInitial(ctx context.Context, db Execer, jobType string) error {
	const q = `
		INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
		SELECT $1::text, '{}', $2, 'pending', now()
		WHERE  NOT EXISTS (SELECT 1 FROM worker_jobs WHERE job_type = $1 AND status IN ('pending', 'claimed'))`
	if _, err := db.Exec(ctx, q, jobType, periodicMaxAttempts); err != nil {
		return fmt.Errorf("worker: schedule initial %s: %w", jobType, err)
	}
	return nil
}
