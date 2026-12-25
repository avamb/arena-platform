//go:build integration

// refund_used_tickets_integration_test.go: a refund of the whole payment that
// the provider reports (made in its dashboard, or told through the old refund
// webhook) cancels only the tickets that were not used at the gate.
package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/htickets"
)

var useTicketSQL = map[string]string{
	"used_at": `UPDATE tickets SET used_at = now() WHERE id = $1`,
	"barcode": `INSERT INTO barcodes (ticket_id, authority_id, external_ref, status, scanned_at)
		SELECT $1, id, gen_random_uuid()::text, 'scanned', now() FROM barcode_authorities WHERE type = 'platform'`,
	"scan_event": `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, result)
		SELECT ev.org_id, t.session_id, t.id, 'x-' || t.id, now(), 'admitted' FROM tickets t
		JOIN sessions s ON s.id = t.session_id JOIN events ev ON ev.id = s.event_id WHERE t.id = $1`,
}

// wholeRefund is one provider event about a refund of the whole payment;
// deliver sends it (again) and returns the answer.
type wholeRefund struct {
	deliver func() (int, map[string]any)
	// recorded: the refund counts as money returned.
	recorded string
}

// wholeRefunds are the two routes such an event arrives on.
func (e *dashEnv) wholeRefunds(t *testing.T, amount int) map[string]wholeRefund {
	t.Helper()
	ref, old := "re_used_"+uuid.NewString(), uuid.New()
	e.stub.setRefund(ref, "succeeded", amount, "eur", e.piRef)
	return map[string]wholeRefund{
		"dashboard": {deliver: func() (int, map[string]any) { return e.post(t, "refund.updated", ref, e.piRef, amount) },
			recorded: fmt.Sprintf(`provider_refund_id = '%s' AND state = 'succeeded'`, ref)},
		"old_webhook": {deliver: func() (int, map[string]any) {
			e.exec(t, `INSERT INTO refunds (id, payment_intent_id, org_id, amount, currency, reason, state, approved_at)
				VALUES ($1, $2, $3, $4, 'EUR', 'old', 'provider_pending', now()) ON CONFLICT DO NOTHING`, old, e.f.pay, e.org, amount)
			body := fmt.Sprintf(`{"refund_id":%q,"provider_refund_id":"re_%s","event_type":"refund.succeeded"}`, old, old)
			req := httptest.NewRequest(http.MethodPost, "/v1/refunds/webhook", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Stripe-Signature", signStripe("whsec_pay03", []byte(body)))
			rec := httptest.NewRecorder()
			e.srv.router.ServeHTTP(rec, req)
			out := map[string]any{}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			return rec.Code, out
		}, recorded: fmt.Sprintf(`id = '%s' AND state = 'succeeded'`, old)},
	}
}

func newUsedEnv(t *testing.T) *dashEnv {
	t.Helper()
	e := newDashEnv(t, "USED")
	t.Cleanup(func() {
		ids := []uuid.UUID{e.f.tickets[0], e.f.tickets[1]}
		e.exec(t, `DELETE FROM scan_events WHERE ticket_id = ANY($1)`, ids)
		e.exec(t, `DELETE FROM barcodes WHERE ticket_id = ANY($1)`, ids)
		e.exec(t, `UPDATE tickets SET refund_id = NULL WHERE id = ANY($1)`, ids)
		e.exec(t, `DELETE FROM outbox_events WHERE aggregate_id IN (SELECT id::text FROM refunds WHERE org_id = $1)`, e.org)
		e.exec(t, `DELETE FROM refund_events WHERE refund_id IN (SELECT id FROM refunds WHERE org_id = $1)`, e.org)
	})
	return e
}

func (e *dashEnv) text(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := e.srv.pgxPool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
	return s
}

// keptOnly: the order is refunded, used tickets are active on a hold that says
// why, the places of the others are free, and only the others were announced.
func (e *dashEnv) keptOnly(t *testing.T, used ...uuid.UUID) {
	t.Helper()
	n := len(used)
	e.state(t, fmt.Sprintf("refunded active %d held %d", n, n))
	if got := e.text(t, `SELECT count(*)::text FROM tickets WHERE id = ANY($1) AND status = 'active' AND refund_id IS NULL
		AND refund_price IS NULL AND review_hold_reason LIKE '%already used at the gate%'`, used); got != fmt.Sprint(n) {
		t.Errorf("%s of %d used tickets are untouched with the reason on the hold", got, n)
	}
	if got := e.text(t, `SELECT capacity_sold::text FROM inventory_ledger WHERE session_id = $1`, e.f.session); got != fmt.Sprint(n) {
		t.Errorf("%s places are sold, want %d", got, n)
	}
	for _, id := range e.f.tickets {
		want := "1"
		for _, u := range used {
			if u == id {
				want = "0"
			}
		}
		if got := e.text(t, `SELECT count(*)::text FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'v1.ticket.refunded'`, id.String()); got != want {
			t.Errorf("ticket %s was announced refunded %s times, want %s", id, got, want)
		}
	}
}

// trace is everything a repeated event could write.
func (e *dashEnv) trace(t *testing.T) string {
	t.Helper()
	return e.text(t, `SELECT (SELECT string_agg(updated_at::text || review_hold || COALESCE(review_hold_reason, ''), ',' ORDER BY id) FROM tickets WHERE order_id = $1)
		|| ' events ' || (SELECT count(*) FROM order_events WHERE order_id = $1)
		|| ' outbox ' || (SELECT count(*) FROM outbox_events WHERE aggregate_id IN (SELECT id::text FROM tickets WHERE order_id = $1 UNION SELECT id::text FROM refunds WHERE org_id = $2))
		|| ' letters ' || (SELECT count(*) FROM worker_jobs WHERE job_type LIKE 'refund.%' AND payload::text LIKE '%' || $1::text || '%')
		|| ' refunds ' || (SELECT count(*) FROM refunds WHERE org_id = $2)`, e.f.order, e.org)
}

func TestRefundUsedTickets_WholeRefundCancelsOnlyTheUnused(t *testing.T) {
	for _, route := range []string{"dashboard", "old_webhook"} {
		for how, sql := range useTicketSQL {
			t.Run(route+"/"+how, func(t *testing.T) {
				e := newUsedEnv(t)
				e.exec(t, sql, e.f.tickets[1])
				event := e.wholeRefunds(t, 5000)[route]
				if code, body := event.deliver(); code != http.StatusOK || body["processed"] != true {
					t.Fatalf("delivery = %d %v", code, body)
				}
				e.keptOnly(t, e.f.tickets[1])
				before := e.trace(t)
				if code, body := event.deliver(); code >= 300 {
					t.Fatalf("repeated delivery = %d %v", code, body)
				}
				if after := e.trace(t); after != before {
					t.Errorf("a repeated event changed\n%s\nto\n%s", before, after)
				}
			})
		}
		t.Run(route+"/both_used", func(t *testing.T) {
			e := newUsedEnv(t)
			for _, id := range e.f.tickets {
				e.exec(t, useTicketSQL["used_at"], id)
			}
			if code, body := e.wholeRefunds(t, 5000)[route].deliver(); code != http.StatusOK {
				t.Fatalf("delivery = %d %v", code, body)
			}
			e.keptOnly(t, e.f.tickets[0], e.f.tickets[1])
		})
		// The scan is being written when the event arrives: the decision waits
		// for it.
		t.Run(route+"/scan_at_the_same_time", func(t *testing.T) {
			e := newUsedEnv(t)
			event := e.wholeRefunds(t, 5000)[route]
			scan, err := e.srv.pgxPool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = scan.Rollback(context.Background()) }()
			if _, err := scan.Exec(t.Context(), useTicketSQL["used_at"], e.f.tickets[1]); err != nil {
				t.Fatal(err)
			}
			done := make(chan int, 1)
			go func() {
				code, _ := event.deliver()
				done <- code
			}()
			select {
			case code := <-done:
				t.Fatalf("answered %d while a scan was being written", code)
			case <-time.After(500 * time.Millisecond):
			}
			if err := scan.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if code := <-done; code != http.StatusOK {
				t.Fatalf("delivery = %d", code)
			}
			e.keptOnly(t, e.f.tickets[1])
		})
		// Whether a ticket was used cannot be read: nothing is recorded, and
		// the provider's next delivery decides.
		t.Run(route+"/the_check_fails_once", func(t *testing.T) {
			e := newUsedEnv(t)
			event := e.wholeRefunds(t, 5000)[route]
			e.exec(t, useTicketSQL["scan_event"], e.f.tickets[1])
			lock, err := e.srv.pgxPool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Rollback(context.Background()) }()
			if _, err := lock.Exec(t.Context(), `LOCK TABLE scan_events IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan int, 1)
			go func() {
				code, _ := event.deliver()
				done <- code
			}()
			cancelled := false
			for deadline := time.Now().Add(20 * time.Second); !cancelled && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if err := e.srv.pgxPool.QueryRow(t.Context(), `SELECT COALESCE(bool_or(pg_cancel_backend(pid)), false) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%scan_events%' AND pid <> pg_backend_pid()`).Scan(&cancelled); err != nil {
					t.Fatal(err)
				}
			}
			code := <-done
			if err := lock.Rollback(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !cancelled || code != http.StatusInternalServerError {
				t.Fatalf("scan state read: stopped %v, answer %d; want the check stopped and 500", cancelled, code)
			}
			e.state(t, "paid active 2 held 0")
			if n := e.count(t, event.recorded); n != 0 {
				t.Fatal("the refund was recorded although its tickets were not decided")
			}
			if code, body := event.deliver(); code != http.StatusOK || body["processed"] != true {
				t.Fatalf("next delivery = %d %v", code, body)
			}
			e.keptOnly(t, e.f.tickets[1])
		})
	}
}

// A cart with goods: the goods' order is refunded, the unused ticket goes, the
// used one stays.
// REFUND_TICKET of a used ticket kept by a whole refund closes the ticket and
// leaves the order refunded: all its money is back already.
func TestRefundUsedTickets_GatewayRefundKeepsTheOrderRefunded(t *testing.T) {
	e := newUsedEnv(t)
	for _, id := range e.f.tickets {
		e.exec(t, useTicketSQL["used_at"], id)
	}
	if code, body := e.wholeRefunds(t, 5000)["dashboard"].deliver(); code != http.StatusOK {
		t.Fatalf("delivery = %d %v", code, body)
	}
	e.keptOnly(t, e.f.tickets[0], e.f.tickets[1])
	res, err := e.srv.ticketsHandler().RefundTicketForGateway(t.Context(), htickets.GatewayRefundParams{
		TicketID: e.f.tickets[0], OrgID: e.org, Reason: "site refund", Actor: "gateway:1",
	})
	if err != nil || res.OrderStatus != "refunded" {
		t.Errorf("gateway refund: order status %q, err %v; want refunded", res.OrderStatus, err)
	}
	e.state(t, "refunded active 1 held 1")
}

func TestRefundUsedTickets_MixedCart(t *testing.T) {
	e := newUsedEnv(t)
	shopID := e.goods(t)
	e.exec(t, useTicketSQL["used_at"], e.f.tickets[1])
	if code, body := e.wholeRefunds(t, 6000)["dashboard"].deliver(); code != http.StatusOK {
		t.Fatalf("delivery = %d %v", code, body)
	}
	e.keptOnly(t, e.f.tickets[1])
	if got := e.text(t, `SELECT status || ' ' || refunded_minor FROM shop_orders WHERE id = $1`, shopID); got != "refunded 1000" {
		t.Errorf("goods order = %s, want refunded 1000", got)
	}
}
