//go:build integration

// issue_delivery_atomic_integration_test.go — task 23: a ticket that was
// issued never stays without its letter. The delivery_jobs row and the
// ticket.deliver worker job are written in the issuance transaction, so a
// failing letter enqueue rolls the issuance back and the worker's retry
// issues the tickets again, this time with exactly one letter each.
package htickets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/issuejob"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/worker"
)

// oneJobQueue is the real PGQueue limited to one job id, so the test worker
// never touches other rows of a shared test database.
type oneJobQueue struct {
	*worker.PGQueue
	pool  *pgxpool.Pool
	jobID string
}

func (q *oneJobQueue) ClaimNext(ctx context.Context, instanceID string) (*worker.Job, error) {
	var j worker.Job
	err := q.pool.QueryRow(ctx, `
		UPDATE worker_jobs
		   SET status = 'claimed', attempts = attempts + 1, claimed_at = now(),
		       claimed_by = $2, last_error = NULL
		 WHERE id = $1::uuid AND status = 'pending' AND scheduled_at <= now()
		 RETURNING id::text, job_type, payload, attempts, max_attempts`,
		q.jobID, instanceID).Scan(&j.ID, &j.Type, &j.Payload, &j.Attempts, &j.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// TestIssueTickets_FifthFailure_NextAttemptMinutesAway proves that ticket
// issuance which failed five times in a row is neither dead-lettered nor
// retried within seconds: with the production retry settings (10s doubling
// up to 10m) the sixth attempt is about 160 seconds away.
func TestIssueTickets_FifthFailure_NextAttemptMinutesAway(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	// A checkout session that does not exist: every attempt fails.
	jobID, err := worker.EnqueuePayload(ctx, pool, issuejob.JobType,
		issuejob.Payload{CheckoutSessionID: uuid.NewString()}, issuejob.MaxAttempts)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_dead_letter WHERE original_job_id = $1::uuid`, jobID)
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE id = $1::uuid`, jobID)
	}()
	// Four failures already happened; the worker runs the fifth.
	if _, err := pool.Exec(ctx, `UPDATE worker_jobs SET attempts = 4 WHERE id = $1::uuid`, jobID); err != nil {
		t.Fatalf("preset attempts: %v", err)
	}

	reg := worker.NewRegistry()
	reg.Register(issuejob.JobType, issuejob.NewHandler(issuejob.HandlerOptions{
		Queries:      gen.New(pool),
		IssueTickets: func(context.Context, gen.CheckoutSessionRow, *bool) ([]gen.TicketRow, error) { return nil, nil },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}))
	w, err := worker.New(worker.Options{
		Queue:               &oneJobQueue{PGQueue: worker.NewPGQueue(pool), pool: pool, jobID: jobID},
		Registry:            reg,
		Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		PollInterval:        20 * time.Millisecond,
		RetryBackoffJobType: issuejob.JobType,
		RetryBackoffBase:    10 * time.Second,
		RetryBackoffMax:     10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("worker.New: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	go func() { _ = w.Run(runCtx) }()
	defer func() { cancel(); _ = w.Stop() }()

	deadline := time.Now().Add(10 * time.Second)
	var (
		status   string
		attempts int
		waitSecs float64
	)
	for {
		if err := pool.QueryRow(ctx, `
			SELECT status, attempts, EXTRACT(EPOCH FROM scheduled_at - now())::float8
			  FROM worker_jobs WHERE id = $1::uuid`, jobID).Scan(&status, &attempts, &waitSecs); err != nil {
			t.Fatalf("read job: %v", err)
		}
		if attempts >= 5 && status != "claimed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fifth attempt never finished: status=%s attempts=%d", status, attempts)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status != "pending" {
		t.Fatalf("after five failures the job is %q; issuance must keep retrying (max_attempts %d)", status, issuejob.MaxAttempts)
	}
	if waitSecs < 120 || waitSecs > 200 {
		t.Errorf("sixth attempt is %.0fs away, want about 160s (minutes, not seconds)", waitSecs)
	}
}

func TestIssueTickets_LetterEnqueueFailure_RetryGivesExactlyOneLetter(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()
	q := gen.New(pool)

	var orgID, channelID, sessionID uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT sc.org_id, sc.id, s.id
		FROM   sales_channels sc
		JOIN   events e   ON e.org_id = sc.org_id
		JOIN   sessions s ON s.event_id = e.id
		JOIN   inventory_ledger il ON il.session_id = s.id AND il.tier_id IS NULL
		LIMIT  1`).Scan(&orgID, &channelID, &sessionID); err != nil {
		t.Fatalf("no seeded (org, channel, session) with GA inventory: %v", err)
	}

	reservation, err := q.InsertReservation(ctx, orgID, channelID, sessionID, nil, nil, 2, time.Now().UTC().Add(10*time.Minute))
	if err != nil {
		t.Fatalf("InsertReservation: %v", err)
	}
	defer func() { _, _ = pool.Exec(ctx, "DELETE FROM reservations WHERE id = $1", reservation.ID) }()
	if _, err := q.UpdateReservationState(ctx, reservation.ID, "active"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if _, err := q.UpdateReservationState(ctx, reservation.ID, "converted"); err != nil {
		t.Fatalf("convert: %v", err)
	}
	cs, err := q.InsertCheckoutSession(ctx, orgID, channelID, reservation.ID, nil)
	if err != nil {
		t.Fatalf("InsertCheckoutSession: %v", err)
	}
	defer func() { _, _ = pool.Exec(ctx, "DELETE FROM checkout_sessions WHERE id = $1", cs.ID) }()

	cleanupTickets := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM worker_jobs WHERE job_type = 'ticket.deliver'
			AND (payload->>'ticket_id')::uuid IN (SELECT id FROM tickets WHERE checkout_session_id = $1)`, cs.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM delivery_jobs WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)`, cs.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM barcodes WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)`, cs.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM ticket_credentials WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)`, cs.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM tickets WHERE checkout_session_id = $1`, cs.ID)
	}
	defer cleanupTickets()

	// A trigger that refuses the letter of THIS checkout's tickets only.
	fn := "t23_fail_letter_" + strings.ReplaceAll(cs.ID.String(), "-", "")
	dropTrigger := func() {
		_, _ = pool.Exec(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON delivery_jobs`, fn))
		_, _ = pool.Exec(ctx, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fn))
	}
	defer dropTrigger()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $f$
		BEGIN
			IF EXISTS (SELECT 1 FROM tickets WHERE id = NEW.ticket_id AND checkout_session_id = '%s') THEN
				RAISE EXCEPTION 'task 23: forced letter enqueue failure';
			END IF;
			RETURN NEW;
		END $f$`, fn, cs.ID)); err != nil {
		t.Fatalf("create trigger function: %v", err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(
		`CREATE TRIGGER %s BEFORE INSERT ON delivery_jobs FOR EACH ROW EXECUTE FUNCTION %s()`, fn, fn)); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	h := New(q, q, q, q, q, q, q, nil, pool, pool, nil, logger, nil, nil, nil)

	// First attempt: the letter cannot be queued, so the issuance must fail
	// and leave no ticket behind for the retry to skip over.
	if _, err := h.IssueTicketsForCheckout(ctx, cs); err == nil {
		t.Error("first attempt: IssueTicketsForCheckout succeeded although the letter could not be queued")
	}
	var after1 int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM tickets WHERE checkout_session_id = $1`, cs.ID).Scan(&after1)
	if after1 != 0 {
		t.Errorf("first attempt left %d tickets without letters; the issuance must roll back", after1)
	}

	// Outage over: the worker's retry runs the issuance again.
	dropTrigger()
	tickets, err := h.IssueTicketsForCheckout(ctx, cs)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(tickets) != 2 {
		t.Fatalf("retry returned %d tickets, want 2", len(tickets))
	}
	// A replay must not add letters either.
	if _, err := h.IssueTicketsForCheckout(ctx, cs); err != nil {
		t.Fatalf("replay: %v", err)
	}

	for _, tk := range tickets {
		var dj, wj int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM delivery_jobs WHERE ticket_id = $1`, tk.ID).Scan(&dj); err != nil {
			t.Fatalf("count delivery_jobs: %v", err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = 'ticket.deliver' AND payload->>'ticket_id' = $1`, tk.ID.String()).Scan(&wj); err != nil {
			t.Fatalf("count worker_jobs: %v", err)
		}
		if dj != 1 || wj != 1 {
			t.Errorf("ticket %s: %d delivery_jobs and %d ticket.deliver jobs, want exactly 1 and 1", tk.ID, dj, wj)
		}
	}
}
