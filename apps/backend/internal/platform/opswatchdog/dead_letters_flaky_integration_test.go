//go:build integration

package opswatchdog_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// flakyNotifier reports a failed delivery through SendConfirmed while down.
type flakyNotifier struct {
	mu   sync.Mutex
	down bool
	sent []string
}

func (f *flakyNotifier) setDown(v bool) { f.mu.Lock(); f.down = v; f.mu.Unlock() }

func (f *flakyNotifier) Send(ctx context.Context, text string) error {
	_ = f.SendConfirmed(ctx, text)
	return nil
}

func (f *flakyNotifier) SendConfirmed(_ context.Context, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errors.New("telegram down")
	}
	f.sent = append(f.sent, text)
	return nil
}

func (f *flakyNotifier) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func TestDeadLetters_LiveDB_FailedSendStaysBehindCursorAndGoesOutNextPass(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()

	notifier := &flakyNotifier{}
	handler := opswatchdog.NewHandler(opswatchdog.Options{
		Pool:     pool,
		Notifier: notifier,
		Logger:   quietTestLogger(),
	})
	if err := handler(ctx, nil); err != nil { // priming run seeds cursors
		t.Fatalf("priming run: %v", err)
	}

	jobType := "watchdog_test.flaky." + uuid.NewString()[:8]
	if _, err := pool.Exec(ctx, `
		INSERT INTO worker_dead_letter
		    (original_job_id, job_type, payload, attempts, last_error, original_created_at)
		VALUES ($1, $2, '{}', 10, 'boom', now())`,
		uuid.New(), jobType,
	); err != nil {
		t.Fatalf("seed worker_dead_letter row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM worker_dead_letter WHERE job_type = $1`, jobType)
	})

	notifier.setDown(true)
	if err := handler(ctx, nil); err != nil {
		t.Fatalf("run while Telegram is down: %v", err)
	}
	if got := countContaining(notifier.messages(), jobType); got != 0 {
		t.Fatalf("message delivered while down: %d", got)
	}

	notifier.setDown(false)
	if err := handler(ctx, nil); err != nil {
		t.Fatalf("run after recovery: %v", err)
	}
	if got := countContaining(notifier.messages(), jobType); got != 1 {
		t.Fatalf("after recovery messages = %d, want 1 (job must stay behind the cursor)", got)
	}
	if err := handler(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := countContaining(notifier.messages(), jobType); got != 1 {
		t.Fatalf("job re-sent after a confirmed delivery: %d", got)
	}
}
