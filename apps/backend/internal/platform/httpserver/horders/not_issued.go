package horders

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/latepayment"
)

// ticketsNotIssued tells which of the orders were paid after their date was
// cancelled: they have no tickets and never will (package dategone). The value
// is tickets_not_issued_reason of the list row and the card. A failed lookup
// flags nothing (logged): the page still renders.
func (h *Handler) ticketsNotIssued(ctx context.Context, ids ...uuid.UUID) map[uuid.UUID]*string {
	out := map[uuid.UUID]*string{}
	db := h.queries.DB()
	if db == nil || len(ids) == 0 {
		return out
	}
	rows, err := db.Query(ctx, `SELECT order_id FROM late_payments WHERE order_id = ANY($1) AND outcome = $2`,
		ids, latepayment.OutcomeOrganizerDecides)
	if err == nil {
		var found []uuid.UUID
		found, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		for _, id := range found {
			reason := latepayment.CaseDateCancelled
			out[id] = &reason
		}
	}
	if err != nil {
		h.logger.Warn("horders: lookup of orders without tickets failed", slog.Any("error", err))
	}
	return out
}
