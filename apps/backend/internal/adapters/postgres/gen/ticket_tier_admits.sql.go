// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: categories whose tickets do not admit (migration 0238,
// ticket_tiers.admits and admits_changed_at)
//
// Like is_addon, the flag is read through these narrow queries instead of
// TicketTierRow, so the shared tier scanner and every query feeding it stay
// as they are.

package gen

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TierAdmitsRequiresAddonConstraint is the CHECK that only an add-on
// category may be one whose tickets do not admit.
const TierAdmitsRequiresAddonConstraint = "ticket_tiers_admits_requires_addon"

// IsTierAdmitsRequiresAddon reports whether err is a write refused by
// TierAdmitsRequiresAddonConstraint: a category that does not admit must be
// an add-on, or a cart would be left without an entry ticket.
func IsTierAdmitsRequiresAddon(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514" &&
		pgErr.ConstraintName == TierAdmitsRequiresAddonConstraint
}

const setTicketTierFlags = `-- name: SetTicketTierFlags :exec
UPDATE ticket_tiers
SET    is_addon = COALESCE($2::boolean, is_addon),
       admits   = COALESCE($3::boolean, admits),
       admits_changed_at = CASE WHEN $3::boolean IS NOT NULL AND $3::boolean <> admits
                                THEN now() ELSE admits_changed_at END,
       updated_at = now()
WHERE  id = $1 AND deleted_at IS NULL
  AND  (($2::boolean IS NOT NULL AND $2::boolean <> is_addon)
     OR ($3::boolean IS NOT NULL AND $3::boolean <> admits))`

// SetTicketTierFlags sets a category's add-on mark and whether its tickets
// admit, in one statement: nil keeps a flag, and a write that changes
// nothing writes nothing. A change of admits stamps admits_changed_at. A
// result that does not admit without being an add-on is refused by the CHECK
// (IsTierAdmitsRequiresAddon).
func (q *Queries) SetTicketTierFlags(ctx context.Context, tierID uuid.UUID, isAddon, admits *bool) error {
	if isAddon == nil && admits == nil {
		return nil
	}
	_, err := q.db.Exec(ctx, setTicketTierFlags, tierID, isAddon, admits)
	return err
}

const listNonAdmittingTierIDs = `-- name: ListNonAdmittingTierIDs :many
SELECT id FROM ticket_tiers
WHERE  id = ANY($1::uuid[]) AND NOT admits AND deleted_at IS NULL`

// ListNonAdmittingTierIDs returns which of the given categories do not admit.
func (q *Queries) ListNonAdmittingTierIDs(ctx context.Context, tierIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	if len(tierIDs) == 0 {
		return map[uuid.UUID]bool{}, nil
	}
	return q.collectAddonIDs(ctx, listNonAdmittingTierIDs, tierIDs)
}

const listNonAdmittingTierIDsBySessions = `-- name: ListNonAdmittingTierIDsBySessions :many
SELECT id FROM ticket_tiers
WHERE  session_id = ANY($1::uuid[]) AND NOT admits AND deleted_at IS NULL`

// ListNonAdmittingTierIDsBySessions returns the categories of the given
// sessions whose tickets do not admit.
func (q *Queries) ListNonAdmittingTierIDsBySessions(ctx context.Context, sessionIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	if len(sessionIDs) == 0 {
		return map[uuid.UUID]bool{}, nil
	}
	return q.collectAddonIDs(ctx, listNonAdmittingTierIDsBySessions, sessionIDs)
}

const openOrderSourceOfReservation = `-- name: OpenOrderSourceOfReservation :one
SELECT source FROM orders
WHERE  reservation_id = $1 AND status = 'pending_payment'
ORDER  BY created_at DESC
LIMIT  1`

// OpenOrderSourceOfReservation returns orders.source of the order waiting for
// payment on a hold, and false when there is none.
func (q *Queries) OpenOrderSourceOfReservation(ctx context.Context, reservationID uuid.UUID) (string, bool, error) {
	var source string
	err := q.db.QueryRow(ctx, openOrderSourceOfReservation, reservationID).Scan(&source)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return source, true, nil
}

const countActiveTierTickets = `-- name: CountActiveTierTickets :one
SELECT count(*) FROM tickets WHERE tier_id = $1 AND status = 'active'`

// CountActiveTierTickets counts the valid tickets of a category: how many
// already sold tickets a change of its admits flag affects.
func (q *Queries) CountActiveTierTickets(ctx context.Context, tierID uuid.UUID) (int64, error) {
	var n int64
	err := q.db.QueryRow(ctx, countActiveTierTickets, tierID).Scan(&n)
	return n, err
}
