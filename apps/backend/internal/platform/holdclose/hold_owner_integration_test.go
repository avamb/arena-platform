//go:build integration

package holdclose_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/holdclose"
)

// Which checkout keeps an ended hold of the click: one that owns its places or
// may still own them, never one whose payment was settled as a late payment
// without taking the places. The sweep and Release must agree.
func TestHoldOwner_LiveDB(t *testing.T) {
	cases := []struct {
		name, checkout, order string
		late                  string // late_payments.outcome, "" = no row
		second                string // state of another checkout of the hold, with a succeeded payment
		free                  bool
	}{
		{name: "cancelled, refunded", checkout: "abandoned", order: "cancelled", late: "refund_requested", free: true},
		{name: "expired, refunded", checkout: "expired", order: "expired", late: "refund_requested", free: true},
		{name: "cancelled, the operator returns the money", checkout: "abandoned", order: "cancelled", late: "operator_review", free: true},
		{name: "cancelled, payment not settled yet", checkout: "abandoned", order: "cancelled"},
		{name: "expired, payment not settled yet", checkout: "expired", order: "expired"},
		{name: "late payment took the places", checkout: "expired", order: "expired", late: "reacquired"},
		{name: "paid, conversion is late", checkout: "completed", order: "paid"},
		{name: "paid late, conversion is late", checkout: "completed", order: "paid", late: "reacquired"},
		{name: "operator decides", checkout: "manual_review", order: "manual_review"},
		{name: "operator decides about a late payment", checkout: "manual_review", order: "manual_review", late: "operator_review"},
		{name: "payment just confirmed", checkout: "pricing_confirmed", order: "pending_payment"},
		{name: "payment just confirmed, not priced", checkout: "created", order: "pending_payment"},
		{name: "refunded, the next order is being paid", checkout: "abandoned", order: "cancelled", late: "refund_requested", second: "pricing_confirmed"},
		{name: "refunded, the next order is paid", checkout: "abandoned", order: "cancelled", late: "refund_requested", second: "completed"},
	}
	pool := livePool(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t, pool, 4)
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			seed := func(first int) paymentHold {
				h := f.newPaymentHold(first, 2, holdOpts{clickPath: true, expiredAgo: 2 * time.Hour, pageIn: dur(-time.Hour)})
				exec(`UPDATE payment_intents SET state = 'succeeded', succeeded_at = now() WHERE id = $1`, h.intentID)
				exec(`UPDATE checkout_sessions SET state = $2 WHERE id = $1`, h.checkoutID, tc.checkout)
				exec(`UPDATE orders SET status = $2 WHERE id = $1`, h.orderID, tc.order)
				if tc.late != "" {
					exec(`INSERT INTO late_payments (payment_intent_id, org_id, checkout_session_id, order_id, late_case, outcome, amount, currency)
						VALUES ($1, $2, $3, $4, 'buyer_cancelled', $5, 2500, 'EUR')`, h.intentID, f.orgID, h.checkoutID, h.orderID, tc.late)
				}
				if tc.second != "" {
					id := uuid.New()
					exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, $4, $5)`,
						id, f.orgID, f.channelID, h.reservationID, tc.second)
					exec(`INSERT INTO payment_intents (checkout_session_id, org_id, provider, provider_payment_id, amount, currency, state, succeeded_at)
						VALUES ($1, $2, 'stripe', $3, 2500, 'EUR', 'succeeded', now())`, id, f.orgID, "cs_test_"+uuid.NewString()[:12])
				}
				return h
			}
			check := func(by string, h paymentHold) {
				t.Helper()
				hold, seats := "draft", "held"
				if tc.free {
					hold, seats = "expired", "available"
				}
				res, _, _, _ := f.state(h)
				if res != hold {
					t.Errorf("%s: hold = %s, want %s", by, res, hold)
				}
				for k, s := range f.seatStatus(h) {
					if s != seats {
						t.Errorf("%s: seat %s = %s, want %s", by, k, s, seats)
					}
				}
				var ledger, held int
				if err := pool.QueryRow(ctx, `SELECT (SELECT sum(capacity_held) FROM inventory_ledger WHERE session_id = $1),
					(SELECT count(*) FROM session_seats WHERE session_id = $1 AND status = 'held')`, f.sessionID).Scan(&ledger, &held); err != nil {
					t.Fatal(err)
				}
				if ledger != held {
					t.Errorf("%s: ledger held = %d, seats held = %d", by, ledger, held)
				}
			}

			swept := seed(1)
			runReservationSweepClosing(t, f)
			check("sweep", swept)

			closed := seed(3)
			var mark time.Time
			if err := pool.QueryRow(ctx, `UPDATE reservations SET closing_started_at = now() WHERE id = $1 RETURNING closing_started_at`,
				closed.reservationID).Scan(&mark); err != nil {
				t.Fatal(err)
			}
			released, err := holdclose.NewPGStore(pool).Release(ctx, closed.reservationID, mark, nil)
			if err != nil || released != tc.free {
				t.Errorf("release = %v %v, want %v", released, err, tc.free)
			}
			check("release", closed)
			if !tc.free && f.closingMark(closed) != nil {
				t.Error("closing mark left behind on a refused release")
			}
		})
	}
}
