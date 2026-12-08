//go:build integration

// A cancelled ticket must never be re-sent: the admin resend answers 409 and
// enqueues neither a delivery_jobs reset nor a worker job. An active ticket
// still answers 202.
package htickets

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery"
)

func TestAdminResendTicketDeliveryIntegration_InactiveTicketRefused(t *testing.T) {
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
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("pool.Ping: %v", err)
	}
	q := gen.New(pool)

	var orgID, channelID, sessionID uuid.UUID
	if err := pool.QueryRow(ctx, `
		SELECT sc.org_id, sc.id, s.id
		FROM   sales_channels sc
		JOIN   events e   ON e.org_id = sc.org_id
		JOIN   sessions s ON s.event_id = e.id
		JOIN   inventory_ledger il ON il.session_id = s.id AND il.tier_id IS NULL
		LIMIT  1`).Scan(&orgID, &channelID, &sessionID); err != nil {
		t.Fatalf("no seeded (org, channel, session): %v", err)
	}
	reservation, err := q.InsertReservation(ctx, orgID, channelID, sessionID, nil, nil, 1, time.Now().UTC().Add(10*time.Minute))
	if err != nil {
		t.Fatalf("InsertReservation: %v", err)
	}
	defer func() { _, _ = pool.Exec(ctx, "DELETE FROM reservations WHERE id = $1", reservation.ID) }()
	for _, st := range []string{"active", "converted"} {
		if reservation, err = q.UpdateReservationState(ctx, reservation.ID, st); err != nil {
			t.Fatalf("UpdateReservationState(%s): %v", st, err)
		}
	}
	cs, err := q.InsertCheckoutSession(ctx, orgID, channelID, reservation.ID, nil)
	if err != nil {
		t.Fatalf("InsertCheckoutSession: %v", err)
	}
	defer func() { _, _ = pool.Exec(ctx, "DELETE FROM checkout_sessions WHERE id = $1", cs.ID) }()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h := New(q, q, q, q, q, q, q, nil, pool, pool, nil, logger, nil, nil, nil).
		WithRowOrgAccess(func(http.ResponseWriter, *http.Request, uuid.UUID, bool, string, string) bool { return true })
	tickets, err := h.IssueTicketsForCheckout(ctx, cs)
	if err != nil || len(tickets) != 1 {
		t.Fatalf("IssueTicketsForCheckout: %v (n=%d)", err, len(tickets))
	}
	ticket := tickets[0]
	defer func() {
		_, _ = pool.Exec(ctx, "DELETE FROM worker_jobs WHERE job_type = $1 AND payload->>'ticket_id' = $2",
			delivery.JobType, ticket.ID.String())
		_, _ = pool.Exec(ctx, "DELETE FROM delivery_jobs WHERE ticket_id = $1", ticket.ID)
		_, _ = pool.Exec(ctx, "DELETE FROM barcodes WHERE ticket_id = $1", ticket.ID)
		_, _ = pool.Exec(ctx, "DELETE FROM ticket_credentials WHERE ticket_id = $1", ticket.ID)
		_, _ = pool.Exec(ctx, "DELETE FROM tickets WHERE id = $1", ticket.ID)
	}()
	dj, err := q.InsertDeliveryJob(ctx, ticket.ID, ticket.HolderEmail)
	if err != nil {
		t.Fatalf("InsertDeliveryJob: %v", err)
	}
	if _, err = q.UpdateDeliveryJobStatus(ctx, dj.ID, "sent", nil); err != nil {
		t.Fatalf("UpdateDeliveryJobStatus: %v", err)
	}

	resend := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/admin/tickets/"+ticket.ID.String()+"/delivery/resend", nil)
		r.Header.Set("X-Admin-Reason", "integration: inactive ticket must not be re-sent")
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", ticket.ID.String())
		h.HandleAdminResendTicketDelivery(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx)))
		return w
	}
	workerJobs := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'ticket_id' = $2`,
			delivery.JobType, ticket.ID.String()).Scan(&n); err != nil {
			t.Fatalf("count worker_jobs: %v", err)
		}
		return n
	}

	jobsBefore := workerJobs() // issuance itself queued the first letter
	if _, err := pool.Exec(ctx, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, ticket.ID); err != nil {
		t.Fatalf("cancel ticket: %v", err)
	}
	w := resend()
	if w.Code != http.StatusConflict {
		t.Fatalf("resend of a cancelled ticket: status = %d, want 409 (body: %s)", w.Code, w.Body.String())
	}
	if n := workerJobs(); n != jobsBefore {
		t.Errorf("a refused resend queued a worker job (%d -> %d)", jobsBefore, n)
	}
	after, err := q.GetDeliveryJobByTicketID(ctx, ticket.ID)
	if err != nil || after.Status != "sent" {
		t.Errorf("delivery job of a cancelled ticket must stay untouched: status=%q err=%v", after.Status, err)
	}

	// An active ticket still goes through.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET status = 'active', cancelled_at = NULL WHERE id = $1`, ticket.ID); err != nil {
		t.Fatalf("reactivate ticket: %v", err)
	}
	if w := resend(); w.Code != http.StatusAccepted {
		t.Fatalf("resend of an active ticket: status = %d, want 202 (body: %s)", w.Code, w.Body.String())
	}
}
