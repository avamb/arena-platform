package hcheckout

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// ErrHoldExpiryContended lets a sweep roll back and revisit the hold later.
var ErrHoldExpiryContended = errors.New("hold changed or is locked during expiry")

// LockHoldForExpiryTx locks the existing checkouts in ID order, then the
// reservation. Token-based hold mutations can already own the reservation
// while extending or closing a checkout, so the reservation lock cannot wait.
// If the caller also changes payment attempts, it must lock them first.
func LockHoldForExpiryTx(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) (gen.HoldCheckoutRow, []gen.LockedCheckoutOfHold, error) {
	checkouts, err := q.LockCheckoutSessionsOfReservation(ctx, reservationID)
	if err != nil {
		return gen.HoldCheckoutRow{}, nil, fmt.Errorf("lock checkout sessions: %w", err)
	}
	hold, err := q.LockHoldAfterCheckout(ctx, reservationID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return gen.HoldCheckoutRow{}, nil, ErrHoldExpiryContended
		}
		return gen.HoldCheckoutRow{}, nil, fmt.Errorf("lock reservation: %w", err)
	}

	// A checkout may have committed between the first query's snapshot and
	// the reservation lock. Its FK now prevents any further attachments.
	// Revisit the hold rather than locking an additional checkout out of order.
	ids := make([]uuid.UUID, 0, len(checkouts))
	for _, checkout := range checkouts {
		ids = append(ids, checkout.ID)
	}
	var added bool
	err = q.DB().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM checkout_sessions
			WHERE reservation_id = $1 AND NOT (id = ANY($2::uuid[]))
		)`, reservationID, ids).Scan(&added)
	if err != nil {
		return gen.HoldCheckoutRow{}, nil, fmt.Errorf("recheck checkout sessions: %w", err)
	}
	if added {
		return gen.HoldCheckoutRow{}, nil, ErrHoldExpiryContended
	}
	return hold, checkouts, nil
}
