//go:build integration

// order_letter_integration_test.go — live-DB proof that the tickets of one
// paid order go out in ONE e-mail (all PDFs attached, one "Payment" block),
// that the sibling worker jobs skip instead of mailing again, and that a
// failed send hands every claimed delivery job back to 'pending'.
//
// Same fixture and DATABASE_URL pattern as presentation_integration_test.go:
// point it at a FRESH scratch database, never at the shared dev stand.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/emailstatus"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ticketreissue"
)

// orderLetterSeed is the presentation fixture grown to a three-ticket order.
type orderLetterSeed struct {
	presentationSeed
	TicketIDs []uuid.UUID
	JobIDs    []uuid.UUID
}

// seedOrderOfThree adds two more tickets (each with an order item and a
// pending delivery job) to the order seedPresentationTicket built, and gives
// the checkout session the money the payment block reads: 3 x 18.90 + 1.90
// service charge = 40.60 EUR... expressed in minor units below.
func seedOrderOfThree(ctx context.Context, t *testing.T, pool *pgxpool.Pool) (orderLetterSeed, func()) {
	t.Helper()
	base, baseCleanup := seedPresentationTicket(ctx, t, pool)
	out := orderLetterSeed{
		presentationSeed: base,
		TicketIDs:        []uuid.UUID{base.TicketID},
		JobIDs:           []uuid.UUID{base.DeliveryJobID},
	}

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seedOrderOfThree: %v\n  sql: %s", err, strings.TrimSpace(sql))
		}
	}

	var csID, tierID uuid.UUID
	if err := pool.QueryRow(ctx,
		`SELECT checkout_session_id, tier_id FROM tickets WHERE id = $1`, base.TicketID,
	).Scan(&csID, &tierID); err != nil {
		t.Fatalf("seedOrderOfThree: read base ticket: %v", err)
	}

	for ordinal := 2; ordinal <= 3; ordinal++ {
		tktID, djID, itemID := uuid.New(), uuid.New(), uuid.New()
		exec(`INSERT INTO tickets (id, checkout_session_id, session_id, tier_id, holder_email, order_id, ordinal)
		      VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			tktID, csID, base.SessionID, tierID, base.RecipientEmail, base.OrderID, ordinal-1)
		exec(`INSERT INTO order_items (id, order_id, ordinal, kind, tier_id, ticket_id,
		                               unit_price, discount, charge, total)
		      VALUES ($1, $2, $3, 'ticket', $4, $5, 1890, 0, 95, 1985)`,
			itemID, base.OrderID, ordinal, tierID, tktID)
		exec(`INSERT INTO delivery_jobs (id, ticket_id, recipient_email) VALUES ($1, $2, $3)`,
			djID, tktID, base.RecipientEmail)
		out.TicketIDs = append(out.TicketIDs, tktID)
		out.JobIDs = append(out.JobIDs, djID)
	}

	// 3 x 1890 subtotal + 285 service charge = 5955.
	exec(`UPDATE checkout_sessions
	         SET currency = 'EUR', subtotal = 5670, discount = 0, platform_fee = 285,
	             total = 5955, payment_provider = 'stripe'
	       WHERE id = $1`, csID)
	exec(`UPDATE orders SET paid_at = now() WHERE id = $1`, base.OrderID)

	cleanup := func() {
		for _, id := range out.TicketIDs[1:] {
			for _, sql := range []string{
				`DELETE FROM worker_jobs WHERE payload->>'ticket_id' = $1`,
				`DELETE FROM ticket_credentials WHERE ticket_id = $1::uuid`,
				`DELETE FROM delivery_jobs WHERE ticket_id = $1::uuid`,
				`DELETE FROM order_items WHERE ticket_id = $1::uuid`,
				`DELETE FROM tickets WHERE id = $1::uuid`,
			} {
				if _, err := pool.Exec(ctx, sql, id.String()); err != nil {
					t.Logf("seedOrderOfThree cleanup: %s: %v", sql, err)
				}
			}
		}
		baseCleanup()
	}
	return out, cleanup
}

// attachmentNames returns the filenames of every attachment of a captured
// SMTP message, in order.
func attachmentNames(t *testing.T, raw string) []string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("parse captured message: %v", err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("parse Content-Type: %v", err)
	}
	var names []string
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		if part.FileName() != "" {
			names = append(names, part.FileName())
		}
		_, _ = io.Copy(io.Discard, part)
	}
	return names
}

func jobStatuses(ctx context.Context, t *testing.T, pool *pgxpool.Pool, ids []uuid.UUID) map[uuid.UUID]string {
	t.Helper()
	out := map[uuid.UUID]string{}
	for _, id := range ids {
		var s string
		if err := pool.QueryRow(ctx, `SELECT status FROM delivery_jobs WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatalf("read delivery job %s: %v", id, err)
		}
		out[id] = s
	}
	return out
}

// TestOrderLetter_OneEmailCarriesEveryTicketAndThePayment: the worker job of
// the first ticket sends ONE message with three PDFs and the payment block;
// the other two worker jobs find nothing to claim and send nothing.
func TestOrderLetter_OneEmailCarriesEveryTicketAndThePayment(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	smtp := newSMTPCaptureServer(t)
	queries := gen.New(pool)
	handler := NewHandler(HandlerOptions{
		TicketQueries:      queries,
		DeliveryJobQueries: queries,
		CredentialQueries:  queries,
		Sender:             buildSMTPSender(smtp.Addr),
		Logger:             testLogger(),
	})

	// The middle ticket's worker job runs first: whichever job starts first
	// owns the letter, the position in the order does not matter.
	if err := handler(ctx, mustJSON(t, Payload{TicketID: seed.TicketIDs[1].String(), Locale: "en"})); err != nil {
		t.Fatalf("first worker job: %v", err)
	}
	var raw string
	select {
	case b := <-smtp.Captured:
		raw = string(b)
	case <-time.After(10 * time.Second):
		t.Fatal("no message captured within 10s")
	}

	if names := attachmentNames(t, raw); len(names) != 3 {
		t.Fatalf("attachments = %v, want one PDF per ticket (3)", names)
	}

	body := emailTextBody(t, raw)
	for label, want := range map[string]string{
		"order number": fmt.Sprintf("%d", seed.OrderSystemID),
		"total":        "59.55 EUR",
		"subtotal":     "56.70 EUR",
		"service fee":  "2.85 EUR",
		"event":        seed.EventName,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("e-mail body lacks the %s %q\n--- body ---\n%s", label, want, body)
		}
	}
	for _, id := range seed.TicketIDs {
		if strings.Contains(body, id.String()) {
			t.Errorf("e-mail body leaks the ticket UUID %s", id)
		}
	}

	// Every job of the letter is 'sent' now.
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusSent {
			t.Errorf("delivery_job %s is %q, want %q", id, status, StatusSent)
		}
	}

	// The other worker jobs skip: nil error, and a second message would need a
	// second SMTP session, which the capture server refuses (the handler would
	// then return an error).
	for _, i := range []int{0, 2} {
		if err := handler(ctx, mustJSON(t, Payload{TicketID: seed.TicketIDs[i].String(), Locale: "en"})); err != nil {
			t.Errorf("worker job of ticket %d must skip silently, got: %v", i, err)
		}
	}
	select {
	case <-smtp.Captured:
		t.Error("a second e-mail was sent for the same order")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestOrderLetter_ResendOfOneTicketIsASingleTicketLetter: a resend requeues
// one ticket; its letter carries that ticket only and no payment block.
func TestOrderLetter_ResendOfOneTicketIsASingleTicketLetter(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	// The first send already happened: all three jobs are terminal.
	if _, err := pool.Exec(ctx,
		`UPDATE delivery_jobs SET status = 'sent', sent_at = now() WHERE id = ANY($1)`, seed.JobIDs,
	); err != nil {
		t.Fatalf("mark sent: %v", err)
	}
	// Resend of ticket 2 only.
	if _, err := gen.New(pool).RequeueDeliveryJob(ctx, seed.TicketIDs[1], nil); err != nil {
		t.Fatalf("requeue: %v", err)
	}

	raw := runDeliveryWithPayload(ctx, t, pool, Payload{TicketID: seed.TicketIDs[1].String(), Locale: "en"})
	if names := attachmentNames(t, raw); len(names) != 1 {
		t.Fatalf("attachments = %v, want exactly the resent ticket", names)
	}
	body := emailTextBody(t, raw)
	if strings.Contains(body, "59.55 EUR") {
		t.Errorf("a one-ticket resend printed the whole order's total\n--- body ---\n%s", body)
	}
	statuses := jobStatuses(ctx, t, pool, seed.JobIDs)
	if statuses[seed.JobIDs[1]] != StatusSent {
		t.Errorf("resent job is %q, want sent", statuses[seed.JobIDs[1]])
	}
}

type failingSender struct{ calls int }

func (f *failingSender) Send(context.Context, email.Message) error {
	f.calls++
	return errors.New("smtp: 554 rejected")
}

// TestOrderLetter_FailedSendReleasesEveryJob: nothing was delivered, so all
// three claimed jobs are 'pending' again and the retry sends the whole letter.
func TestOrderLetter_FailedSendReleasesEveryJob(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	queries := gen.New(pool)
	sender := &failingSender{}
	handler := NewHandler(HandlerOptions{
		TicketQueries:      queries,
		DeliveryJobQueries: queries,
		CredentialQueries:  queries,
		Sender:             sender,
		Logger:             testLogger(),
	})
	if err := handler(ctx, mustJSON(t, Payload{TicketID: seed.TicketIDs[0].String(), Locale: "en"})); err == nil {
		t.Fatal("handler must return the send error so the worker retries")
	}
	if sender.calls != 1 {
		t.Fatalf("send calls = %d, want 1", sender.calls)
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusPending {
			t.Errorf("delivery_job %s is %q after a failed send, want %q", id, status, StatusPending)
		}
	}

	// The retry now succeeds with one message for the whole order.
	raw := runDeliveryWithPayload(ctx, t, pool, Payload{TicketID: seed.TicketIDs[0].String(), Locale: "en"})
	if names := attachmentNames(t, raw); len(names) != 3 {
		t.Fatalf("retry attachments = %v, want 3", names)
	}
}

func TestOrderLetter_RetryOfClaimedGroup(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	queries := gen.New(pool)
	claimed, err := queries.ClaimPendingDeliveryJobsForOrder(ctx, seed.TicketIDs[0])
	if err != nil || len(claimed) != len(seed.JobIDs) {
		t.Fatalf("initial claim: %d rows, %v", len(claimed), err)
	}
	raw := runDeliveryWithPayload(ctx, t, pool, Payload{TicketID: seed.TicketIDs[1].String(), Locale: "en"})
	if names := attachmentNames(t, raw); len(names) != len(seed.JobIDs) {
		t.Fatalf("attachments = %v, want one per ticket", names)
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusSent {
			t.Errorf("delivery job %s: %s, want sent", id, status)
		}
	}
}

type heldSender struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

type letterQueryTracer map[uint32][]string

func (tracer letterQueryTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	pid := conn.PgConn().PID()
	tracer[pid] = append(tracer[pid], data.SQL)
	return ctx
}

func (letterQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func limitedLetterPool(t *testing.T, ctx context.Context, pool *pgxpool.Pool, maxConns int32, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.MaxConns = maxConns
	cfg.MinConns = 0
	cfg.MinIdleConns = 0
	cfg.ConnConfig.Tracer = tracer
	smallPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(smallPool.Close)
	return smallPool
}

func TestOrderLetter_LockConnectionOnlyRunsLockCommands(t *testing.T) {
	pool := presentationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seed, cleanup := seedOrderOfThree(context.Background(), t, pool)
	defer cleanup()

	tracer := make(letterQueryTracer)
	q := gen.New(limitedLetterPool(t, ctx, pool, 2, tracer))
	handler := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, Sender: &receiptSender{}, Logger: testLogger()})
	if err := handler(ctx, mustJSON(t, Payload{TicketID: seed.TicketID.String(), Locale: "en"})); err != nil {
		t.Fatal(err)
	}
	const lock = "SELECT pg_advisory_lock($1)"
	const unlock = "SELECT pg_advisory_unlock($1)"
	for _, queries := range tracer {
		holding := false
		for _, sql := range queries {
			switch {
			case sql == lock:
				holding = true
			case sql == unlock && holding:
				return
			case holding:
				t.Fatalf("unexpected query while holding the lock: %s", sql)
			}
		}
	}
	t.Fatal("expected lock and unlock on the same connection")
}

func TestOrderLetter_SingleConnectionReturnsForRetry(t *testing.T) {
	pool := presentationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seed, cleanup := seedOrderOfThree(context.Background(), t, pool)
	defer cleanup()

	q := gen.New(limitedLetterPool(t, ctx, pool, 1, nil))
	sender := &receiptSender{}
	handler := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, Sender: sender, Logger: testLogger()})
	if err := handler(ctx, mustJSON(t, Payload{TicketID: seed.TicketID.String(), Locale: "en"})); err == nil || ctx.Err() != nil {
		t.Fatalf("handler error = %v, context error = %v, want immediate retry", err, ctx.Err())
	}
	if len(sender.got) != 0 {
		t.Fatal("unexpected send")
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusPending {
			t.Errorf("delivery job %s: %s, want pending", id, status)
		}
	}
}

func (s *heldSender) Send(ctx context.Context, _ email.Message) error {
	if s.calls.Add(1) == 1 {
		close(s.started)
	}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestOrderLetter_ConcurrentWorkersShareHandoff(t *testing.T) {
	pool := presentationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	seed, cleanup := seedOrderOfThree(context.Background(), t, pool)
	defer cleanup()

	sender := &heldSender{started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(sender.release) })
	defer release()
	q := gen.New(limitedLetterPool(t, ctx, pool, 2, nil))
	handler := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, Sender: sender, Logger: testLogger()})
	first, second := make(chan error, 1), make(chan error, 1)
	a := mustJSON(t, Payload{TicketID: seed.TicketIDs[0].String(), Locale: "en"})
	b := mustJSON(t, Payload{TicketID: seed.TicketIDs[1].String(), Locale: "en"})
	go func() { first <- handler(ctx, a) }()
	select {
	case <-sender.started:
	case err := <-first:
		t.Fatalf("first worker ended before the handoff: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() { second <- handler(ctx, b) }()
	select {
	case err := <-second:
		t.Fatalf("sibling finished while the handoff was still active: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	for _, result := range []chan error{first, second} {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	if count := sender.calls.Load(); count != 1 {
		t.Fatalf("send count = %d, want 1", count)
	}
}

func TestOrderLetter_RecordedHandoffIsSettledWithoutResending(t *testing.T) {
	testRecordedHandoff(t, true, 0)
}

func TestOrderLetter_UnconfirmedHandoffIsSentAgain(t *testing.T) {
	testRecordedHandoff(t, false, 1)
}

type confirmingErrorSender struct {
	pool  *pgxpool.Pool
	err   error
	calls int
}

func (s *confirmingErrorSender) Send(ctx context.Context, msg email.Message) error {
	s.calls++
	id, err := uuid.Parse(strings.TrimPrefix(msg.TrackingID, emailstatus.TrackingPrefix))
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, "UPDATE email_letters SET status = 'delivered' WHERE id = $1", id); err != nil {
		return err
	}
	return s.err
}

func TestOrderLetter_ConfirmationDuringSendErrorSettlesJobs(t *testing.T) {
	pool := presentationPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	seed, cleanup := seedOrderOfThree(context.Background(), t, pool)
	defer cleanup()

	q := gen.New(pool)
	sender := &confirmingErrorSender{pool: pool, err: errors.New("relay reply unavailable")}
	handler := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, Sender: sender, Logger: testLogger()})
	body := mustJSON(t, Payload{TicketID: seed.TicketID.String(), Locale: "en"})
	if err := handler(ctx, body); err != nil {
		t.Errorf("handler returned %v for a confirmed letter", err)
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusSent {
			t.Errorf("delivery job %s: %s, want sent", id, status)
		}
	}
	if err := handler(ctx, body); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 1 {
		t.Fatalf("send count = %d, want 1", sender.calls)
	}
}

func TestOrderLetter_RecoveryAppliesReissueOnce(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()
	reissueID := uuid.New()
	orgID := seedOrgID(ctx, t, pool, seed.OrderID)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		exec("DELETE FROM ticket_reissue_items WHERE reissue_id = $1", reissueID)
		exec("DELETE FROM ticket_reissues WHERE id = $1", reissueID)
	}()
	exec(`INSERT INTO ticket_reissues (id, org_id, order_id, new_email, reason, actor_type, idempotency_key, request_fingerprint)
		VALUES ($1, $2, $3, $4, 'sent_to_wrong_address', 'system', $5, 'test')`,
		reissueID, orgID, seed.OrderID, seed.RecipientEmail, reissueID.String())
	exec(`INSERT INTO ticket_reissue_items (reissue_id, old_ticket_id, new_ticket_id, new_barcode)
		VALUES ($1, $2, $3, 'test')`, reissueID, seed.TicketIDs[2], seed.TicketIDs[1])
	exec("UPDATE orders SET buyer_email = 'previous@example.com' WHERE id = $1", seed.OrderID)

	q := gen.New(pool)
	if _, err := q.ClaimPendingDeliveryJobsForOrder(ctx, seed.TicketID); err != nil {
		t.Fatal(err)
	}
	letterID, err := emailstatus.Begin(ctx, pool, emailstatus.NewLetter{
		OrgID: orgID, OrderID: &seed.OrderID, Kind: emailstatus.KindTicket,
		Recipient: seed.RecipientEmail, DeliveryJobIDs: seed.JobIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := emailstatus.Accepted(ctx, pool, letterID, "", seed.JobIDs); err != nil {
		t.Fatal(err)
	}
	sender := &receiptSender{}
	handler := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, Sender: sender, Logger: testLogger()})
	body := mustJSON(t, Payload{TicketID: seed.TicketID.String(), Locale: "en"})
	if err := handler(ctx, body); err != nil {
		t.Fatal(err)
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusSent {
			t.Errorf("delivery job %s: %s, want sent", id, status)
		}
	}
	// Replay settlement with the journal committed and the jobs still in progress.
	exec("UPDATE delivery_jobs SET status = 'processing' WHERE id = ANY($1)", seed.JobIDs)
	if err := handler(ctx, body); err != nil {
		t.Fatal(err)
	}
	var state, buyerEmail string
	if err := pool.QueryRow(ctx, `SELECT r.state, o.buyer_email FROM ticket_reissues r
		JOIN orders o ON o.id = r.order_id WHERE r.id = $1`, reissueID).Scan(&state, &buyerEmail); err != nil {
		t.Fatal(err)
	}
	if state != ticketreissue.StateApplied || buyerEmail != seed.RecipientEmail {
		t.Errorf("reissue = %q, buyer e-mail = %q, want applied and %q", state, buyerEmail, seed.RecipientEmail)
	}
	var events int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM order_events WHERE order_id = $1 AND type = $2",
		seed.OrderID, ticketreissue.AppliedOrderEventType).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 || len(sender.got) != 0 {
		t.Fatalf("applied events = %d, sends = %d, want 1 event and 0 sends", events, len(sender.got))
	}
}

func testRecordedHandoff(t *testing.T, confirmed bool, wantSends int) {
	t.Helper()
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	q := gen.New(pool)
	if _, err := q.ClaimPendingDeliveryJobsForOrder(ctx, seed.TicketID); err != nil {
		t.Fatal(err)
	}
	letterID, err := emailstatus.Begin(ctx, pool, emailstatus.NewLetter{
		OrgID: seedOrgID(ctx, t, pool, seed.OrderID), OrderID: &seed.OrderID,
		Kind: emailstatus.KindTicket, Recipient: seed.RecipientEmail, DeliveryJobIDs: seed.JobIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if confirmed {
		if err := emailstatus.Accepted(ctx, pool, letterID, "", seed.JobIDs); err != nil {
			t.Fatal(err)
		}
	}
	sender := &receiptSender{}
	handler := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, Sender: sender, Logger: testLogger()})
	body := mustJSON(t, Payload{TicketID: seed.TicketIDs[1].String(), Locale: "en"})
	if err := handler(ctx, body); err != nil {
		t.Fatal(err)
	}
	if err := handler(ctx, body); err != nil {
		t.Fatal(err)
	}
	if count := len(sender.got); count != wantSends {
		t.Fatalf("send count = %d, want %d", count, wantSends)
	}
	if wantSends > 0 && len(sender.got[0].Attachments) != len(seed.JobIDs) {
		t.Fatalf("attachment count = %d, want %d", len(sender.got[0].Attachments), len(seed.JobIDs))
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusSent {
			t.Errorf("delivery job %s: %s, want sent", id, status)
		}
	}
}

func TestOrderLetter_DisconnectAfterDataReleasesEveryJob(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	smtp := newSMTPCaptureServerWithReply(t, "")
	q := gen.New(pool)
	handler := NewHandler(HandlerOptions{
		TicketQueries: q, DeliveryJobQueries: q, Sender: buildSMTPSender(smtp.Addr), Logger: testLogger(),
	})
	payload := Payload{TicketID: seed.TicketID.String(), Locale: "en"}
	if err := handler(ctx, mustJSON(t, payload)); err == nil {
		t.Fatal("expected the missing SMTP reply to trigger a retry")
	}
	select {
	case <-smtp.Captured:
	default:
		t.Fatal("SMTP server did not receive the completed message")
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusPending {
			t.Fatalf("delivery job %s: %s, want pending", id, status)
		}
	}
	raw := runDeliveryWithPayload(ctx, t, pool, payload)
	if count := len(attachmentNames(t, raw)); count != len(seed.JobIDs) {
		t.Fatalf("attachment count = %d, want %d", count, len(seed.JobIDs))
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusSent {
			t.Errorf("delivery job %s: %s, want sent", id, status)
		}
	}
}
