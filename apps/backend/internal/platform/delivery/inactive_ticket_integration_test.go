//go:build integration

// inactive_ticket_integration_test.go — a cancelled ticket gets no letter and
// no PDF, whether its own job runs or it is a sibling in an order letter.
// Same fixture and DATABASE_URL pattern as order_resend_integration_test.go.
package delivery

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func runDeliveryExpectNoLetter(ctx context.Context, t *testing.T, pool *pgxpool.Pool, p Payload) {
	t.Helper()
	smtp := newSMTPCaptureServer(t)
	queries := gen.New(pool)
	handler := NewHandler(HandlerOptions{
		TicketQueries:      queries,
		DeliveryJobQueries: queries,
		CredentialQueries:  queries,
		Sender:             buildSMTPSender(smtp.Addr),
		TicketsBaseURL:     testTicketsBaseURL,
		Logger:             testLogger(),
	})
	if err := handler(ctx, mustJSON(t, p)); err != nil {
		t.Fatalf("delivery handler: %v", err)
	}
	select {
	case raw := <-smtp.Captured:
		t.Fatalf("a letter was sent for a cancelled ticket:\n%.400s", string(raw))
	case <-time.After(1500 * time.Millisecond):
	}
}

func TestInactiveTicket_OwnJobSendsNothing(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	target := seed.TicketIDs[0]
	if _, err := pool.Exec(ctx, `DELETE FROM ticket_credentials WHERE ticket_id = $1 AND type = 'pdf'`, target); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, target); err != nil {
		t.Fatal(err)
	}
	addr := "inactive-" + seed.OrderID.String()[:8] + "@example.org"
	requeueOrder(ctx, t, gen.New(pool), seed.TicketIDs[:1], addr)

	runDeliveryExpectNoLetter(ctx, t, pool, Payload{TicketID: target.String(), Locale: "en"})

	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM delivery_jobs WHERE ticket_id = $1`, target).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "skipped" {
		t.Errorf("delivery job of a cancelled ticket = %q, want skipped", status)
	}
	var pdfs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_credentials WHERE ticket_id = $1 AND type = 'pdf'`, target).Scan(&pdfs); err != nil {
		t.Fatal(err)
	}
	if pdfs != 0 {
		t.Errorf("a PDF was made for a cancelled ticket (%d rows)", pdfs)
	}
}

func TestInactiveTicket_CancelledSiblingIsNotInTheLetter(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()

	if _, err := pool.Exec(ctx, `UPDATE delivery_jobs SET status = 'sent', sent_at = now() WHERE id = ANY($1)`, seed.JobIDs); err != nil {
		t.Fatal(err)
	}
	cancelled := seed.TicketIDs[1]
	if _, err := pool.Exec(ctx, `UPDATE tickets SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, cancelled); err != nil {
		t.Fatal(err)
	}
	addr := "sibling-" + seed.OrderID.String()[:8] + "@example.org"
	requeueOrder(ctx, t, gen.New(pool), seed.TicketIDs, addr)

	raw := runDeliveryWithPayload(ctx, t, pool, Payload{TicketID: seed.TicketIDs[2].String(), Locale: "en"})
	if names := attachmentNames(t, raw); len(names) != 2 {
		t.Fatalf("attachments = %v, want the 2 active tickets only", names)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM delivery_jobs WHERE ticket_id = $1`, cancelled).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == "sent" || status == "processing" {
		t.Errorf("the cancelled sibling's job was taken into the letter (status %q)", status)
	}
}
