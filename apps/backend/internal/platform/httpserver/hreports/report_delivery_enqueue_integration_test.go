//go:build integration

package hreports

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// TestEnqueueReportDelivery_HasTheLetterAttempts: the report is a letter, so
// it survives the same mail outage as the others.
func TestEnqueueReportDelivery_HasTheLetterAttempts(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	id := uuid.New()
	defer func() { _, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE payload->>'report_id' = $1`, id.String()) }()
	New(nil, pool, slog.New(slog.NewTextHandler(io.Discard, nil))).enqueueReportDeliveryJob(ctx, id)
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT max_attempts FROM worker_jobs WHERE payload->>'report_id' = $1`, id.String()).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != worker.LetterMaxAttempts {
		t.Fatalf("max_attempts = %d, want %d", attempts, worker.LetterMaxAttempts)
	}
}
