package outbox

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// slowStore answers the first claims with a query timeout, then hands out one
// event.
type slowStore struct {
	timeouts   atomic.Int32
	handedOut  atomic.Bool
	dispatched chan string
}

func (s *slowStore) ClaimNext(context.Context) (*OutboxEventRow, error) {
	if s.timeouts.Add(-1) >= 0 {
		return nil, fmt.Errorf("claim query: %w", context.DeadlineExceeded)
	}
	if s.handedOut.Swap(true) {
		return nil, nil
	}
	return &OutboxEventRow{ID: "event-after-the-lock", EventType: "test", Payload: map[string]any{}}, nil
}

func (s *slowStore) MarkDispatched(_ context.Context, id string) error {
	s.dispatched <- id
	return nil
}

func (s *slowStore) MarkFailed(context.Context, string, string, *time.Time, bool) error { return nil }

// TestOutboxEventsDispatcher_SlowClaimDoesNotEndRun: a claim that ran out of
// its own 5 s ended the dispatcher for good while the process stayed healthy,
// and no event was delivered until the next restart.
func TestOutboxEventsDispatcher_SlowClaimDoesNotEndRun(t *testing.T) {
	store := &slowStore{dispatched: make(chan string, 1)}
	store.timeouts.Store(3)
	d, err := NewOutboxEventsDispatcher(OutboxEventsDispatcherOptions{Store: store, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- d.Run(ctx) }()
	select {
	case <-store.dispatched:
	case err := <-ended:
		t.Fatalf("Run ended (%v) on a slow claim", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the event was never delivered")
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("Run after a shutdown = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not end on a shutdown")
	}
}
