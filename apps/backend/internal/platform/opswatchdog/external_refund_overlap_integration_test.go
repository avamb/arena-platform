//go:build integration

// external_refund_overlap_integration_test.go — task 19: a refund booked as
// made outside arena (Bil24 REFUND_TICKET, the external-refund route) while
// arena had already SENT its own refund of the same ticket or of the whole
// payment raises one CRITICAL; it clears once the external refund is older
// than the check's window. A refund of another ticket is no overlap.
package opswatchdog_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
)

func TestExternalRefundOverlap_LiveDB_RaiseAndClear(t *testing.T) {
	pool := connectWatchdogTestDB(t)
	ctx := context.Background()
	f := newWDFixture(t, ctx, pool)
	defer f.cleanup()

	orderID := f.seedOrder(t, ctx, "paid", nil)
	csID := f.checkoutSessionOf(t, ctx, orderID)
	ticketA := f.seedTicket(t, ctx, orderID, csID)
	ticketB := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO tickets (id, checkout_session_id, session_id, status, order_id, ordinal)
		VALUES ($1, $2, $3, 'active', $4, 1)`, ticketB, csID, f.sessionID, orderID); err != nil {
		t.Fatal(err)
	}
	piID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO payment_intents (id, checkout_session_id, org_id, provider, amount, currency, state)
		VALUES ($1, $2, $3, 'stripe', 3000, 'EUR', 'succeeded')`, piID, csID, f.orgID); err != nil {
		t.Fatal(err)
	}
	// Arena's refund of ticket B was sent; the provider has not answered.
	if _, err := pool.Exec(ctx, `INSERT INTO refunds (org_id, payment_intent_id, order_id, ticket_id, amount, currency,
		state, settlement, provider, provider_attempts, provider_attempted_at)
		VALUES ($1, $2, $3, $4, 1500, 'EUR', 'provider_pending', 'provider', 'stripe', 1, now())`,
		f.orgID, piID, orderID, ticketB); err != nil {
		t.Fatal(err)
	}
	var extID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO refunds (settlement, org_id, order_id, ticket_id, amount, currency,
		requested_by, state, approved_at, succeeded_at)
		VALUES ('external', $1, $2, $3, 1500, 'EUR', 'gateway:7', 'succeeded', now(), now()) RETURNING id`,
		f.orgID, orderID, ticketA).Scan(&extID); err != nil {
		t.Fatal(err)
	}
	fp := "external_refund_overlap:" + extID.String()
	defer cleanupOpsAlerts(t, ctx, pool, fp)
	store := opswatchdog.NewPGAlertStore(pool)
	notifier := &recordingNotifier{}
	handler := opswatchdog.NewHandler(opswatchdog.Options{Pool: pool, Notifier: notifier, Logger: quietTestLogger()})

	// Another ticket's refund is not the same money.
	if err := handler(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if row, err := store.Get(ctx, fp); err != nil || row != nil {
		t.Fatalf("a refund of another ticket raised an overlap: %+v (err %v)", row, err)
	}

	// A sent refund of the whole payment is.
	if _, err := pool.Exec(ctx, `INSERT INTO refunds (org_id, payment_intent_id, amount, currency,
		state, settlement, provider, provider_attempts, provider_refund_id, succeeded_at)
		VALUES ($1, $2, 1500, 'EUR', 'succeeded', 'provider', 'stripe', 1, $3, now())`,
		f.orgID, piID, "re_"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for run := 1; run <= 2; run++ {
		if err := handler(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	row, err := store.Get(ctx, fp)
	if err != nil || row == nil || row.ResolvedAt != nil {
		t.Fatalf("overlap alert %s: %+v (err %v); want an open alert", fp, row, err)
	}
	if n := countContaining(notifier.messages(), "external refund"); n != 1 {
		t.Fatalf("overlap messages = %d; want 1 (deduplicated)\n%s", n, strings.Join(notifier.messages(), "\n---\n"))
	}

	// Older than the window: the alert clears.
	if _, err := pool.Exec(ctx, `UPDATE refunds SET created_at = now() - interval '8 days' WHERE id = $1`, extID); err != nil {
		t.Fatal(err)
	}
	if err := handler(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if row, err := store.Get(ctx, fp); err != nil || row == nil || row.ResolvedAt == nil {
		t.Fatalf("overlap alert after the window: %+v (err %v); want resolved", row, err)
	}
}
