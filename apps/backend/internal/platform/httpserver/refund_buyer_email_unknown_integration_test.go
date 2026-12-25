//go:build integration

package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// TestRefundBuyerEmail_NoAnswerIsNotRequeued: the refund sweep asks for the
// letter of every unmailed refund again. When the mail server has the letter
// and never answered, or the worker died while waiting, it must not.
func TestRefundBuyerEmail_NoAnswerIsNotRequeued(t *testing.T) {
	stub := newStubStripe(t)
	srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = stub.baseURL() })
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	pf := &prom0113Fixture{ts: ts, client: ts.Client(), q: gen.New(srv.pgxPool)}
	ctx := context.Background()
	user, err := pf.q.InsertUser(ctx, "refund-unknown-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	pf.userID = user.ID
	org := pf.org(t, "RUNKNOWN")
	stub.refundHandler = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"re_`+uuid.NewString()[:8]+`","status":"succeeded"}`)
	}
	stub.sessionPI = "pi_runknown_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	engine := srv.refundEngine()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := srv.pgxPool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	newBatch := func() string {
		f := newPay03Order(t, srv.pgxPool, org, "stripe")
		exec(`UPDATE orders SET buyer_email = 'unknown@refund.test', buyer_name = 'Ana Perez' WHERE id = $1`, f.order)
		res, err := engine.CreateBatch(ctx, refunds.BatchInput{
			OrgID: org, OrderID: f.order, Reason: "unknown", CancelTickets: true, NotifyBuyer: true,
			IdempotencyKey: "runknown-" + uuid.NewString(), Approved: true,
			Items: []refunds.Item{{TicketID: f.tickets[0]}},
		})
		if err != nil {
			t.Fatal(err)
		}
		b := res.BatchID.String()
		clean := func() {
			exec(`DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'batch_id' = $2`, refunds.JobTypeBuyerEmail, b)
		}
		clean()
		t.Cleanup(clean)
		return b
	}
	requeued := func(batch string) (n int) {
		t.Helper()
		if _, err := engine.RequeueBuyerNotices(ctx, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := srv.pgxPool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'batch_id' = $2`,
			refunds.JobTypeBuyerEmail, batch).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	sender := &recordingSender{fail: &email.OutcomeUnknownError{Err: errors.New("i/o timeout")}}
	handler := delivery.NewRefundEmailHandler(delivery.RefundEmailOptions{
		HandlerOptions: delivery.HandlerOptions{TicketQueries: pf.q, CredentialQueries: pf.q, DeliveryJobQueries: pf.q, Sender: sender},
		DB:             srv.pgxPool,
	})
	run := func(batch, job string, attempt int) error {
		raw, _ := json.Marshal(refunds.BuyerEmailPayload{BatchID: batch})
		return handler(worker.ContextWithAttempt(worker.ContextWithJobID(ctx, job), attempt, worker.LetterMaxAttempts), raw)
	}

	b1 := newBatch()
	if err := run(b1, uuid.NewString(), 1); !worker.IsPermanent(err) || !strings.Contains(err.Error(), org.String()) || !strings.Contains(err.Error(), "order ") {
		t.Fatalf("no answer from the mail server: %v, want a permanent failure that names the order and the organization", err)
	}
	if n := requeued(b1); n != 0 {
		t.Fatalf("the sweep queued %d more letters", n)
	}

	// The worker died while it waited: the refunds are claimed, the letter is
	// handed over, and the same job runs again.
	b2, job := newBatch(), uuid.NewString()
	var refundID, orderID uuid.UUID
	if err := srv.pgxPool.QueryRow(ctx, `UPDATE refunds SET buyer_notice_claimed_at = now() WHERE batch_id = $1 RETURNING id, order_id`, b2).
		Scan(&refundID, &orderID); err != nil {
		t.Fatal(err)
	}
	letterID, err := emailstatus.Begin(ctx, srv.pgxPool, emailstatus.NewLetter{ID: emailstatus.JobLetterID(job, 1), OrgID: org, OrderID: &orderID,
		Kind: emailstatus.KindRefund, Recipient: "unknown@refund.test", RefundIDs: []uuid.UUID{refundID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := emailstatus.MarkHandedOver(ctx, srv.pgxPool, letterID); err != nil {
		t.Fatal(err)
	}
	if err := run(b2, job, 2); !worker.IsPermanent(err) {
		t.Fatalf("rerun after a crash: %v, want a permanent failure", err)
	}
	if n := requeued(b2); n != 0 {
		t.Fatalf("the sweep queued %d more letters after a crash", n)
	}

	// A refused address: the sweep asks again, and after its last try the
	// operator hears which order of which organization it was.
	b3 := newBatch()
	if err := srv.pgxPool.QueryRow(ctx, `SELECT order_id FROM refund_batches WHERE id = $1`, b3).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	sender.fail = &email.RecipientError{Err: errors.New("550 5.1.1 no such user")}
	if err := run(b3, uuid.NewString(), 1); !worker.IsPermanent(err) {
		t.Fatalf("refused address: %v, want a permanent failure", err)
	}
	exec(`INSERT INTO worker_jobs (job_type, payload, status, max_attempts, created_at)
		SELECT $1, jsonb_build_object('batch_id', $2::text), 'failed', 12, now() FROM generate_series(1, 6)`, refunds.JobTypeBuyerEmail, b3)
	told := &lostNoticeChat{}
	if _, err := engine.AlertLostBuyerNotices(ctx, told); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(told.text, orderID.String()) || !strings.Contains(told.text, org.String()) {
		t.Fatalf("the operator was not told about the refused letter: %q", told.text)
	}
	if n := requeued(b3); n != 6 {
		t.Fatalf("the sweep queued %d more letters after the alert", n-6)
	}
}

// lostNoticeChat collects the operator's messages.
type lostNoticeChat struct{ text string }

func (c *lostNoticeChat) Send(_ context.Context, html string) error {
	c.text += html + "\n"
	return nil
}
