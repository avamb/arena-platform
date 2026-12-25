//go:build integration

// letter_outcome_integration_test.go: what the queue does with a ticket letter
// when the mail server is down, refuses the address, or takes the message and
// never answers. The jobs run on the real worker loop with short pauses, on a
// queue that sees only the test's own tickets.
package delivery

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opswatchdog"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// Modes of relayServer.
const (
	relayDown     = "down"     // drops the connection at once
	relayUp       = "up"       // accepts everything
	relayRefuses  = "refuses"  // 550 to RCPT TO
	relayNoAnswer = "noanswer" // takes the whole message, then drops the connection
)

// relayServer is an SMTP server for many sessions whose mode can change.
type relayServer struct {
	Addr string

	mu       sync.Mutex
	mode     string
	sessions int
	messages []string
}

func newRelayServer(t *testing.T, mode string) *relayServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s := &relayServer{Addr: ln.Addr().String(), mode: mode}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *relayServer) set(mode string) { s.mu.Lock(); defer s.mu.Unlock(); s.mode = mode }

func (s *relayServer) counts() (sessions, messages int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions, len(s.messages)
}

func (s *relayServer) serve(conn net.Conn) {
	defer conn.Close()
	s.mu.Lock()
	s.sessions++
	mode := s.mode
	s.mu.Unlock()
	if mode == relayDown {
		return
	}
	say := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	say("220 relay")
	r := bufio.NewReader(conn)
	var body strings.Builder
	inData := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch {
		case inData && line == ".\r\n":
			inData = false
			s.mu.Lock()
			s.messages = append(s.messages, body.String())
			s.mu.Unlock()
			if mode == relayNoAnswer {
				return
			}
			say("250 OK")
		case inData:
			body.WriteString(line)
		case strings.HasPrefix(line, "RCPT") && mode == relayRefuses:
			say("550 5.1.1 no such user")
		case strings.HasPrefix(line, "DATA"):
			inData = true
			say("354 go ahead")
		default:
			say("250 OK")
		}
	}
}

// ticketQueue is the real queue restricted to the test's tickets.
type ticketQueue struct {
	*worker.PGQueue
	pool    *pgxpool.Pool
	tickets []string
}

func (q *ticketQueue) ClaimNext(ctx context.Context, id string) (*worker.Job, error) {
	j := &worker.Job{}
	err := q.pool.QueryRow(ctx, `
		UPDATE worker_jobs SET status = 'claimed', attempts = attempts + 1, claimed_at = now(), claimed_by = $1
		WHERE  id = (SELECT id FROM worker_jobs WHERE status = 'pending' AND scheduled_at <= now()
		               AND job_type = $2 AND payload->>'ticket_id' = ANY($3)
		             ORDER BY scheduled_at, created_at FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING id::text, job_type, payload, attempts, max_attempts`, id, JobType, q.tickets).
		Scan(&j.ID, &j.Type, &j.Payload, &j.Attempts, &j.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

func (q *ticketQueue) ReclaimStale(context.Context, time.Duration) (int, error) { return 0, nil }

type letterRig struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	seed    orderLetterSeed
	relay   *relayServer
	handler worker.HandlerFunc
	tickets []string
}

func newLetterRig(t *testing.T, mode string) *letterRig {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	t.Cleanup(cleanup)
	// The fixture's date is fixed and may be over by now.
	if _, err := pool.Exec(ctx, `UPDATE sessions SET doors_open_at = NULL, sales_end_at = now() + interval '20 days',
		start_at = now() + interval '20 days', end_at = now() + interval '20 days 2 hours' WHERE id = $1`, seed.SessionID); err != nil {
		t.Fatal(err)
	}
	relay := newRelayServer(t, mode)
	q := gen.New(pool)
	r := &letterRig{t: t, ctx: ctx, pool: pool, seed: seed, relay: relay, handler: NewHandler(HandlerOptions{
		TicketQueries: q, DeliveryJobQueries: q, CredentialQueries: q, Sender: buildSMTPSender(relay.Addr), Logger: testLogger(),
	})}
	for _, id := range seed.TicketIDs {
		r.tickets = append(r.tickets, id.String())
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_dead_letter WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
	})
	return r
}

// enqueue queues one job per ticket, as the issuance does.
func (r *letterRig) enqueue() {
	r.t.Helper()
	for _, id := range r.tickets {
		if _, err := worker.EnqueuePayload(r.ctx, r.pool, JobType, Payload{TicketID: id, Locale: "en"}, worker.LetterMaxAttempts); err != nil {
			r.t.Fatal(err)
		}
	}
}

// work runs the worker loop until until() holds.
func (r *letterRig) work(until func() bool) {
	r.t.Helper()
	reg := worker.NewRegistry()
	reg.Register(JobType, r.handler)
	w, err := worker.New(worker.Options{
		Queue: &ticketQueue{PGQueue: worker.NewPGQueue(r.pool), pool: r.pool, tickets: r.tickets}, Registry: reg, Logger: testLogger(),
		PollInterval: 10 * time.Millisecond, RetryBackoffBase: 20 * time.Millisecond, RetryBackoffMax: 100 * time.Millisecond,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(r.ctx)
	go func() { _ = w.Run(ctx) }()
	defer func() { cancel(); _ = w.Stop() }()
	for deadline := time.Now().Add(60 * time.Second); !until(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatal("the worker did not get there in time")
		}
	}
}

func (r *letterRig) jobs(where string) (n int) {
	r.t.Helper()
	if err := r.pool.QueryRow(r.ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'ticket_id' = ANY($2) AND `+where,
		JobType, r.tickets).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return
}

func (r *letterRig) idle() bool { return r.jobs(`status IN ('pending', 'claimed')`) == 0 }

func (r *letterRig) wantDeliveries(status string) {
	r.t.Helper()
	for id, got := range jobStatuses(r.ctx, r.t, r.pool, r.seed.JobIDs) {
		if got != status {
			r.t.Errorf("delivery job %s is %q, want %q", id, got, status)
		}
	}
}

// age moves the letters and their jobs into the past.
func (r *letterRig) age(d string) {
	r.t.Helper()
	for _, sql := range []string{
		`UPDATE delivery_jobs SET queued_at = queued_at - $2::interval WHERE ticket_id::text = ANY($1)`,
		`UPDATE worker_jobs SET created_at = created_at - $2::interval, scheduled_at = scheduled_at - $2::interval WHERE payload->>'ticket_id' = ANY($1)`,
	} {
		if _, err := r.pool.Exec(r.ctx, sql, r.tickets, d); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *letterRig) sweep() {
	r.t.Helper()
	if _, err := RedeliverLost(r.ctx, r.pool, time.Now()); err != nil {
		r.t.Fatal(err)
	}
}

func TestLetterOutcome_ServerDownThenUpSendsOneLetter(t *testing.T) {
	r := newLetterRig(t, relayDown)
	r.enqueue()
	r.work(func() bool { return r.jobs(`attempts >= 3`) == 3 })
	r.relay.set(relayUp)
	r.work(r.idle)
	if _, n := r.relay.counts(); n != 1 {
		t.Fatalf("the relay got %d letters for one order, want 1", n)
	}
	r.wantDeliveries(StatusSent)
	if n := r.jobs(`status = 'done'`); n != 3 {
		t.Errorf("%d jobs done, want 3", n)
	}
}

func TestLetterOutcome_RefusedAddressIsTriedOnce(t *testing.T) {
	r := newLetterRig(t, relayRefuses)
	r.enqueue()
	r.work(r.idle)
	if sessions, _ := r.relay.counts(); sessions != 1 {
		t.Fatalf("the refused address was tried %d times, want 1", sessions)
	}
	if n := r.jobs(`status = 'failed' AND last_error LIKE 'permanent: %'`); n != 1 {
		t.Errorf("%d jobs failed for good, want 1", n)
	}
	r.wantDeliveries(StatusFailed)
	r.age("2 hours")
	r.sweep()
	if !r.idle() {
		t.Error("the sweep queued a refused letter again")
	}
}

// TestLetterOutcome_NoAnswerIsNeverRepeated: the relay has the whole message;
// whether it sent it nobody knows, so no retry, sibling job, sweep or rerun
// sends it again.
func TestLetterOutcome_NoAnswerIsNeverRepeated(t *testing.T) {
	r := newLetterRig(t, relayNoAnswer)
	r.enqueue()
	r.work(r.idle)
	r.wantDeliveries(StatusFailed)
	var text string
	if err := r.pool.QueryRow(r.ctx, `SELECT last_error FROM worker_dead_letter WHERE payload->>'ticket_id' = ANY($1)`, r.tickets).Scan(&text); err != nil {
		t.Fatalf("dead letter: %v", err)
	}
	if !strings.HasPrefix(text, "permanent: ") || !strings.Contains(text, "check whether it arrived before resending") {
		t.Errorf("the operator reads %q", text)
	}
	r.age("2 hours")
	r.sweep()
	r.work(r.idle)
	// The worker died before it could store the outcome: the same job again.
	for _, id := range r.tickets {
		if err := r.handler(worker.ContextWithAttempt(r.ctx, 2, worker.LetterMaxAttempts), mustJSON(t, Payload{TicketID: id})); err != nil {
			t.Errorf("rerun: %v", err)
		}
	}
	// The record outlives the daily clean-up as evidence.
	if _, err := r.pool.Exec(r.ctx, `UPDATE email_letters SET sent_at = now() - interval '3 days' WHERE order_id = $1`, r.seed.OrderID); err != nil {
		t.Fatal(err)
	}
	if err := emailstatus.SweepStale(r.ctx, r.pool); err != nil {
		t.Fatal(err)
	}
	var sending int
	if err := r.pool.QueryRow(r.ctx, `SELECT count(*) FROM email_letters WHERE order_id = $1 AND status = 'sending'`, r.seed.OrderID).Scan(&sending); err != nil || sending != 1 {
		t.Errorf("letters kept as 'sending' = %d (%v), want 1", sending, err)
	}
	if _, n := r.relay.counts(); n != 1 {
		t.Fatalf("the relay got the message %d times, want 1", n)
	}
	// A person may still ask for the letter again.
	r.relay.set(relayUp)
	for _, id := range r.seed.TicketIDs {
		if _, err := gen.New(r.pool).RequeueDeliveryJob(r.ctx, id, &r.seed.RecipientEmail); err != nil {
			t.Fatal(err)
		}
	}
	r.enqueue()
	r.work(r.idle)
	if _, n := r.relay.counts(); n != 2 {
		t.Fatalf("after a resend by hand the relay has %d messages, want 2", n)
	}
	r.wantDeliveries(StatusSent)
}

// TestLetterOutcome_CrashAfterHandoverIsNotRepeated: the worker was killed
// while it waited for the answer. Before the hand-over the letter goes out on
// the next run (TestOrderLetter_UnconfirmedHandoffIsSentAgain), after it not.
func TestLetterOutcome_CrashAfterHandoverIsNotRepeated(t *testing.T) {
	r := newLetterRig(t, relayUp)
	if _, err := gen.New(r.pool).ClaimPendingDeliveryJobsForOrder(r.ctx, r.seed.TicketID); err != nil {
		t.Fatal(err)
	}
	letterID, err := emailstatus.Begin(r.ctx, r.pool, emailstatus.NewLetter{
		OrgID: seedOrgID(r.ctx, t, r.pool, r.seed.OrderID), OrderID: &r.seed.OrderID,
		Kind: emailstatus.KindTicket, Recipient: r.seed.RecipientEmail, DeliveryJobIDs: r.seed.JobIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := emailstatus.MarkHandedOver(r.ctx, r.pool, letterID); err != nil {
		t.Fatal(err)
	}
	r.enqueue()
	r.work(r.idle)
	if _, n := r.relay.counts(); n != 0 {
		t.Fatalf("the letter was sent %d more times", n)
	}
	r.wantDeliveries(StatusFailed)
	if n := r.jobs(`status = 'failed' AND attempts = 1`); n != 1 {
		t.Errorf("%d jobs tell the operator, want 1", n)
	}
}

func TestLetterOutcome_MissingTicketFailsAtOnce(t *testing.T) {
	r := newLetterRig(t, relayUp)
	if err := r.handler(r.ctx, mustJSON(t, Payload{TicketID: uuid.NewString()})); !worker.IsPermanent(err) {
		t.Fatalf("err = %v, want a permanent failure", err)
	}
}

// unknownSender takes the message and never learns the answer.
type unknownSender struct{ calls int }

func (s *unknownSender) Send(context.Context, email.Message) error {
	s.calls++
	return &email.OutcomeUnknownError{Err: errors.New("i/o timeout")}
}

// TestSendRecorded_RerunOfAJobKnowsItsEarlierLetter covers the letters that
// have no delivery job (change, refund, shop): the letter is found by the job
// that sent it.
func TestSendRecorded_RerunOfAJobKnowsItsEarlierLetter(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()
	letter := emailstatus.NewLetter{OrgID: seedOrgID(ctx, t, pool, seed.OrderID), OrderID: &seed.OrderID,
		Kind: emailstatus.KindChange, Recipient: seed.RecipientEmail}
	msg := email.Message{To: seed.RecipientEmail, Subject: "Moved", HTMLBody: "x", TextBody: "x"}
	jobID := uuid.NewString()
	run := func(job string, attempt int) context.Context {
		return worker.ContextWithAttempt(worker.ContextWithJobID(ctx, job), attempt, worker.LetterMaxAttempts)
	}
	unknown, ok := &unknownSender{}, &receiptSender{}
	if err := sendRecorded(run(jobID, 1), unknown, pool, testLogger(), letter, msg, nil); !email.IsOutcomeUnknown(err) {
		t.Fatalf("first run: %v", err)
	}
	if err := sendRecorded(run(jobID, 2), ok, pool, testLogger(), letter, msg, nil); !worker.IsPermanent(err) || !email.IsOutcomeUnknown(err) {
		t.Fatalf("rerun after an unknown outcome: %v", err)
	}
	// The relay's webhook confirmed the letter in the meantime.
	if _, err := pool.Exec(ctx, `UPDATE email_letters SET status = 'delivered', failure_reason = NULL WHERE id = $1`,
		emailstatus.JobLetterID(jobID, 1)); err != nil {
		t.Fatal(err)
	}
	if err := sendRecorded(run(jobID, 2), ok, pool, testLogger(), letter, msg, nil); err != nil {
		t.Fatalf("rerun after a confirmation: %v", err)
	}
	if len(ok.got) != 0 {
		t.Fatalf("the letter was sent %d more times", len(ok.got))
	}
	// A new job, for example a resend by hand, is a new letter.
	if err := sendRecorded(run(uuid.NewString(), 1), ok, pool, testLogger(), letter, msg, nil); err != nil || len(ok.got) != 1 {
		t.Fatalf("a new job: %v, %d sends", err, len(ok.got))
	}
	// A clear refusal is no hand-over: the retry sends.
	refused := uuid.NewString()
	if err := sendRecorded(run(refused, 1), &receiptSender{fail: true}, pool, testLogger(), letter, msg, nil); err == nil {
		t.Fatal("the refusal was lost")
	}
	if err := sendRecorded(run(refused, 2), ok, pool, testLogger(), letter, msg, nil); err != nil || len(ok.got) != 2 {
		t.Fatalf("retry after a refusal: %v, %d sends", err, len(ok.got))
	}
}

func TestShopSubLetter_NoAnswerIsNeverRepeated(t *testing.T) {
	f := newSSubFixture(t)
	f.exec(`UPDATE shop_subscriptions SET status = 'paused', pause_reason = 'operator' WHERE id = $1`, f.sub)
	unknown := &unknownSender{}
	raw, _ := json.Marshal(shopsub.LetterPayload{Kind: shopsub.EmailKindPaused, SubscriptionID: f.sub.String(), OrgID: f.org.String(), EventID: uuid.NewString()})
	first := NewShopSubEmailHandler(ShopSubEmailOptions{HandlerOptions: HandlerOptions{Sender: unknown}, DB: f.pool,
		ShopBaseURL: "https://shop.example", LinkKey: ssubLinkKey, Now: time.Now})
	if err := first(f.ctx, raw); !worker.IsPermanent(err) {
		t.Fatalf("first run: %v, want a permanent failure", err)
	}
	if err := f.handle(f.ctx, raw); !worker.IsPermanent(err) {
		t.Fatalf("rerun: %v, want a permanent failure", err)
	}
	if unknown.calls != 1 || f.sender.count() != 0 {
		t.Fatalf("sends = %d + %d, want 1 + 0", unknown.calls, f.sender.count())
	}
}

func TestFanOutError(t *testing.T) {
	down, unknown := errors.New("connection refused"), &email.OutcomeUnknownError{Err: errors.New("timeout")}
	if worker.IsPermanent(fanOutError([]error{down, &email.RecipientError{Err: errors.New("550")}})) {
		t.Error("another address may still get the letter: retry")
	}
	if !worker.IsPermanent(fanOutError([]error{down, unknown})) {
		t.Error("a retry would mail the address that may have the letter")
	}
}

// alertLog keeps the watchdog's messages.
type alertLog struct{ msgs []string }

func (a *alertLog) Send(_ context.Context, html string) error {
	a.msgs = append(a.msgs, html)
	return nil
}

// TestLettersWaiting_AnOrderIsOneLetter: three jobs of one order are one
// letter for ops.watchdog, so a single slow mailbox alarms nobody.
func TestLettersWaiting_AnOrderIsOneLetter(t *testing.T) {
	r := newLetterRig(t, relayDown)
	r.enqueue()
	r.exec(`UPDATE worker_jobs SET attempts = 5, scheduled_at = now() + interval '1 day' WHERE payload->>'ticket_id' = ANY($1)`, r.tickets)
	log := &alertLog{}
	if err := opswatchdog.NewHandler(opswatchdog.Options{Pool: r.pool, Notifier: log, Logger: testLogger(), LetterJobTypes: []string{JobType}})(r.ctx, nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range log.msgs {
		if strings.Contains(m, "letters are waiting") {
			t.Fatalf("alert for one letter: %s", m)
		}
	}
}
