//go:build integration

package refunds_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestEngine_SweepPurgesOldUnmatchedEarlyRefunds — early_provider_refunds
// (D2, money-checks 2026-12) does not grow forever: refund.sweep deletes an
// unmatched row older than 14 days, and keeps a fresh one and every matched
// one (the record of a parked payment).
func TestEngine_SweepPurgesOldUnmatchedEarlyRefunds(t *testing.T) {
	f := newFixture(t, testPool(t), "pay03fake")
	ctx := context.Background()
	e := f.engine(&fakeModule{}, false)

	insert := func(age time.Duration, matched bool) string {
		id := "re_early_" + uuid.NewString()[:8]
		var pi *uuid.UUID
		if matched {
			pi = &f.payment
		}
		f.exec(t, `INSERT INTO early_provider_refunds
			(org_id, provider, provider_charge_ref, provider_refund_id, received_at, matched_payment_intent_id)
			VALUES ($1, 'pay03fake', 'pi_early', $2, now() - make_interval(hours => $3::int), $4)`,
			f.org, id, int(age.Hours()), pi)
		return id
	}
	oldUnmatched := insert(15*24*time.Hour, false)
	freshUnmatched := insert(13*24*time.Hour, false)
	oldMatched := insert(30*24*time.Hour, true)

	if _, err := e.Sweep(ctx, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool {
		var ok bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM early_provider_refunds WHERE provider_refund_id = $1)`, id).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if exists(oldUnmatched) {
		t.Errorf("an unmatched early refund older than 14 days survived the sweep")
	}
	if !exists(freshUnmatched) {
		t.Errorf("an unmatched early refund younger than 14 days was deleted")
	}
	if !exists(oldMatched) {
		t.Errorf("a matched early refund was deleted")
	}
}
