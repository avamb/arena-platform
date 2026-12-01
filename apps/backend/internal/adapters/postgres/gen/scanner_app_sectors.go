package gen

import (
	"context"

	"github.com/google/uuid"
)

// LockScannerSectorSession begins the seating bind's session-then-version lock order.
func (q *Queries) LockScannerSectorSession(ctx context.Context, sessionID uuid.UUID) (*uuid.UUID, error) {
	var version *uuid.UUID
	if err := q.db.QueryRow(ctx, `SELECT seating_plan_version_id FROM sessions WHERE id=$1 FOR SHARE`, sessionID).Scan(&version); err != nil {
		return nil, err
	}
	return version, nil
}

func (q *Queries) LockScannerSectorGeometry(ctx context.Context, version uuid.UUID) ([]byte, error) {
	var geometry []byte
	err := q.db.QueryRow(ctx, `SELECT geometry FROM seating_plan_versions WHERE id=$1 FOR SHARE`, version).Scan(&geometry)
	return geometry, err
}

func (q *Queries) SetScannerPassSectors(ctx context.Context, passID, sessionID, version uuid.UUID, keys, seats []string) error {
	if _, err := q.db.Exec(ctx, `UPDATE scanner_pass_sessions SET sector_plan_version_id=$3, sector_keys=$4 WHERE pass_id=$1 AND session_id=$2`, passID, sessionID, version, keys); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `INSERT INTO scanner_pass_sector_seats(pass_id, session_id, seat_key) SELECT $1,$2,unnest($3::text[]) ON CONFLICT DO NOTHING`, passID, sessionID, seats)
	return err
}

func (q *Queries) ScannerPassTicketAllowed(ctx context.Context, passID *uuid.UUID, sessionID uuid.UUID, tierID *uuid.UUID, seatKey *string, ticketID uuid.UUID) (bool, error) {
	var allowed bool
	err := q.db.QueryRow(ctx, `SELECT scanner_pass_ticket_allowed($1,$2,$3,$4,$5)`, passID, sessionID, tierID, seatKey, ticketID).Scan(&allowed)
	return allowed, err
}
