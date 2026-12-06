package scannerapp

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// FreezeStagingEvent is informational. It is not a request to ACK and
// cannot be used to change the session mode.
type FreezeStagingEvent struct {
	RoundID        uuid.UUID `json:"round_id"`
	SessionID      uuid.UUID `json:"session_id"`
	SourceRevision int64     `json:"source_revision"`
	TargetEnabled  bool      `json:"target_enabled"`
	AckEligible    bool      `json:"ack_eligible"`
	State          string    `json:"state"`
}

func ReadUnverifiedFreeze(ctx context.Context, db TxDB, d Device, session uuid.UUID, now time.Time) (*FreezeStagingEvent, error) {
	if _, nested := db.(pgx.Tx); nested {
		return nil, errors.New("freeze event requires a fresh transaction")
	}
	var payload []byte
	err := inTx(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL READ COMMITTED`); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT public.scanner_get_unverified_freeze($1,$2,$3,$4,$5,$6,$7,$8)`, d.OrgID, d.ID, devicePass(d), d.UserID, session, string(d.authTokenHash), now.Add(-OrganizerSessionsPast), now).Scan(&payload)
	})
	if err != nil {
		return nil, err
	}
	if payload == nil {
		return nil, ErrSessionNotFound
	}
	var event FreezeStagingEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return nil, err
	}
	if event.RoundID == uuid.Nil || event.SessionID != session || event.SourceRevision < 0 || event.AckEligible || event.State != "staged_unverified" {
		return nil, errors.New("invalid unverified freeze event")
	}
	return &event, nil
}
