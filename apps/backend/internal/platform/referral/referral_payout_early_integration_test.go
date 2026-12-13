//go:build integration

// referral_payout_early_integration_test.go — task 23: a payout job that
// runs before the reward's next_attempt_at (a fast worker retry) does
// nothing and spends no attempt; the sweep queues the reward when its time
// comes.
package referral_test

import (
	"context"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/referral"
)

func TestPayout_BeforeNextAttemptAt_SpendsNoAttempt(t *testing.T) {
	f := newFixture(t, 10, 10, 100)
	ctx := context.Background()
	f.moveSession(t, time.Now().Add(-4*24*time.Hour))
	code := f.issue(t)
	friend := f.friend(t, code, 3000, "friend-"+f.suffix+"@example.com")
	rw := f.rewardOf(t, friend)

	f.exec(t, `UPDATE referral_rewards SET attempts = 3, next_attempt_at = now() + interval '10 minutes' WHERE id = $1`, rw.ID)

	if err := f.svc.Payout(ctx, rw.ID); err != nil {
		t.Fatalf("early Payout: %v", err)
	}
	var attempts int
	if err := f.pool.QueryRow(ctx, `SELECT attempts FROM referral_rewards WHERE id = $1`, rw.ID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 {
		t.Errorf("early run changed attempts to %d; want 3 (no attempt spent)", attempts)
	}
	if got := f.rewardOf(t, friend); got.State != referral.StateDue || f.module.callCount() != 0 {
		t.Fatalf("early run: state %s, %d refund calls; want still due and no refund", got.State, f.module.callCount())
	}

	// Its time comes: the payout goes ahead.
	f.due(t, rw.ID)
	if err := f.svc.Payout(ctx, rw.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.rewardOf(t, friend); got.State != referral.StatePaid {
		t.Fatalf("after next_attempt_at: %+v; want paid", got)
	}
}
