//go:build integration

// pay_order_expired_hold_integration_test.go — task 20: PAY_ORDER locks the
// hold and its checkout (reservation, then checkout_sessions, the order the
// reservation sweep takes them) and refuses a hold or a checkout the sweep
// already expired. It never pays the old checkout row and issues no ticket on
// places that went back on sale.
package compat_bil24_test

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

func t20CheckoutState(t *testing.T, st *harnessState, checkoutID uuid.UUID) string {
	t.Helper()
	var v string
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT state FROM checkout_sessions WHERE id=$1`, checkoutID).Scan(&v); err != nil {
		t.Fatalf("read checkout state %s: %v", checkoutID, err)
	}
	return v
}

func t20AssertRefused(t *testing.T, st *harnessState, resp map[string]interface{}, orderID uuid.UUID) {
	t.Helper()
	code := numberField(t, resp, "resultCode")
	t.Logf("PAY_ORDER resultCode = %v (description %v)", code, resp["description"])
	if code != 101 {
		t.Errorf("PAY_ORDER resultCode = %v, want 101 bil24.hold_expired (description %v)", code, resp["description"])
	}
	var status string
	if err := st.Pool.QueryRow(context.Background(), `SELECT status FROM orders WHERE id=$1`, orderID).Scan(&status); err != nil {
		t.Fatalf("read order %s: %v", orderID, err)
	}
	if status == "paid" {
		t.Errorf("order %s was paid on an expired hold", orderID)
	}
	sc5AssertPaymentIntentCount(t, st, orderID, 0)
	sc5AssertTicketCount(t, st, orderID, 0)
}

// The TTL sweep expired the hold (and, since task 20, its checkout) while the
// order's payment window is still open: PAY_ORDER is refused.
func TestCompatBil24_PayOrder_AfterSweepExpiredTheHoldIsRefused(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)

	actionEventID := mustActionEventID(t, st, st.AssignedSessID)
	labels := sortedSeatLabels(st)
	if len(labels) < 1 {
		t.Fatalf("seed produced %d seats, need at least 1", len(labels))
	}
	tierWireID := sc6TierWireID(t, st, st.AssignedTierID)
	sess, user, _, orderID, reservationID, checkoutID := pwNewOrder(
		t, base, st, actionEventID, tierWireID, "harness-t20-sweep@example.test", labels[0], "t20-sweep")
	systemID := sc5SystemID(t, st, orderID)

	sc5ExpireReservation(t, st, reservationID)
	q := gen.New(st.Pool)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := hcheckout.NewReservationProcessor(st.Pool, q, logger).WithCheckoutQueries(q).
		ProcessExpiredReservations(context.Background(), 100); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if got := pwReservationState(t, st, reservationID); got != "expired" {
		t.Fatalf("reservation after the sweep = %s, want expired", got)
	}
	if got := t20CheckoutState(t, st, checkoutID); got != "expired" {
		t.Fatalf("checkout after the sweep = %s, want expired", got)
	}

	t20AssertRefused(t, st, pwPay(t, base, st, sess, user, strconv.FormatInt(systemID, 10)), orderID)
}

// The checkout was expired while the reservation row still looks open:
// PAY_ORDER must not pay the old checkout row.
func TestCompatBil24_PayOrder_ExpiredCheckoutIsRefused(t *testing.T) {
	st := setupHarness(t)
	base := startHarnessServer(t, st)

	actionEventID := mustActionEventID(t, st, st.AssignedSessID)
	labels := sortedSeatLabels(st)
	if len(labels) < 1 {
		t.Fatalf("seed produced %d seats, need at least 1", len(labels))
	}
	tierWireID := sc6TierWireID(t, st, st.AssignedTierID)
	sess, user, _, orderID, _, checkoutID := pwNewOrder(
		t, base, st, actionEventID, tierWireID, "harness-t20-cs@example.test", labels[0], "t20-cs")
	systemID := sc5SystemID(t, st, orderID)

	if _, err := st.Pool.Exec(context.Background(),
		`UPDATE checkout_sessions SET state='expired', expired_at=now() WHERE id=$1`, checkoutID); err != nil {
		t.Fatalf("expire checkout: %v", err)
	}

	t20AssertRefused(t, st, pwPay(t, base, st, sess, user, strconv.FormatInt(systemID, 10)), orderID)
	if got := t20CheckoutState(t, st, checkoutID); got == "completed" {
		t.Errorf("checkout %s completed after an expired state", checkoutID)
	}
}
