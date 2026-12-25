//go:build integration

package opswatchdog_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

// queueRun runs one watchdog pass and returns its messages.
func queueRun(t *testing.T, opts opswatchdog.Options) []string {
	t.Helper()
	n := &recordingNotifier{}
	opts.Pool, opts.Notifier, opts.Logger = connectWatchdogTestDB(t), n, quietTestLogger()
	if err := opswatchdog.NewHandler(opts)(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	return n.messages()
}

func TestQueueChecks_OutboxStalled(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	open := func() (n int) {
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM ops_alerts WHERE fingerprint = 'outbox_stalled:oldest' AND resolved_at IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Events other tests left behind would hide the difference.
	exec(`UPDATE outbox_events SET processed_at = now() WHERE processed_at IS NULL AND dead_lettered_at IS NULL`)
	exec(`DELETE FROM ops_alerts WHERE fingerprint LIKE 'outbox_stalled:%'`)
	id := uuid.New()
	t.Cleanup(func() { exec(`DELETE FROM outbox_events WHERE id = $1`, id) })

	// Waiting for its own retry time is not a stall, however old the event is.
	exec(`INSERT INTO outbox_events (id, aggregate_type, aggregate_id, event_type, occurred_at, attempts, next_attempt_at)
		VALUES ($1, 'test', 'x', 'test.stalled', now() - interval '5 hours', 4, now() + interval '30 minutes')`, id)
	queueRun(t, opswatchdog.Options{})
	if open() != 0 {
		t.Fatal("alert for an event that waits for its retry")
	}
	exec(`UPDATE outbox_events SET next_attempt_at = now() - interval '9 minutes' WHERE id = $1`, id)
	queueRun(t, opswatchdog.Options{})
	if open() != 0 {
		t.Fatal("alert before ten minutes")
	}
	exec(`UPDATE outbox_events SET next_attempt_at = now() - interval '11 minutes' WHERE id = $1`, id)
	if msgs := queueRun(t, opswatchdog.Options{}); open() != 1 || countContaining(msgs, "outbox events are not being delivered") != 1 {
		t.Fatalf("no alert for a stalled outbox: %v", msgs)
	}
	exec(`UPDATE outbox_events SET processed_at = now() WHERE id = $1`, id)
	if msgs := queueRun(t, opswatchdog.Options{}); open() != 0 || countContaining(msgs, "resolved") == 0 {
		t.Fatalf("the alert was not resolved: %v", msgs)
	}
}

func TestQueueChecks_PeriodicJobWithoutNextRun(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	gone, alive := "test.gone."+uuid.NewString(), "test.alive."+uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type IN ($1, $2)`, gone, alive)
		_, _ = pool.Exec(ctx, `DELETE FROM ops_alerts WHERE fingerprint LIKE 'periodic_job_lost:test.%'`)
	})
	insert := func(jt, status string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO worker_jobs (job_type, status, claimed_at, scheduled_at)
			VALUES ($1, $2, now(), now() + interval '1 day')`, jt, status); err != nil {
			t.Fatal(err)
		}
	}
	insert(alive, "claimed")
	insert(gone, "failed")
	opts := opswatchdog.Options{PeriodicJobTypes: []string{gone, alive}}
	msgs := queueRun(t, opts)
	if countContaining(msgs, "periodic job "+gone+" has no next run") != 1 || countContaining(msgs, alive) != 0 {
		t.Fatalf("messages = %v", msgs)
	}
	if again := queueRun(t, opts); countContaining(again, gone) != 0 {
		t.Fatalf("repeated within the re-notify interval: %v", again)
	}
	insert(gone, "pending")
	if msgs := queueRun(t, opts); countContaining(msgs, "resolved: <b>periodic job "+gone) != 1 {
		t.Fatalf("not resolved: %v", msgs)
	}
}

func TestQueueChecks_LettersWaiting(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	jt := "test.letter." + uuid.NewString()
	clean := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = $1`, jt)
		_, _ = pool.Exec(ctx, `DELETE FROM ops_alerts WHERE fingerprint = 'letters_waiting:mail'`)
	}
	clean()
	t.Cleanup(clean)
	for _, attempts := range []int{3, 4, 7} {
		if _, err := pool.Exec(ctx, `INSERT INTO worker_jobs (job_type, payload, attempts, max_attempts, last_error, scheduled_at)
			VALUES ($1, '{"email":"buyer@example.test"}', $2, 12, 'send to buyer@example.test failed', now() + interval '1 day')`, jt, attempts); err != nil {
			t.Fatal(err)
		}
	}
	opts := opswatchdog.Options{LetterJobTypes: []string{jt}}
	msgs := queueRun(t, opts)
	if countContaining(msgs, fmt.Sprintf("mail is not going out, %d letters wait", 2)) != 1 {
		t.Fatalf("messages = %v", msgs)
	}
	if strings.Contains(strings.Join(msgs, "\n"), "buyer@example.test") {
		t.Fatal("an address reached the operator chat")
	}
	if _, err := pool.Exec(ctx, `UPDATE worker_jobs SET status = 'done' WHERE job_type = $1`, jt); err != nil {
		t.Fatal(err)
	}
	if msgs := queueRun(t, opts); countContaining(msgs, "resolved: <b>mail is not going out") != 1 {
		t.Fatalf("not resolved: %v", msgs)
	}
}
