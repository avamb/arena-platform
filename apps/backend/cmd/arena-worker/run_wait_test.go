package main

import (
	"context"
	"errors"
	"testing"
)

// TestWaitForStop: a loop that ends without a shutdown must end the process
// with an error (exit 1, the container restarts); a signal must not.
func TestWaitForStop(t *testing.T) {
	never := make(chan error)
	ended := func(err error) chan error { c := make(chan error, 1); c <- err; return c }

	if err := waitForStop(context.Background(), never, ended(nil), never, testLogger()); err == nil {
		t.Error("the outbox dispatcher returned nil without a shutdown: want an error")
	}
	if err := waitForStop(context.Background(), ended(nil), never, never, testLogger()); err == nil {
		t.Error("the worker loop returned nil without a shutdown: want an error")
	}
	cause := errors.New("closed pool")
	if err := waitForStop(context.Background(), never, ended(cause), never, testLogger()); !errors.Is(err, cause) {
		t.Errorf("error = %v, want the loop's own", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Both are ready: whichever the select takes, a shutdown is no failure.
	for range 50 {
		if err := waitForStop(ctx, ended(nil), ended(nil), never, testLogger()); err != nil {
			t.Fatalf("after a shutdown signal: %v", err)
		}
	}
}
