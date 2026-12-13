package main

import (
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// TestBuildWorkerOptions_PassesRetryBackoff guards the wiring of
// WORKER_RETRY_BACKOFF_BASE and WORKER_RETRY_BACKOFF_MAX: both were parsed
// but never reached worker.New, so every failed job came back after three
// poll intervals and a short outage spent all attempts of ticket issuance.
func TestBuildWorkerOptions_PassesRetryBackoff(t *testing.T) {
	cfg := &config.Config{
		WorkerPollInterval:     time.Second,
		WorkerRetryBackoffBase: 10 * time.Second,
		WorkerRetryBackoffMax:  10 * time.Minute,
		ShutdownTimeout:        20 * time.Second,
	}
	reg := worker.NewRegistry()
	opts := buildWorkerOptions(cfg, nil, reg, testLogger())

	if opts.RetryBackoffJobType != "checkout.issue_tickets" || opts.RetryBackoff != 0 {
		t.Errorf("retry override applies to %q, fixed base %s", opts.RetryBackoffJobType, opts.RetryBackoff)
	}
	if opts.RetryBackoffBase != 10*time.Second {
		t.Errorf("RetryBackoffBase = %s, want 10s", opts.RetryBackoffBase)
	}
	if opts.RetryBackoffMax != 10*time.Minute {
		t.Errorf("RetryBackoffMax = %s, want 10m", opts.RetryBackoffMax)
	}
	if opts.PollInterval != time.Second || opts.ShutdownTimeout != 20*time.Second {
		t.Errorf("poll/shutdown not passed: %s / %s", opts.PollInterval, opts.ShutdownTimeout)
	}
	if opts.Registry != reg {
		t.Error("registry not passed")
	}
}
