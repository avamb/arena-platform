package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// waitForStop blocks until the process has to stop and returns why: nil for a
// shutdown signal, an error when a loop that must run for the whole life of
// the process ended on its own. Such a process looks alive but does no work,
// so main exits with a non-zero code and the container restarts.
//
// A failed metrics server ends the wait too, without an error.
func waitForStop(ctx context.Context, workerDone, outboxDone, metricsDone <-chan error, logger *slog.Logger) error {
	ended := func(name string, err error) error {
		if ctx.Err() != nil {
			return nil // it ended because of the shutdown signal
		}
		if err == nil {
			err = errors.New("the loop returned without a shutdown")
		}
		logger.Error("arena-worker: a loop stopped on its own; ending the process", "loop", name, "error", err.Error())
		return fmt.Errorf("%s: %w", name, err)
	}
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received; stopping worker")
		return nil
	case err := <-workerDone:
		return ended("worker", err)
	case err := <-outboxDone:
		return ended("outbox events dispatcher", err)
	case err := <-metricsDone:
		logger.Error("metrics server failed", "error", err)
		return nil
	}
}
