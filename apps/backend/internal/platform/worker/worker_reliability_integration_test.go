//go:build integration

package worker

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func reliabilityPool(t *testing.T) *pgxpool.Pool {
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
	return pool
}

// TestReclaimStale_ExhaustedJobIsDeadLettered: a job that kills its worker
// used to come back for ever, because only the worker compared attempts with
// max_attempts.
func TestReclaimStale_ExhaustedJobIsDeadLettered(t *testing.T) {
	pool := reliabilityPool(t)
	ctx := context.Background()
	jobType := "test.reclaim." + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1`, jobType)
		_, _ = pool.Exec(ctx, `DELETE FROM worker_dead_letter WHERE job_type = $1`, jobType)
	})
	claimed := func(attempts int, age string) (id string) {
		if err := pool.QueryRow(ctx, `INSERT INTO worker_jobs (job_type, payload, status, attempts, max_attempts, claimed_at, claimed_by)
			VALUES ($1, '{"n":1}', 'claimed', $2, 3, now() - $3::interval, 'gone') RETURNING id::text`, jobType, attempts, age).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return
	}
	last, retry, running := claimed(3, "2 hours"), claimed(2, "2 hours"), claimed(3, "1 second")

	n, err := NewPGQueue(pool).ReclaimStale(ctx, time.Hour)
	if err != nil || n < 2 {
		t.Fatalf("ReclaimStale = %d, %v; want at least the two stale rows", n, err)
	}
	for id, want := range map[string]string{last: "failed", retry: "pending", running: "claimed"} {
		var status string
		if err := pool.QueryRow(ctx, `SELECT status FROM worker_jobs WHERE id = $1::uuid`, id).Scan(&status); err != nil || status != want {
			t.Errorf("job is %q (%v), want %q", status, err, want)
		}
	}
	var dead int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_dead_letter WHERE job_type = $1 AND original_job_id = $2::uuid
		AND attempts = 3 AND last_error = 'worker stopped while running this job'`, jobType, last).Scan(&dead); err != nil || dead != 1 {
		t.Fatalf("dead letters = %d (%v), want 1", dead, err)
	}
}

// TestScheduleNext_KeepsOnePendingRow: a repeated call never forks the chain,
// a running row does not hide the next one, and the initial seed sees both.
func TestScheduleNext_KeepsOnePendingRow(t *testing.T) {
	pool := reliabilityPool(t)
	ctx := context.Background()
	jobType := "test.periodic." + uuid.NewString()
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1`, jobType) })
	count := func(status string) (n int) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND status = $2`, jobType, status).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Far in the future: no worker of another test takes the rows.
	at := time.Now().Add(24 * time.Hour)
	for range 3 {
		if err := ScheduleNext(ctx, pool, jobType, at); err != nil {
			t.Fatal(err)
		}
	}
	if n := count("pending"); n != 1 {
		t.Fatalf("pending rows = %d, want 1", n)
	}
	if _, err := pool.Exec(ctx, `UPDATE worker_jobs SET status = 'claimed', claimed_at = now() WHERE job_type = $1`, jobType); err != nil {
		t.Fatal(err)
	}
	if err := ScheduleInitial(ctx, pool, jobType); err != nil {
		t.Fatal(err)
	}
	if n := count("pending"); n != 0 {
		t.Fatalf("the initial seed added %d rows beside a running one", n)
	}
	if err := ScheduleNext(ctx, pool, jobType, at); err != nil {
		t.Fatal(err)
	}
	if n := count("pending"); n != 1 {
		t.Fatalf("pending rows beside the running one = %d, want 1", n)
	}
}
