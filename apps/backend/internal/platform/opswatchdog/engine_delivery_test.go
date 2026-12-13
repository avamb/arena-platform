package opswatchdog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/clock"
)

// confirmNotifier reports delivery honestly: Send hides a failure (like the
// real TelegramNotifier), SendConfirmed reports it.
type confirmNotifier struct {
	fail     bool
	attempts int
	sent     []string
}

func (c *confirmNotifier) Send(_ context.Context, text string) error {
	_ = c.SendConfirmed(context.Background(), text)
	return nil
}

func (c *confirmNotifier) SendConfirmed(_ context.Context, text string) error {
	c.attempts++
	if c.fail {
		return errors.New("telegram down")
	}
	c.sent = append(c.sent, text)
	return nil
}

func newConfirmEngine(store AlertStore, n *confirmNotifier, fc *clock.FakeClock) *AlertEngine {
	return &AlertEngine{Store: store, Notifier: n, Clock: fc, RenotifyInterval: 30 * time.Minute}
}

func TestRaise_FailedSendIsNotRecordedAndIsRetriedNextPass(t *testing.T) {
	store := newFakeAlertStore()
	n := &confirmNotifier{fail: true}
	fc := clock.NewFake(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	e := newConfirmEngine(store, n, fc)
	in := AlertInput{Fingerprint: "x:1", Severity: "high", Title: "t"}

	if err := e.Raise(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if row := store.rows["x:1"]; row.LastNotifiedAt != nil {
		t.Fatalf("last_notified_at recorded after a failed send: %v", row.LastNotifiedAt)
	}

	// Next pass, one minute later (well inside the 30 min renotify window).
	n.fail = false
	e.BeginPass()
	fc.Advance(time.Minute)
	if err := e.Raise(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 1 {
		t.Fatalf("sent = %d, want 1 retry on the next pass", len(n.sent))
	}
	if store.rows["x:1"].LastNotifiedAt == nil {
		t.Fatal("last_notified_at not recorded after a successful send")
	}
}

func TestRaise_ReopenedAlertDoesNotInheritOldNotifiedTime(t *testing.T) {
	store := newFakeAlertStore()
	n := &confirmNotifier{}
	fc := clock.NewFake(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	e := newConfirmEngine(store, n, fc)
	in := AlertInput{Fingerprint: "x:2", Severity: "high", Title: "t"}
	ctx := context.Background()

	_ = e.Raise(ctx, in)
	fc.Advance(time.Minute)
	_ = e.Resolve(ctx, "x:2", "t")

	// Re-open while Telegram is down: the old time must not survive.
	n.fail = true
	e.BeginPass()
	fc.Advance(time.Minute)
	_ = e.Raise(ctx, in)
	if row := store.rows["x:2"]; row.LastNotifiedAt != nil {
		t.Fatalf("re-opened alert kept/recorded last_notified_at %v after a failed send", row.LastNotifiedAt)
	}

	n.fail = false
	e.BeginPass()
	fc.Advance(time.Minute)
	n.sent = nil
	_ = e.Raise(ctx, in)
	if len(n.sent) != 1 {
		t.Fatalf("re-opened alert sent %d times on the next pass, want 1", len(n.sent))
	}
}

func TestEngine_NoMoreSendsAfterFirstFailureInAPass(t *testing.T) {
	store := newFakeAlertStore()
	n := &confirmNotifier{fail: true}
	fc := clock.NewFake(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	e := newConfirmEngine(store, n, fc)
	ctx := context.Background()

	_ = e.Raise(ctx, AlertInput{Fingerprint: "x:a", Severity: "high", Title: "a"})
	_ = e.Raise(ctx, AlertInput{Fingerprint: "x:b", Severity: "high", Title: "b"})
	if n.attempts != 1 {
		t.Fatalf("attempts = %d in one pass, want 1 (no sends after the first failure)", n.attempts)
	}
	e.BeginPass()
	_ = e.Raise(ctx, AlertInput{Fingerprint: "x:b", Severity: "high", Title: "b"})
	if n.attempts != 2 {
		t.Fatalf("attempts = %d after a new pass, want 2", n.attempts)
	}
}

func TestResolve_FailedSendKeepsAlertOpenAndDeliversTheMissedAlert(t *testing.T) {
	store := newFakeAlertStore()
	n := &confirmNotifier{fail: true}
	fc := clock.NewFake(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	e := newConfirmEngine(store, n, fc)
	ctx := context.Background()

	_ = e.Raise(ctx, AlertInput{Fingerprint: "x:3", Severity: "high", Title: "lost one"})
	e.BeginPass()
	if err := e.Resolve(ctx, "x:3", "x:3"); err != nil {
		t.Fatal(err)
	}
	if store.rows["x:3"].ResolvedAt != nil {
		t.Fatal("marked resolved although nothing was delivered")
	}

	n.fail = false
	e.BeginPass()
	if err := e.Resolve(ctx, "x:3", "x:3"); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 1 || !strings.Contains(n.sent[0], "lost one") || !strings.Contains(n.sent[0], "resolved") {
		t.Fatalf("sent = %q, want the alert together with its resolution", n.sent)
	}
	if store.rows["x:3"].ResolvedAt == nil {
		t.Fatal("not marked resolved after delivery")
	}
}
