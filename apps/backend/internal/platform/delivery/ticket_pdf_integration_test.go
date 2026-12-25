//go:build integration

package delivery

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/pdf"
)

func TestOrderLetter_BuyerNameWithEmojiGetsARealTicket(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	for _, buyer := range []string{"Anna 🌸", "אנה 🌸"} {
		seed, cleanup := seedOrderOfThree(ctx, t, pool)
		if _, err := pool.Exec(ctx, `UPDATE orders SET buyer_name = $1 WHERE id = $2`, buyer, seed.OrderID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE tickets SET holder_name = NULL WHERE id = ANY($1)`, seed.TicketIDs); err != nil {
			t.Fatal(err)
		}
		raw := runDeliveryWithPayload(ctx, t, pool, Payload{TicketID: seed.TicketIDs[0].String(), Locale: "en"})
		if n := len(attachmentNames(t, raw)); n != 3 {
			t.Errorf("%q: attachments = %d, want 3", buyer, n)
		}
		// Only the first seeded ticket has an EAN-13, so only it has codes.
		if pdfImageCount(storedTicketPDF(ctx, t, pool, seed.TicketIDs[0])) == 0 {
			t.Errorf("%q: stored PDF has no code image", buyer)
		}
		for _, id := range seed.TicketIDs {
			if out := storedTicketPDF(ctx, t, pool, id); isBareSheet(base64.StdEncoding.EncodeToString(out)) || len(out) < 10_000 {
				t.Errorf("%q: stored PDF is not the ticket (%d bytes)", buyer, len(out))
			}
		}
		cleanup()
	}
}

func TestOrderLetter_StoredBareSheetIsRenderedAgain(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedPresentationTicket(ctx, t, pool)
	defer cleanup()
	bare := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nBT\n(ArenaSoldOut.com Ticket) Tj\nET\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\n%%EOF\n"))
	if _, err := gen.New(pool).InsertTicketCredential(ctx, seed.TicketID, "pdf", bare); err != nil {
		t.Fatal(err)
	}
	runDeliveryWithPayload(ctx, t, pool, Payload{TicketID: seed.TicketID.String(), Locale: "en"})
	if pdfImageCount(storedTicketPDF(ctx, t, pool, seed.TicketID)) == 0 {
		t.Error("the bare sheet was not replaced")
	}
}

func TestOrderLetter_RenderErrorFailsTheJobAndStoresNothing(t *testing.T) {
	pool := presentationPool(t)
	ctx := context.Background()
	seed, cleanup := seedOrderOfThree(ctx, t, pool)
	defer cleanup()
	stubRenderer(t, func(context.Context, pdf.Ticket) ([]byte, error) { return nil, errors.New("boom") })
	smtp := newSMTPCaptureServer(t)
	q := gen.New(pool)
	h := NewHandler(HandlerOptions{TicketQueries: q, DeliveryJobQueries: q, CredentialQueries: q,
		Sender: buildSMTPSender(smtp.Addr), Logger: testLogger()})
	if err := h(ctx, mustJSON(t, Payload{TicketID: seed.TicketIDs[0].String(), Locale: "en"})); err == nil {
		t.Fatal("want a job error")
	}
	select {
	case <-smtp.Captured:
		t.Error("a letter was sent")
	default:
	}
	var stored int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_credentials WHERE ticket_id = ANY($1) AND type = 'pdf'`,
		seed.TicketIDs).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Errorf("stored pdf credentials = %d, want 0", stored)
	}
	for id, status := range jobStatuses(ctx, t, pool, seed.JobIDs) {
		if status != StatusPending {
			t.Errorf("delivery_job %s is %q, want pending for the retry", id, status)
		}
	}
}
