// date_still_on.go — may a late payment take the places of its date again?
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/dategone"
)

var (
	// errDateCancelled: the date or its event is cancelled or deleted.
	errDateCancelled = errors.New("hcheckout: the date is cancelled or deleted")
	// errDateOver: the date has ended.
	errDateOver = errors.New("hcheckout: the date is over")
)

// dateIsOver is the whole rule for a payment that is found after its date:
// from the end of the date on its places are not taken again, and the payment
// is refunded like one whose places are gone. A date that has begun still
// sells. Change the rule here and nowhere else.
func dateIsOver(endAt, now time.Time) bool { return !now.Before(endAt) }

// checkDateStillOnTx refuses places of a date nobody can go to, of every kind.
// The caller holds the lock of the sessions row, which a cancellation, a
// deletion and a move of the date take too. Which date is gone is the rule of
// package dategone, the event's own cancellation included.
func checkDateStillOnTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) error {
	state, err := dategone.Load(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	var endAt time.Time
	if err := tx.QueryRow(ctx, `SELECT end_at FROM sessions WHERE id = $1`, sessionID).Scan(&endAt); err != nil {
		return fmt.Errorf("read the date: %w", err)
	}
	switch {
	case state.Gone:
		return errDateCancelled
	case dateIsOver(endAt, time.Now()):
		return errDateOver
	}
	return nil
}

// lockDateStillOnTx takes the lock of the sessions row and then checks the
// date, so that a cancellation which is being written is waited for and seen.
// The caller holds the payment, the checkout, the reservation and the order;
// goods are locked after it.
func lockDateStillOnTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 FOR NO KEY UPDATE`, sessionID); err != nil {
		return fmt.Errorf("lock session: %w", err)
	}
	return checkDateStillOnTx(ctx, tx, sessionID)
}

// refuseClosedDateTx is the check of an operator who says "paid": nobody can go
// to the date any more, so neither tickets nor goods are sold, whether the hold
// still lives or not. The money can only be returned.
func refuseClosedDateTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) error {
	err := lockDateStillOnTx(ctx, tx, sessionID)
	switch {
	case errors.Is(err, errDateCancelled):
		return reviewConflict("session_closed", "the session or its event is cancelled, the payment can only be returned")
	case errors.Is(err, errDateOver):
		return reviewConflict("session_closed", "the session is over, the payment can only be returned")
	}
	return err
}
