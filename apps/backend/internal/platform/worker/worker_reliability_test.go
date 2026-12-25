package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// slowQueue answers the first claims with a query timeout, like a table lock
// held longer than the claim's own 5 s limit.
type slowQueue struct {
	*inMemoryQueue
	timeouts atomic.Int32
}

func (q *slowQueue) ClaimNext(ctx context.Context, id string) (*Job, error) {
	if q.timeouts.Add(-1) >= 0 {
		return nil, fmt.Errorf("claim query: %w", context.DeadlineExceeded)
	}
	return q.inMemoryQueue.ClaimNext(ctx, id)
}

// TestWorker_SlowClaimDoesNotEndRun: a claim that ran out of its own time used
// to end the loop, and with it the process, as if a shutdown was asked for.
func TestWorker_SlowClaimDoesNotEndRun(t *testing.T) {
	q := &slowQueue{inMemoryQueue: newInMemoryQueue()}
	q.timeouts.Store(3)
	done := make(chan struct{}, 1)
	reg := NewRegistry()
	reg.Register("ok", func(context.Context, []byte) error { done <- struct{}{}; return nil })
	q.insert("ok", []byte(`{}`), time.Time{}, 3)
	w, err := New(Options{Queue: q, Registry: reg, PollInterval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- w.Run(ctx) }()
	select {
	case <-done:
	case err := <-ended:
		t.Fatalf("Run ended (%v) on a slow claim", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the job was never taken")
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

// TestWorker_PermanentFailureIsNotRepeated: one attempt, then the dead letter.
func TestWorker_PermanentFailureIsNotRepeated(t *testing.T) {
	q := newInMemoryQueue()
	reg := NewRegistry()
	reg.Register("letter", func(context.Context, []byte) error {
		return fmt.Errorf("send: %w", Permanent(errors.New("no such mailbox")))
	})
	id := q.insert("letter", nil, time.Time{}, LetterMaxAttempts)
	w, err := New(Options{Queue: q, Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	w.execute(context.Background(), &Job{ID: id, Type: "letter", Attempts: 1, MaxAttempts: LetterMaxAttempts})
	if row := q.get(id); row.status != "failed" || row.lastError == nil || !strings.HasPrefix(*row.lastError, "permanent: send: no such mailbox") {
		t.Fatalf("job is %q with last_error %v", row.status, row.lastError)
	}
}

type selfDeclared struct{}

func (selfDeclared) Error() string   { return "declared" }
func (selfDeclared) Permanent() bool { return true }

func TestIsPermanent(t *testing.T) {
	plain := errors.New("connection refused")
	perm := Permanent(errors.New("gone"))
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", plain, false},
		{"marked", perm, true},
		{"wrapped", fmt.Errorf("a: %w", fmt.Errorf("b: %w", perm)), true},
		{"declared by another package", fmt.Errorf("a: %w", selfDeclared{}), true},
		{"joined with a curable one", errors.Join(perm, plain), false},
		{"all joined are permanent", errors.Join(perm, selfDeclared{}), true},
		{"marked join", Permanent(errors.Join(perm, plain)), true},
	}
	for _, c := range cases {
		if got := IsPermanent(c.err); got != c.want {
			t.Errorf("%s: IsPermanent = %v, want %v", c.name, got, c.want)
		}
	}
	if Permanent(nil) != nil {
		t.Error("Permanent(nil) must stay nil")
	}
}

// TestLetterAttemptsCoverAnHour ties the shared budget to the default pauses.
func TestLetterAttemptsCoverAnHour(t *testing.T) {
	var total time.Duration
	for a := 1; a < LetterMaxAttempts; a++ {
		total += RetryDelay(a, 10*time.Second, 10*time.Minute)
	}
	if total < 50*time.Minute || total > 90*time.Minute {
		t.Fatalf("letters are tried for %s, want about an hour", total)
	}
}
