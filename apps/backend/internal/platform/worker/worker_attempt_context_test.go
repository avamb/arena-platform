package worker

import (
	"context"
	"testing"
	"time"
)

// TestWorker_HandlerSeesItsAttempt: the worker tells a handler which attempt
// of how many it runs, so a handler with a fallback can take it on the last
// one instead of failing into the dead letter.
func TestWorker_HandlerSeesItsAttempt(t *testing.T) {
	q := newInMemoryQueue()
	reg := NewRegistry()
	var gotAttempt, gotMax int
	var last, ok bool
	reg.Register("probe", func(ctx context.Context, _ []byte) error {
		gotAttempt, gotMax, ok = AttemptFromContext(ctx)
		last = IsLastAttempt(ctx)
		return nil
	})
	id := q.insert("probe", nil, time.Time{}, 8)
	w, err := New(Options{Queue: q, Registry: reg, PollInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	w.execute(context.Background(), &Job{ID: id, Type: "probe", Attempts: 3, MaxAttempts: 8})
	if !ok || gotAttempt != 3 || gotMax != 8 || last {
		t.Fatalf("attempt %d/%d ok=%v last=%v", gotAttempt, gotMax, ok, last)
	}
	w.execute(context.Background(), &Job{ID: id, Type: "probe", Attempts: 8, MaxAttempts: 8})
	if !last {
		t.Fatal("the 8th attempt of 8 is the last one")
	}
	if _, _, ok := AttemptFromContext(context.Background()); ok || IsLastAttempt(context.Background()) {
		t.Fatal("a plain context claims to be a job run")
	}
	if !IsLastAttempt(ContextWithAttempt(context.Background(), 2, 2)) {
		t.Fatal("ContextWithAttempt(2, 2) is the last attempt")
	}
}
