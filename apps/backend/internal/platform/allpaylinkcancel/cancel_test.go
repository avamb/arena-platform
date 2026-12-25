package allpaylinkcancel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

var start = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

type memStore struct {
	links    []Link
	notOver  map[uuid.UUID]bool
	overErr  error
	listErr  error
	recorded map[uuid.UUID]Result
}

func (m *memStore) Due(context.Context, int, int) ([]Link, error) { return m.links, m.listErr }

func (m *memStore) StillOver(_ context.Context, id uuid.UUID) (bool, error) {
	return !m.notOver[id], m.overErr
}

func (m *memStore) Record(ctx context.Context, id uuid.UUID, r Result) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.recorded[id] = r
	return nil
}

// fakeAllPay answers by order reference and lists the calls.
type fakeAllPay struct {
	answer func(ctx context.Context, ref string) (payments.CancelOutcome, error)
	calls  []string
	settle func() error
}

func (f *fakeAllPay) SettlePaid(context.Context) error { return f.settle() }

func (f *fakeAllPay) CancelPayment(ctx context.Context, ref string) (payments.CancelOutcome, error) {
	f.calls = append(f.calls, ref)
	return f.answer(ctx, ref)
}

func closes(context.Context, string) (payments.CancelOutcome, error) {
	return payments.CancelClosed, nil
}

func link(org uuid.UUID, ref string, attempts int) Link {
	return Link{PaymentID: uuid.New(), OrgID: org, OrderRef: ref, Attempts: attempts}
}

func newJob(links []Link, fake *fakeAllPay, over func(*Options)) (*Job, *memStore) {
	st := &memStore{links: links, notOver: map[uuid.UUID]bool{}, recorded: map[uuid.UUID]Result{}}
	o := Options{Store: st, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return start },
		Account: func(context.Context, Link) (Account, error) { return fake, nil }}
	if over != nil {
		over(&o)
	}
	return New(o), st
}

func run(t *testing.T, j *Job) Report {
	t.Helper()
	rep, err := j.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestRun_WhatEachAnswerMeans(t *testing.T) {
	unreachable := fmt.Errorf("%w: HTTP 500", payments.ErrProviderUnreachable)
	cases := []struct {
		name     string
		attempts int
		outcome  payments.CancelOutcome
		err      error
		want     string
		wait     time.Duration
		hasError bool
	}{
		{"closed", 0, payments.CancelClosed, nil, OutcomeCancelled, 0, false},
		{"already closed (28)", 0, payments.CancelAlreadyClosed, nil, OutcomeAlreadyCancelled, 0, false},
		{"no such order (6)", 0, "", fmt.Errorf("x: %w", payments.ErrPaymentOrderNotFound), OutcomeNotFound, 0, false},
		{"another account's keys (6)", 0, "", fmt.Errorf("known: %w", payments.ErrPaymentOrderNotFound), OutcomePending, time.Minute, true},
		{"paying now (27)", 0, payments.CancelInProgress, nil, OutcomePending, time.Minute, false},
		{"paying now, third time", 2, payments.CancelInProgress, nil, OutcomePending, 4 * time.Minute, false},
		{"paying now, last time", MaxAttempts - 1, payments.CancelInProgress, nil, OutcomeGaveUp, 0, false},
		{"unreachable", 0, "", unreachable, OutcomePending, time.Minute, true},
		{"unreachable, later", 7, "", unreachable, OutcomePending, 15 * time.Minute, true},
		{"unreachable for two hours", 11, "", unreachable, OutcomePending, time.Hour, true},
		{"unreachable for a day", 35, "", unreachable, OutcomePending, 6 * time.Hour, true},
		{"unreachable, last time", MaxAttempts - 1, "", unreachable, OutcomeGaveUp, 0, true},
		{"429 says when", 0, "", &payments.RateLimitedError{RetryAfter: 5 * time.Minute}, OutcomePending, 5 * time.Minute, true},
		{"429 sooner than the back-off", 0, "", &payments.RateLimitedError{RetryAfter: time.Second}, OutcomePending, time.Minute, true},
		{"another refusal", 0, "", errors.New("allpay: cancelpayment: API error 3\x00"), OutcomePending, time.Minute, true},
		{"an outcome nobody knows", 0, "strange", nil, OutcomePending, time.Minute, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := link(uuid.New(), "o", c.attempts)
			l.PageKnown = strings.HasPrefix(c.name, "another account")
			fake := &fakeAllPay{answer: func(context.Context, string) (payments.CancelOutcome, error) { return c.outcome, c.err }}
			j, st := newJob([]Link{l}, fake, nil)
			run(t, j)
			got := st.recorded[l.PaymentID]
			if got.Outcome != c.want || (got.LastError != "") != c.hasError || strings.ContainsRune(got.LastError, 0) {
				t.Fatalf("recorded %+v; want %s, error stated %v", got, c.want, c.hasError)
			}
			if c.want != OutcomePending {
				if !got.NextAt.IsZero() {
					t.Errorf("a final outcome has a next attempt: %v", got.NextAt)
				}
			} else if !got.NextAt.Equal(start.Add(c.wait)) {
				t.Errorf("next attempt %v; want %v after now", got.NextAt, c.wait)
			}
		})
	}
}

// The retries outlive an outage of hours and a few days of wrong keys, and end
// after a week.
func TestBackoff_IsBounded(t *testing.T) {
	var total time.Duration
	for n := 1; n < MaxAttempts; n++ {
		if d := backoff(n); d < time.Minute || d > maxBackoff {
			t.Fatalf("backoff(%d) = %v", n, d)
		}
		total += backoff(n)
	}
	if total < 6*24*time.Hour || total > 8*24*time.Hour {
		t.Errorf("all attempts span %v", total)
	}
}

// A payment that became payable or paid since the list was read is left alone.
func TestRun_RechecksRightBeforeTheCall(t *testing.T) {
	gone, kept := link(uuid.New(), "revived", 0), link(uuid.New(), "over", 0)
	fake := &fakeAllPay{answer: closes}
	j, st := newJob([]Link{gone, kept}, fake, nil)
	st.notOver[gone.PaymentID] = true
	rep := run(t, j)
	if !slices.Equal(fake.calls, []string{"over"}) || rep.Skipped != 1 || rep.Closed != 1 || len(st.recorded) != 1 {
		t.Fatalf("calls %v, report %+v", fake.calls, rep)
	}
	fake.calls = nil
	st.overErr = errors.New("db")
	if run(t, j); len(fake.calls) != 0 {
		t.Errorf("called AllPay without knowing the state: %v", fake.calls)
	}
}

// One organization's broken configuration costs a pass one attempt; every
// other organization is served in the same pass.
func TestRun_ABrokenOrganizationDoesNotBlockOthers(t *testing.T) {
	broken, good := uuid.New(), uuid.New()
	links := []Link{link(broken, "b1", 0), link(good, "g1", 0), link(broken, "b2", 0), link(good, "g2", 0)}
	fake := &fakeAllPay{answer: closes}
	j, st := newJob(links, fake, func(o *Options) {
		o.Account = func(_ context.Context, l Link) (Account, error) {
			if l.OrgID == broken {
				return nil, errors.New("no configuration")
			}
			return fake, nil
		}
	})
	rep := run(t, j)
	if !slices.Equal(fake.calls, []string{"g1", "g2"}) || rep.Failed != 1 || rep.Skipped != 1 {
		t.Fatalf("calls %v, report %+v", fake.calls, rep)
	}
	if _, asked := st.recorded[links[2].PaymentID]; asked {
		t.Error("the second link of the broken organization used up an attempt")
	}
}

// AllPay down: the pass ends after a few organizations. A rate limit is about
// one login and does not end it.
func TestRun_StopsWhenAllPayIsDown(t *testing.T) {
	for name, c := range map[string]struct {
		err   error
		calls int
	}{
		"down":    {payments.ErrProviderUnreachable, 2},
		"limited": {&payments.RateLimitedError{}, 6},
	} {
		var links []Link
		for i := range 6 {
			links = append(links, link(uuid.New(), fmt.Sprint(i), 0))
		}
		fake := &fakeAllPay{answer: func(context.Context, string) (payments.CancelOutcome, error) { return "", c.err }}
		j, _ := newJob(links, fake, nil)
		if rep := run(t, j); len(fake.calls) != c.calls || rep.Skipped != 6-c.calls {
			t.Errorf("%s: %d calls, report %+v; want %d calls", name, len(fake.calls), rep, c.calls)
		}
	}
}

// "Paid", but the payment cannot be settled: AllPay answered, so it is not down,
// and every other organization is served.
func TestRun_AFailedSettlementIsNotAnOutage(t *testing.T) {
	var links []Link
	for i := range 6 {
		links = append(links, link(uuid.New(), fmt.Sprint(i), 0))
	}
	fake := &fakeAllPay{
		answer: func(context.Context, string) (payments.CancelOutcome, error) { return payments.CancelAlreadyPaid, nil },
		settle: func() error { return fmt.Errorf("%w: not paid yet", payments.ErrProviderUnreachable) },
	}
	j, _ := newJob(links, fake, nil)
	if rep := run(t, j); len(fake.calls) != 6 || rep.Failed != 6 || rep.Skipped != 0 {
		t.Errorf("%d calls, report %+v; want all 6 asked", len(fake.calls), rep)
	}
}

// An AllPay that never answers is cut off per call and per pass; a call the
// pass itself cut off is not counted as an attempt.
func TestRun_IsBoundedInTime(t *testing.T) {
	hang := &fakeAllPay{answer: func(ctx context.Context, _ string) (payments.CancelOutcome, error) {
		<-ctx.Done()
		return "", fmt.Errorf("%w: %w", payments.ErrProviderUnreachable, ctx.Err())
	}}
	l := link(uuid.New(), "o", 0)
	j, st := newJob([]Link{l}, hang, func(o *Options) { o.CallTimeout = 10 * time.Millisecond })
	if rep := run(t, j); rep.Failed != 1 || st.recorded[l.PaymentID].Outcome != OutcomePending {
		t.Errorf("call timeout: report %+v, recorded %+v", rep, st.recorded)
	}
	j, st = newJob([]Link{l}, hang, func(o *Options) { o.PassTimeout = 10 * time.Millisecond })
	if rep := run(t, j); rep.Skipped != 1 || len(st.recorded) != 0 {
		t.Errorf("pass timeout: report %+v, recorded %+v", rep, st.recorded)
	}
}

// The worker runs nothing else during a pass.
func TestDefaults_KeepThePassShort(t *testing.T) {
	if DefaultPassTimeout > 30*time.Second || DefaultCallTimeout > 5*time.Second {
		t.Errorf("pass %v, call %v", DefaultPassTimeout, DefaultCallTimeout)
	}
}

// "Already paid" is final only when the payment itself has moved, whoever moved
// it and whatever the settlement said.
func TestRun_PaidIsFinalOnlyWhenSettled(t *testing.T) {
	for name, c := range map[string]struct {
		settleErr error
		moved     bool
		overErr   error
		want      string
	}{
		"settled":                          {nil, true, nil, OutcomeAlreadyPaid},
		"the notification was faster":      {errors.New("conflict"), true, nil, OutcomeAlreadyPaid},
		"settling failed":                  {errors.New("db"), false, nil, OutcomePending},
		"the answer changed nothing":       {nil, false, nil, OutcomePending},
		"the payment could not be re-read": {nil, true, errors.New("db"), OutcomePending},
	} {
		t.Run(name, func(t *testing.T) {
			l := link(uuid.New(), "o", 0)
			fake := &fakeAllPay{answer: func(context.Context, string) (payments.CancelOutcome, error) { return payments.CancelAlreadyPaid, nil }}
			j, st := newJob([]Link{l}, fake, nil)
			fake.settle = func() error {
				st.notOver[l.PaymentID], st.overErr = c.moved, c.overErr
				return c.settleErr
			}
			rep := run(t, j)
			got := st.recorded[l.PaymentID]
			if got.Outcome != c.want || (got.LastError == "") != (c.want == OutcomeAlreadyPaid) || (rep.Paid == 1) != (c.want == OutcomeAlreadyPaid) {
				t.Errorf("recorded %+v, report %+v; want %s", got, rep, c.want)
			}
		})
	}
}

type chain struct{ at []time.Time }

func (c *chain) ScheduleNext(_ context.Context, at time.Time) error {
	c.at = append(c.at, at)
	return nil
}

func TestHandler_SchedulesTheNextPassAfterAFailedOneToo(t *testing.T) {
	c := &chain{}
	h := NewHandler(Options{Store: &memStore{listErr: errors.New("db")}, Scheduler: c, Now: func() time.Time { return start },
		Logger:  slog.New(slog.DiscardHandler),
		Account: func(context.Context, Link) (Account, error) { return nil, errors.New("unused") }})
	if err := h(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if len(c.at) != 1 || !c.at[0].Equal(start.Add(DefaultInterval)) {
		t.Errorf("scheduled %v; want one pass after %v", c.at, DefaultInterval)
	}
}
