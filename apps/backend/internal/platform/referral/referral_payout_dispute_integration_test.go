//go:build integration

package referral_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/referral"
)

// A dispute of the referrer's payment lasts weeks: the cashback waits it out
// without spending an attempt, is paid when the dispute is won or withdrawn,
// and ends when it is lost.
func TestPayout_WaitsForAnOpenDisputeOfTheReferrer(t *testing.T) {
	for _, tc := range []struct{ outcome, want string }{
		{"won", referral.StatePaid}, {"withdrawn", referral.StatePaid}, {"lost", referral.StateNotPossible},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			f := newFixture(t, 10, 10, 100)
			ctx := context.Background()
			f.module.setBalance(10_000, nil)
			friend := f.friend(t, f.issue(t), 3000, "friend-"+f.suffix+"@example.com")
			rw := f.rewardOf(t, friend)
			dispute := uuid.New()
			f.exec(t, `INSERT INTO payment_disputes (id, org_id, provider, provider_dispute_id, channel, payment_intent_id, amount_minor, currency, state)
				SELECT $1::uuid, org_id, provider, $1::uuid::text, 'api', id, amount, currency, 'under_review' FROM payment_intents WHERE id = $2`, dispute, f.payment)
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM payment_disputes WHERE id = $1`, dispute)
			})

			for i := range 15 { // more than the attempts a failing payout has
				if err := f.svc.Payout(ctx, rw.ID); err != nil {
					t.Fatalf("payout %d: %v; waiting is not a failure", i, err)
				}
				w := f.waitOf(t, rw.ID)
				if w.State != referral.StateDue || w.NextAttempt == nil || time.Until(*w.NextAttempt) < 3*time.Hour || w.BalanceSince != nil {
					t.Fatalf("payout %d: %+v; want due, hours away, no balance clock", i, w)
				}
				f.due(t, rw.ID)
			}
			if n := f.count(t, `SELECT attempts FROM referral_rewards WHERE id = $1`, rw.ID); n != 0 || f.module.callCount() != 0 {
				t.Fatalf("%d attempts, %d refund calls; want none", n, f.module.callCount())
			}
			f.exec(t, `UPDATE payment_disputes SET state = 'closed', outcome = $2, closed_at = now() WHERE id = $1`, dispute, tc.outcome)
			if err := f.svc.Payout(ctx, rw.ID); err != nil {
				t.Fatal(err)
			}
			if got := f.rewardOf(t, friend); got.State != tc.want {
				t.Fatalf("after %s: %+v; want %s", tc.outcome, got, tc.want)
			}
		})
	}
}
