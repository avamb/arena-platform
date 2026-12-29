//go:build integration

package httpserver

// checkout_tickets_email_integration_test.go — tickets_email of the order
// status: the masked buyer address, only while the ticket letter to it is
// queued or sent for every active ticket of a paid order.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestCheckoutStatus_TicketsEmail(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newHostedOrgFixture(t, ctx, pool, "tml")
	defer f.cleanup()
	defer growthCleanup(t, f)()

	stripe := newStubStripe(t)
	srv := buildHostedCheckoutServer(t, pool, stripe.baseURL())

	code, body := f.startWith(t, srv, f.buyerMail, "", nil)
	if code != http.StatusCreated {
		t.Fatalf("checkout/start = %d: %s", code, body)
	}
	var start hostedStartResponse
	if err := json.Unmarshal(body, &start); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		tag, err := pool.Exec(ctx, sql, args...)
		if err != nil {
			t.Fatalf("%.80s: %v", sql, err)
		}
		if tag.RowsAffected() == 0 {
			t.Fatalf("%.80s: no row changed", sql)
		}
	}
	// check reads the status and compares tickets_email; "" means null.
	check := func(step, wantStatus, want string) {
		t.Helper()
		rec := growthGet(srv, "/v1/public/checkout/"+start.CheckoutToken)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d %v: %s", step, rec.Code, err, rec.Body.String())
		}
		if out["status"] != wantStatus {
			t.Fatalf("%s: status = %v, want %s", step, out["status"], wantStatus)
		}
		got, present := out["tickets_email"]
		if !present {
			t.Fatalf("%s: tickets_email is missing from the status", step)
		}
		if want == "" && got != nil {
			t.Fatalf("%s: tickets_email = %v, want null", step, got)
		}
		if want != "" && got != want {
			t.Fatalf("%s: tickets_email = %v, want %q", step, got, want)
		}
		if strings.Contains(strings.ToLower(rec.Body.String()), strings.ToLower(f.buyerMail)) {
			t.Fatalf("%s: the status carries the full buyer address: %s", step, rec.Body.String())
		}
	}
	masked := "h•••@arena-integration.test"

	check("pending order", "pending", "")

	exec(`UPDATE orders SET status = 'paid', paid_at = now() WHERE org_id = $1`, f.orgID)
	check("paid, no tickets yet", "paid", "")

	first, second := uuid.New(), uuid.New()
	for i, id := range []uuid.UUID{first, second} {
		exec(`INSERT INTO tickets (id, checkout_session_id, session_id, tier_id, holder_email, order_id, ordinal)
		      SELECT $1, o.checkout_session_id, $2, $3, $4, o.id, $5 FROM orders o WHERE o.org_id = $6`,
			id, f.sessionID, f.tierID, f.buyerMail, i, f.orgID)
	}
	check("tickets without a letter (delivery suppressed)", "paid", "")

	exec(`INSERT INTO delivery_jobs (ticket_id, recipient_email) VALUES ($1, $2)`, first, f.buyerMail)
	check("one of two tickets has no job", "paid", "")

	// The second job has no address of its own: the holder's is used, and the
	// comparison ignores the case and the spaces around it.
	exec(`UPDATE tickets SET holder_email = '  ' || upper($2) || ' ' WHERE id = $1`, second, f.buyerMail)
	exec(`INSERT INTO delivery_jobs (ticket_id, recipient_email) VALUES ($1, NULL)`, second)
	check("queued", "paid", masked)

	setBoth := func(status string) {
		t.Helper()
		exec(`UPDATE delivery_jobs SET status = $1 WHERE ticket_id IN ($2, $3)`, status, first, second)
	}
	setBoth("processing")
	check("processing", "paid", masked)
	setBoth("sent")
	check("sent", "paid", masked)

	for _, st := range []string{"failed", "disabled", "skipped"} {
		exec(`UPDATE delivery_jobs SET status = $1 WHERE ticket_id = $2`, st, second)
		check("one letter "+st, "paid", "")
	}
	setBoth("sent")

	exec(`UPDATE delivery_jobs SET recipient_email = 'friend@example.test' WHERE ticket_id = $1`, second)
	check("resent to another address", "paid", "")

	// A ticket that is no longer active does not count.
	exec(`UPDATE tickets SET status = 'cancelled' WHERE id = $1`, second)
	check("the other ticket is cancelled", "paid", masked)

	exec(`UPDATE orders SET status = 'refunded' WHERE org_id = $1`, f.orgID)
	check("refunded order", "refunded", "")
}
