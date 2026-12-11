// cmd_refund_price_cap_test.go — task 19: REFUND_TICKET with a refundPrice
// above what is left of the ticket's price answers -2 (invalid request),
// not the -99 of an internal failure.
package hbil24

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

type fakeRefundTicketQ struct{ row gen.TicketRow }

func (f fakeRefundTicketQ) GetTicketBySystemTicketID(context.Context, int64) (gen.TicketRow, error) {
	return f.row, nil
}

func TestRefundTicket_PriceAboveTheTicketIsInvalidRequest(t *testing.T) {
	q := fakeRefundTicketQ{row: gen.TicketRow{ID: uuid.New(), SystemTicketID: 77, Status: "active"}}
	var gotPrice *int64
	h := New(nil, nil, nil, nil, nil, nil, nil, nil, ReservationDeps{}, slog.New(slog.NewJSONHandler(io.Discard, nil))).
		WithRefundTicket(q, func(_ context.Context, in GatewayRefundInput) (GatewayRefundOutput, error) {
			gotPrice = in.RefundPrice
			return GatewayRefundOutput{}, fmt.Errorf("%w: 3000 asked, 2500 left", ErrRefundPriceExceedsTicket)
		})
	resp := postJSON(t, h, `{"command":"REFUND_TICKET","ticketId":77,"refundPrice":30}`)
	if rc := mustResultCode(t, resp); rc != ResultCodeInvalidRequest {
		t.Fatalf("resultCode = %d; want %d (invalid request): %v", rc, ResultCodeInvalidRequest, resp)
	}
	if gotPrice == nil || *gotPrice != 3000 {
		t.Fatalf("refund price handed on = %v; want 3000 minor units", gotPrice)
	}
}
