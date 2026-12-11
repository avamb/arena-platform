//go:build integration

// legacy_refund_webhook_outbox_integration_test.go — a FULL inbound refund on
// the legacy POST /v1/refunds/webhook cancels the order's tickets even when
// its refund events cannot be written. The refund is already succeeded and
// the webhook answers 200, so a replay does nothing: rolling the cancellation
// back with the events would leave the tickets admitting after the money went
// back. The events are published after the commit, and a failure is logged.
package httpserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestLegacyRefundWebhook_OutboxFailureStillCancelsTheTickets(t *testing.T) {
	e := newScanEnv(t, "refund.read")
	ctx := context.Background()
	pool := e.srv.pgxPool

	var refundID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO refunds (payment_intent_id, org_id, order_id, amount, currency, reason, state, requested_by)
		VALUES ($1, $2, $3, 5000, 'EUR', 'legacy outbox test', 'provider_pending', 'legacy-test') RETURNING id`,
		e.f.pay, e.org, e.f.order).Scan(&refundID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM refund_events WHERE refund_id = $1`, refundID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM outbox_events WHERE aggregate_id = $1`, refundID.String())
	})

	// The outbox refuses every refund event of this refund and its tickets.
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	name := "test_refuse_refund_events_" + suffix
	e.exec(t, fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $f$
		BEGIN
			IF NEW.event_type IN ('v1.ticket.refunded', 'v1.scanner.ticket.refunded')
			   AND NEW.aggregate_id::text IN ('%s', '%s', '%s') THEN
				RAISE EXCEPTION 'test: the outbox refuses this event';
			END IF;
			RETURN NEW;
		END $f$`, name, refundID, e.f.tickets[0], e.f.tickets[1]))
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON outbox_events`, name))
		_, _ = pool.Exec(c, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, name))
	})
	e.exec(t, fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON outbox_events FOR EACH ROW EXECUTE FUNCTION %s()`, name, name))

	body := []byte(fmt.Sprintf(`{"refund_id":%q,"provider_refund_id":"re_legacy_%s","event_type":"refund.succeeded"}`, refundID, suffix))
	req, err := http.NewRequest(http.MethodPost, e.pf.ts.URL+"/v1/refunds/webhook", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", signStripe("whsec_pay03", body))
	resp, err := e.pf.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"processed":true`) {
		t.Fatalf("refund webhook = %d %s; want 200 processed:true", resp.StatusCode, raw)
	}

	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM refunds WHERE id = $1`, refundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "succeeded" {
		t.Fatalf("refund state = %s; want succeeded", state)
	}
	for i := range e.f.tickets {
		if st, _ := e.f.ticket(t, i); st != "cancelled" {
			t.Fatalf("ticket %d is %q after a full refund whose events failed; want cancelled", i, st)
		}
	}
}
