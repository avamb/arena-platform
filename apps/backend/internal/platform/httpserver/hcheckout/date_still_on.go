// date_still_on.go — may a late payment take the places of its date again?
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
// deletion and a move of the date take too. Cancelling an event changes only the
// event's own status, its dates stay as they were. A draft event is only off
// sale, and an archived one is put away, which says nothing about its dates.
func checkDateStillOnTx(ctx context.Context, tx pgx.Tx, sessionID uuid.UUID) error {
	var gone bool
	var endAt time.Time
	if err := tx.QueryRow(ctx, `
		SELECT s.status = 'cancelled' OR s.deleted_at IS NOT NULL
		    OR e.status = 'cancelled' OR e.deleted_at IS NOT NULL, s.end_at
		  FROM sessions s JOIN events e ON e.id = s.event_id
		 WHERE s.id = $1`, sessionID).Scan(&gone, &endAt); err != nil {
		return fmt.Errorf("read the date: %w", err)
	}
	switch {
	case gone:
		return errDateCancelled
	case dateIsOver(endAt, time.Now()):
		return errDateOver
	}
	return nil
}
