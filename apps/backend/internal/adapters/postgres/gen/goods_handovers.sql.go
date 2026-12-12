// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: goods_handovers.sql

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type GoodsHandoverRow struct {
	TicketID uuid.UUID  `json:"ticket_id"`
	OrgID    uuid.UUID  `json:"org_id"`
	HandedAt time.Time  `json:"handed_at"`
	HandedBy *uuid.UUID `json:"handed_by"`
	Via      string     `json:"via"`
}

const markGoodsHandedOver = `-- name: MarkGoodsHandedOver :exec
INSERT INTO goods_handovers (ticket_id, org_id, handed_by, via)
VALUES ($1, $2, $3, $4)
ON CONFLICT (ticket_id) DO NOTHING`

func (q *Queries) MarkGoodsHandedOver(ctx context.Context, ticketID, orgID uuid.UUID, handedBy *uuid.UUID, via string) error {
	_, err := q.db.Exec(ctx, markGoodsHandedOver, ticketID, orgID, handedBy, via)
	return err
}

const getGoodsHandover = `-- name: GetGoodsHandover :one
SELECT ticket_id, org_id, handed_at, handed_by, via
FROM goods_handovers
WHERE ticket_id = $1`

func (q *Queries) GetGoodsHandover(ctx context.Context, ticketID uuid.UUID) (GoodsHandoverRow, error) {
	var row GoodsHandoverRow
	err := q.db.QueryRow(ctx, getGoodsHandover, ticketID).Scan(&row.TicketID, &row.OrgID, &row.HandedAt, &row.HandedBy, &row.Via)
	return row, err
}

const listGoodsHandoversBySession = `-- name: ListGoodsHandoversBySession :many
SELECT gh.ticket_id, gh.org_id, gh.handed_at, gh.handed_by, gh.via
FROM goods_handovers gh
JOIN tickets t ON t.id = gh.ticket_id
WHERE t.session_id = $1
ORDER BY gh.handed_at, gh.ticket_id`

func (q *Queries) ListGoodsHandoversBySession(ctx context.Context, sessionID uuid.UUID) ([]GoodsHandoverRow, error) {
	rows, err := q.db.Query(ctx, listGoodsHandoversBySession, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]GoodsHandoverRow, 0)
	for rows.Next() {
		var row GoodsHandoverRow
		if err := rows.Scan(&row.TicketID, &row.OrgID, &row.HandedAt, &row.HandedBy, &row.Via); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
