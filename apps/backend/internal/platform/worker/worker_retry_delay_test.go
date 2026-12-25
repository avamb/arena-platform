package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

// TestRetryDelay_DoublesFromBaseToMax pins the growth of the pause before a
// failed job's next attempt: base, 2*base, 4*base ... never above max, and
// a flat base when max is zero (the behaviour before the growth existed).
func TestRetryDelay_DoublesFromBaseToMax(t *testing.T) {
	base := 10 * time.Second
	max := 10 * time.Minute
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, 10 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{5, 160 * time.Second},
		{6, 320 * time.Second},
		{7, 10 * time.Minute},
		{19, 10 * time.Minute},
		{1000, 10 * time.Minute},
	}
	for _, c := range cases {
		if got := RetryDelay(c.attempts, base, max); got != c.want {
			t.Errorf("RetryDelay(%d, %s, %s) = %s, want %s", c.attempts, base, max, got, c.want)
		}
	}
	for _, n := range []int{1, 5, 20} {
		if got := RetryDelay(n, base, 0); got != base {
			t.Errorf("RetryDelay(%d, base, 0) = %s, want flat %s", n, got, base)
		}
	}
	if got := RetryDelay(3, 2*time.Hour, time.Hour); got != time.Hour {
		t.Errorf("base above max: got %s, want max 1h", got)
	}
}

// TestWorker_EveryJobTypeGetsTheGrowingDelay: the growth is not a privilege of
// one job type. A letter that came back after a flat 3 s spent all its
// attempts within seconds of a mail outage.
func TestWorker_EveryJobTypeGetsTheGrowingDelay(t *testing.T) {
	q := newInMemoryQueue()
	reg := NewRegistry()
	reg.Register("other", func(context.Context, []byte) error { return errors.New("test error") })
	id := q.insert("other", nil, time.Time{}, 20)
	w, err := New(Options{
		Queue: q, Registry: reg, PollInterval: time.Second,
		RetryBackoffBase: 10 * time.Second, RetryBackoffMax: 10 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	w.execute(context.Background(), &Job{ID: id, Type: "other", Attempts: 6, MaxAttempts: 20})
	if delay := q.get(id).scheduledAt.Sub(start); delay < 320*time.Second || delay > 321*time.Second {
		t.Fatalf("retry delay = %s, want 320s", delay)
	}
}

// TestWorker_RetryBackoffMax_GrowsScheduleButNotLoopPause proves that with
// growth on, a job that already failed five times is put back minutes away,
// while the worker itself goes on to other jobs within a short pause.
func TestWorker_RetryBackoffMax_GrowsScheduleButNotLoopPause(t *testing.T) {
	q := newInMemoryQueue()
	reg := NewRegistry()
	reg.Register("always.fail", func(context.Context, []byte) error { return errors.New("boom") })
	done := make(chan struct{}, 1)
	reg.Register("ok", func(context.Context, []byte) error { done <- struct{}{}; return nil })

	failID := q.insert("always.fail", []byte(`{}`), time.Time{}, 20)
	q.mu.Lock()
	for _, r := range q.rows {
		if r.id == failID {
			r.attempts = 5
		}
	}
	q.mu.Unlock()

	w, err := New(Options{
		Queue:            q,
		Registry:         reg,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		PollInterval:     5 * time.Millisecond,
		RetryBackoffBase: time.Minute,
		RetryBackoffMax:  time.Hour,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()
	defer func() { _ = w.Stop() }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		r := q.get(failID)
		if r != nil && r.attempts == 6 && r.status == "pending" {
			wait := time.Until(r.scheduledAt)
			if wait < 31*time.Minute || wait > 33*time.Minute {
				t.Fatalf("sixth failure rescheduled in %s, want about 32m", wait)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job never failed its sixth attempt")
		}
		time.Sleep(5 * time.Millisecond)
	}

	start := time.Now()
	q.insert("ok", []byte(`{}`), time.Time{}, 5)
	select {
	case <-done:
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("next job ran after %s; the loop pause must stay short", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker slept the whole retry delay instead of taking the next job")
	}
}
