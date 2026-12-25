//go:build integration

// refund_scanned_round3_integration_test.go - review round 2 of the
// scanned-ticket refund block: an admitted scan event counts, two first
// attempts at once notify once, a whole-payment refund is stopped at the
// claim, the ticket-cancel route refuses money for a scanned ticket before it
// cancels anything, and the "first scanned ticket" is always the same one.
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/config"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

type scanEnv struct {
	srv   *Server
	pf    *prom0113Fixture
	org   uuid.UUID
	key   string
	f     *pay03Fixture
	calls *atomic.Int32
	stub  *stubStripe
}

func newScanEnv(t *testing.T, scopes ...string) *scanEnv {
	t.Helper()
	stub := newStubStripe(t)
	srv, _ := productionIntegrationServerCfg(t, func(c *config.Config) { c.StripeAPIBaseURL = stub.baseURL() })
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	pf := &prom0113Fixture{ts: ts, client: ts.Client(), q: gen.New(srv.pgxPool)}
	ctx := context.Background()
	user, err := pf.q.InsertUser(ctx, "scan3-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	pf.userID = user.ID
	org := pf.org(t, "SCAN3")
	// An owner with an address, so the owners can be told.
	if _, err := srv.pgxPool.Exec(ctx, `INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, 'org_admin', 'active')`, user.ID, org); err != nil {
		t.Fatal(err)
	}
	if len(scopes) == 0 {
		scopes = []string{"refund.read", "refund.create", "refund.approve"}
	}
	key := pf.key(t, org, scopes...)
	stub.sessionPI = "pi_scan3_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	calls := &atomic.Int32{}
	stub.refundHandler = func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"re_%s","status":"succeeded"}`, uuid.NewString()[:8])
	}
	f := newPay03Order(t, srv.pgxPool, org, "stripe")
	t.Cleanup(func() {
		c := context.Background()
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM scan_events WHERE ticket_id = ANY($1)`, []uuid.UUID{f.tickets[0], f.tickets[1]})
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM refund_scan_blocks WHERE org_id = $1`, org)
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'org_id' = $2`, refunds.JobTypeScannedAlertEmail, org.String())
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM outbox_events WHERE payload->>'org_id' = $1`, org.String())
		_, _ = srv.pgxPool.Exec(c, `DELETE FROM memberships WHERE org_id = $1`, org)
	})
	return &scanEnv{srv: srv, pf: pf, org: org, key: key, f: f, calls: calls, stub: stub}
}

func (e *scanEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.srv.pgxPool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func (e *scanEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.srv.pgxPool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// scanEvent records an admitted gate scan of ticket i, as the scanner of org
// writes it (used_at is left unset, as when its stamping failed).
func (e *scanEnv) scanEvent(t *testing.T, org uuid.UUID, i int) {
	t.Helper()
	e.exec(t, `INSERT INTO scan_events (org_id, session_id, ticket_id, credential_code, scanned_at, result)
		VALUES ($1, $2, $3, $4, now(), 'admitted')`, org, e.f.session, e.f.tickets[i], "scan3-"+uuid.NewString())
}

func (e *scanEnv) createRefund(t *testing.T, i int) (int, map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"items":[{"ticket_id":%q}],"reason":"scan3"}`, e.f.tickets[i])
	return refundOrgPost(t, e.pf, "/v1/organizations/"+e.org.String()+"/orders/"+e.f.order.String()+"/refunds", e.key, "scan3-"+uuid.NewString(), body)
}

// Item 9: an admitted scan event of the ticket's own organization blocks the
// refund even when used_at was never stamped; another organization's scan
// event does not.
func TestRefundScanned_AdmittedScanEventCounts(t *testing.T) {
	e := newScanEnv(t)
	other := e.pf.org(t, "SCAN3-OTHER")
	e.scanEvent(t, other, 1)
	e.scanEvent(t, e.org, 0)
	if st, out := e.createRefund(t, 0); st != http.StatusConflict || prom0113Code(out) != refunds.CodeTicketScanned {
		t.Fatalf("refund of a ticket with an admitted scan event: %d %v; want 409 %s", st, out, refunds.CodeTicketScanned)
	}
	if st, out := e.createRefund(t, 1); st != http.StatusAccepted {
		t.Fatalf("another organization's scan event blocked the refund: %d %v", st, out)
	}
}

// Item 3: ten first attempts at once journal ten attempts and notify ONCE.
func TestRefundScanned_ConcurrentFirstAttemptsNotifyOnce(t *testing.T) {
	e := newScanEnv(t)
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, e.f.tickets[0])
	engine := e.srv.refundEngine()
	actor := refunds.Actor{Type: "user", ID: uuid.NewString()}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			engine.RecordScannedBlock(context.Background(), e.org, e.f.tickets[0], actor, "test")
		}()
	}
	wg.Wait()
	if n := e.count(t, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'org_id' = $2`, refunds.JobTypeScannedAlertEmail, e.org.String()); n != 1 {
		t.Fatalf("owner e-mail jobs = %d; want 1", n)
	}
	if n := e.count(t, `SELECT attempts FROM refund_scan_blocks WHERE ticket_id = $1`, e.f.tickets[0]); n != 10 {
		t.Fatalf("attempts = %d; want 10", n)
	}
}

// Item 5: a refund of the whole payment (no ticket of its own), queued before
// a ticket of that payment was scanned, is stopped at the claim.
func TestRefundScanned_WholePaymentRefundStoppedAtClaim(t *testing.T) {
	e := newScanEnv(t)
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, e.f.tickets[1])
	var id uuid.UUID
	if err := e.srv.pgxPool.QueryRow(context.Background(), `INSERT INTO refunds (payment_intent_id, org_id, amount, currency, reason,
		state, settlement, provider, origin, cancel_ticket)
		VALUES ($1, $2, 5000, 'EUR', 'whole payment', 'provider_pending', 'provider', 'stripe', 'arena', false) RETURNING id`,
		e.f.pay, e.org).Scan(&id); err != nil {
		t.Fatal(err)
	}
	got, err := e.srv.refundEngine().Drive(context.Background(), id)
	if err != nil {
		t.Fatalf("drive: %v", err)
	}
	if got.State != "failed" || got.FailureCode == nil || *got.FailureCode != "ticket_scanned" || e.calls.Load() != 0 {
		t.Fatalf("whole-payment refund = %s/%v with %d provider call(s); want failed/ticket_scanned and none", got.State, got.FailureCode, e.calls.Load())
	}
}

// Item 4: the ticket-cancel route refuses money for a scanned ticket BEFORE
// it cancels anything, and journals the attempt; without money it cancels.
func TestRefundScanned_TicketCancelRouteRefusesMoneyFirst(t *testing.T) {
	e := newScanEnv(t, "ticket.cancel", "refund.read")
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = ANY($1)`, []uuid.UUID{e.f.tickets[0], e.f.tickets[1]})
	for _, mode := range []string{"manual", "automatic"} {
		st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+e.f.tickets[0].String()+"/cancel", e.key,
			fmt.Sprintf(`{"reason":"scan3","refund_mode":%q}`, mode))
		if st != http.StatusConflict || prom0113Code(out) != refunds.CodeTicketScanned {
			t.Fatalf("cancel with refund_mode %s: %d %v; want 409 %s", mode, st, out, refunds.CodeTicketScanned)
		}
	}
	if st, _ := e.f.ticket(t, 0); st != "active" {
		t.Fatalf("the ticket is %q after a refused cancellation; want active", st)
	}
	if n := e.count(t, `SELECT count(*) FROM refunds WHERE payment_intent_id = $1`, e.f.pay); n != 0 {
		t.Fatalf("a refused cancellation wrote %d refund(s)", n)
	}
	if n := e.count(t, `SELECT attempts FROM refund_scan_blocks WHERE ticket_id = $1`, e.f.tickets[0]); n != 2 {
		t.Fatalf("journaled attempts = %d; want 2", n)
	}
	if st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+e.f.tickets[1].String()+"/cancel", e.key,
		`{"reason":"scan3","refund_mode":"none"}`); st != http.StatusOK {
		t.Fatalf("cancel without money: %d %v; want 200", st, out)
	}
}

// Item 7: the scanned ticket a whole-payment check names is always the same
// one (the lowest ticket number), so the once-a-day notice is keyed stably.
// A guard: without the ORDER BY the pick depends on the plan.
func TestRefundScanned_FirstScannedTicketIsStable(t *testing.T) {
	e := newScanEnv(t)
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = ANY($1)`, []uuid.UUID{e.f.tickets[0], e.f.tickets[1]})
	var want uuid.UUID
	if err := e.srv.pgxPool.QueryRow(context.Background(), `SELECT id FROM tickets WHERE id = ANY($1)
		ORDER BY system_ticket_id NULLS LAST, id LIMIT 1`, []uuid.UUID{e.f.tickets[0], e.f.tickets[1]}).Scan(&want); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		got, found, err := e.srv.refundEngine().ScannedTicketOfPayment(context.Background(), e.f.pay)
		if err != nil || !found || got != want {
			t.Fatalf("pick %d = %s (%v, %v); want %s", i, got, found, err, want)
		}
	}
}

// Item 2: an organization with no owner address is never said to be told:
// the refusal reports no_recipient and no e-mail is queued (the operator
// still hears through the sales bot); with only the organization's contact
// address, the notice goes there.
func TestRefundScanned_OwnersNoticeIsHonest(t *testing.T) {
	e := newScanEnv(t)
	ctx := context.Background()
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = ANY($1)`, []uuid.UUID{e.f.tickets[0], e.f.tickets[1]})
	e.exec(t, `DELETE FROM memberships WHERE org_id = $1`, e.org)
	e.exec(t, `UPDATE organizations SET contact_email = NULL WHERE id = $1`, e.org)
	st, out := e.createRefund(t, 0)
	details, _ := out["error"].(map[string]any)["details"].(map[string]any)
	if st != http.StatusConflict || details["owners_notice"] != "no_recipient" {
		t.Fatalf("refusal with nobody to tell: %d %v; want owners_notice %s", st, out, "no_recipient")
	}
	if n := e.count(t, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'org_id' = $2`, refunds.JobTypeScannedAlertEmail, e.org.String()); n != 0 {
		t.Fatalf("an e-mail job was queued for nobody (%d)", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE event_type = $1 AND payload->>'org_id' = $2`, refunds.EventRefundBlockedScanned, e.org.String()); n != 1 {
		t.Fatalf("operator events = %d; want 1", n)
	}

	contact := "contact-" + uuid.NewString()[:8] + "@example.test"
	e.exec(t, `UPDATE organizations SET contact_email = $2 WHERE id = $1`, e.org, contact)
	st, out = e.createRefund(t, 1)
	details, _ = out["error"].(map[string]any)["details"].(map[string]any)
	if st != http.StatusConflict || details["owners_notice"] != "queued" {
		t.Fatalf("refusal with a contact address: %d %v; want owners_notice %s", st, out, "queued")
	}
	var payload []byte
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT payload::text FROM worker_jobs WHERE job_type = $1 AND payload->>'org_id' = $2`,
		refunds.JobTypeScannedAlertEmail, e.org.String()).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	box := &scannedMailbox{}
	if err := delivery.NewScannedAlertHandler(delivery.ScannedAlertOptions{Sender: box, DB: e.srv.pgxPool})(ctx, payload); err != nil {
		t.Fatalf("alert handler: %v", err)
	}
	if len(box.msgs) != 1 || box.msgs[0].To != contact {
		t.Fatalf("notice = %+v; want one to the contact address %s", box.msgs, contact)
	}
}

// failingMailbox refuses one address while fail is set.
type failingMailbox struct {
	scannedMailbox
	failTo   string
	refuseTo string // refused for good
}

func (m *failingMailbox) Send(ctx context.Context, msg email.Message) error {
	if m.refuseTo != "" && msg.To == m.refuseTo {
		return &email.RecipientError{Err: errors.New("550 no such user")}
	}
	if m.failTo != "" && msg.To == m.failTo {
		return fmt.Errorf("mailbox %s refused", msg.To)
	}
	return m.scannedMailbox.Send(ctx, msg)
}

// Item 8: when one owner's address fails, the retried job mails only that
// address; the owners who already have the notice do not get it twice.
func TestRefundScanned_RetryMailsOnlyTheAddressThatFailed(t *testing.T) {
	e := newScanEnv(t)
	ctx := context.Background()
	second, err := e.pf.q.InsertUser(ctx, "scan3-b-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, 'org_admin', 'active')`, second.ID, e.org)
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, e.f.tickets[0])
	if st, _ := e.createRefund(t, 0); st != http.StatusConflict {
		t.Fatalf("create: %d; want 409", st)
	}
	var payload []byte
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT payload::text FROM worker_jobs WHERE job_type = $1 AND payload->>'org_id' = $2`,
		refunds.JobTypeScannedAlertEmail, e.org.String()).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var first string
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT u.email FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.org_id = $1 AND m.role = 'org_admin' AND m.status = 'active' AND u.id <> $2`, e.org, second.ID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	box := &failingMailbox{failTo: second.Email}
	handler := delivery.NewScannedAlertHandler(delivery.ScannedAlertOptions{Sender: box, DB: e.srv.pgxPool})
	if err := handler(ctx, payload); err == nil {
		t.Fatal("a failed address must make the job retry")
	}
	if len(box.msgs) != 1 {
		t.Fatalf("first run sent %d; want 1", len(box.msgs))
	}
	box.failTo = ""
	if err := handler(ctx, payload); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(box.msgs) != 2 || box.msgs[1].To != second.Email {
		t.Fatalf("after the retry: %+v; want exactly one more letter, to %s", box.msgs, second.Email)
	}
	e.exec(t, `DELETE FROM refund_scan_notice_sends WHERE email = ANY($1)`, []string{box.msgs[0].To, box.msgs[1].To})

	// One address is refused for good while the other fails for now: once the
	// other has its letter, the refusal still ends the job as failed.
	box = &failingMailbox{failTo: second.Email, refuseTo: first}
	handler = delivery.NewScannedAlertHandler(delivery.ScannedAlertOptions{Sender: box, DB: e.srv.pgxPool})
	if err := handler(ctx, payload); err == nil || worker.IsPermanent(err) {
		t.Fatalf("one of two addresses may still get it: %v, want a retry", err)
	}
	box.failTo = ""
	if err := handler(ctx, payload); !worker.IsPermanent(err) || len(box.msgs) != 1 {
		t.Fatalf("only the refused address is left: %v, %d letters; want a permanent failure and one letter", err, len(box.msgs))
	}
	e.exec(t, `DELETE FROM refund_scan_notice_sends WHERE email = $1`, second.Email)
}

// stoppingMailbox accepts one letter while the worker is being stopped; every
// later letter fails on the cancelled context.
type stoppingMailbox struct {
	scannedMailbox
	stop context.CancelFunc
}

func (m *stoppingMailbox) Send(ctx context.Context, msg email.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.stop()
	return m.scannedMailbox.Send(ctx, msg)
}

// A letter accepted while the worker stops is remembered, so the retry after
// the restart mails only the other owner.
func TestRefundScanned_StopDuringTheNoticeRepeatsNoLetter(t *testing.T) {
	e := newScanEnv(t)
	ctx := context.Background()
	second, err := e.pf.q.InsertUser(ctx, "scan3-c-"+uuid.NewString()+"@example.test", "x", "en")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO memberships (user_id, org_id, role, status) VALUES ($1, $2, 'org_admin', 'active')`, second.ID, e.org)
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = $1`, e.f.tickets[0])
	if st, _ := e.createRefund(t, 0); st != http.StatusConflict {
		t.Fatalf("create: %d; want 409", st)
	}
	var payload []byte
	if err := e.srv.pgxPool.QueryRow(ctx, `SELECT payload::text FROM worker_jobs WHERE job_type = $1 AND payload->>'org_id' = $2`,
		refunds.JobTypeScannedAlertEmail, e.org.String()).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	jobCtx, stop := context.WithCancel(ctx)
	defer stop()
	stopping := &stoppingMailbox{stop: stop}
	if err := delivery.NewScannedAlertHandler(delivery.ScannedAlertOptions{Sender: stopping, DB: e.srv.pgxPool})(jobCtx, payload); err == nil {
		t.Fatal("the second owner has no letter: the job must be retried")
	}
	if len(stopping.msgs) != 1 {
		t.Fatalf("%d letters before the stop; want 1", len(stopping.msgs))
	}
	box := &scannedMailbox{}
	if err := delivery.NewScannedAlertHandler(delivery.ScannedAlertOptions{Sender: box, DB: e.srv.pgxPool})(ctx, payload); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(box.msgs) != 1 || box.msgs[0].To == stopping.msgs[0].To {
		t.Fatalf("retry mailed %+v; want one letter, not to %s", box.msgs, stopping.msgs[0].To)
	}
	e.exec(t, `DELETE FROM refund_scan_notice_sends WHERE email = ANY($1)`, []string{stopping.msgs[0].To, box.msgs[0].To})
}

// The superadmin's exception is honoured by the per-ticket routes only: the
// flat create refuses a payment with a scanned ticket whatever exceptions
// exist and spends none, the ticket-cancel route refuses an automatic refund
// too, and a manual cancellation (money returned outside arena) spends it.
func TestRefundScanned_ExceptionHonouredByCancelAndFlatCreate(t *testing.T) {
	e := newScanEnv(t, "ticket.cancel", "refund.read", "refund.create")
	e.exec(t, `UPDATE tickets SET used_at = now() WHERE id = ANY($1)`, []uuid.UUID{e.f.tickets[0], e.f.tickets[1]})
	e.dropExceptionsOnCleanup(t)
	e.grantException(t, 0)
	e.grantException(t, 1)
	for _, amount := range []int64{1000, 5000} {
		flat := fmt.Sprintf(`{"payment_intent_id":%q,"amount":%d,"currency":"EUR"}`, e.f.pay, amount)
		if st, out := e.pf.do(t, http.MethodPost, "/v1/refunds", e.key, flat); st != http.StatusConflict || prom0113Code(out) != refunds.CodeTicketScanned {
			t.Fatalf("flat create of %d with live exceptions: %d %v; want 409 %s", amount, st, out, refunds.CodeTicketScanned)
		}
	}
	if a, b := e.exceptionUsedBy(t, 0), e.exceptionUsedBy(t, 1); a != "" || b != "" {
		t.Fatalf("the flat create spent exceptions (%q, %q)", a, b)
	}
	if st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+e.f.tickets[0].String()+"/cancel", e.key,
		`{"reason":"scan3","refund_mode":"automatic","refund_amount":2500}`); st != http.StatusConflict || prom0113Code(out) != refunds.CodeTicketScanned {
		t.Fatalf("automatic cancel with a live exception: %d %v; want 409", st, out)
	}
	if by := e.exceptionUsedBy(t, 0); by != "" {
		t.Fatalf("the refused automatic cancel spent the exception (%q)", by)
	}
	if st, out := e.pf.do(t, http.MethodPost, "/v1/tickets/"+e.f.tickets[0].String()+"/cancel", e.key,
		`{"reason":"scan3","refund_mode":"manual"}`); st != http.StatusOK || e.exceptionUsedBy(t, 0) != "spent" {
		t.Fatalf("manual cancel with a live exception: %d %v, exception %q; want 200 and spent", st, out, e.exceptionUsedBy(t, 0))
	}
	if e.calls.Load() != 0 {
		t.Fatalf("the provider was called %d time(s)", e.calls.Load())
	}
}
