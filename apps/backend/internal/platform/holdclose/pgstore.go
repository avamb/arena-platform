package holdclose

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/txretry"
)

// ActorHoldClose is the order_events actor of an order this job expired.
const ActorHoldClose = "system:" + JobType

// PGStore is the production Store.
type PGStore struct {
	pool *pgxpool.Pool
	q    *gen.Queries
}

// NewPGStore builds a PGStore on pool.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool, q: gen.New(pool)}
}

// ListCandidates implements Store.
func (s *PGStore) ListCandidates(ctx context.Context, providers []string, staleBefore time.Time, limit int32) ([]gen.HoldCloseCandidate, error) {
	return s.q.ListHoldCloseCandidates(ctx, providers, staleBefore, limit)
}

// Claim implements Store.
func (s *PGStore) Claim(ctx context.Context, reservationID uuid.UUID, staleBefore time.Time) (time.Time, time.Time, bool, error) {
	mark, expiresAt, err := s.q.ClaimHoldForClose(ctx, reservationID, staleBefore)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, time.Time{}, false, err
	}
	return mark, expiresAt, true, nil
}

// ClearMark implements Store.
func (s *PGStore) ClearMark(ctx context.Context, reservationID uuid.UUID, mark time.Time) error {
	return s.q.ClearHoldCloseMark(ctx, reservationID, mark)
}

// OpenIntents implements Store.
func (s *PGStore) OpenIntents(ctx context.Context, reservationID uuid.UUID, providers []string) ([]gen.OpenPageIntent, error) {
	return s.q.ListOpenPageIntents(ctx, reservationID, providers)
}

// Release implements Store: step 5 of section 5.2 in one transaction,
// retried whole on 40P01/40001. Lock payment attempts, checkouts and the
// reservation in that order, as the payment paths do. Then lock the pending
// orders and (ExpireHoldForOrderTx) sessions, seats and inventory_ledger.
//
// Under the reservation lock it refuses (released=false, the mark cleared,
// the hold tried again on the next pass) when the hold has an open payment
// attempt that is not in intentIDs: a page recorded after OpenIntents was
// read is open at the provider and must be closed first. It refuses the same
// way when a checkout of the hold is in manual_review or a payment attempt of
// it succeeded: those seats belong to a payment (paymentOwnsHold).
func (s *PGStore) Release(ctx context.Context, reservationID uuid.UUID, mark time.Time, intentIDs []uuid.UUID) (bool, error) {
	var released bool
	err := txretry.Do(ctx, txretry.DefaultAttempts, func() error {
		var err error
		released, err = s.releaseOnce(ctx, reservationID, mark, intentIDs)
		return err
	})
	return released, err
}

func (s *PGStore) releaseOnce(ctx context.Context, reservationID uuid.UUID, mark time.Time, intentIDs []uuid.UUID) (bool, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("holdclose: begin release: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	txq := gen.New(tx)
	locked, err := txq.LockPaymentAttemptsOfReservation(ctx, reservationID)
	if err != nil {
		return false, fmt.Errorf("holdclose: lock payment attempts: %w", err)
	}

	hold, checkouts, err := hcheckout.LockHoldForExpiryTx(ctx, txq, reservationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, hcheckout.ErrHoldExpiryContended) {
			return false, nil
		}
		return false, fmt.Errorf("holdclose: lock checkout and reservation: %w", err)
	}
	if (hold.State != "draft" && hold.State != "active") || hold.ClosingStartedAt == nil || !hold.ClosingStartedAt.Equal(mark) {
		// Converted, cancelled, or the claim was taken back: not ours.
		return false, tx.Commit(ctx)
	}

	orderIDs, err := txq.LockPendingOrdersOfReservation(ctx, reservationID)
	if err != nil {
		return false, fmt.Errorf("holdclose: lock orders: %w", err)
	}
	// A checkout parked for an operator (manual_review) or a payment that
	// succeeded owns these seats: they are never released here. The claim is
	// taken back; the operator or the payment webhook decides.
	paid, err := paymentOwnsHold(ctx, tx, reservationID, checkouts)
	if err != nil {
		return false, err
	}
	if paid {
		if err := txq.ClearHoldCloseMark(ctx, reservationID, mark); err != nil {
			return false, fmt.Errorf("holdclose: clear mark: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("holdclose: commit cleared mark: %w", err)
		}
		return false, nil
	}
	// Page recording locks the reservation. Recheck for attempts inserted
	// before we got that lock without acquiring any more intent locks.
	open, err := txq.ListOpenAttemptIDsOfReservation(ctx, reservationID)
	if err != nil {
		return false, fmt.Errorf("holdclose: read open payment attempts: %w", err)
	}
	closed := make(map[uuid.UUID]struct{}, len(intentIDs))
	for _, id := range intentIDs {
		if slices.Contains(locked, id) {
			closed[id] = struct{}{}
		}
	}
	for _, id := range open {
		if _, ok := closed[id]; !ok {
			// A page recorded after the close began: take the claim back,
			// the next pass closes it with the others.
			if err := txq.ClearHoldCloseMark(ctx, reservationID, mark); err != nil {
				return false, fmt.Errorf("holdclose: clear mark: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return false, fmt.Errorf("holdclose: commit cleared mark: %w", err)
			}
			return false, nil
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE payment_intents
		SET    state           = 'failed',
		       failed_at       = now(),
		       updated_at      = now(),
		       failure_code    = $2,
		       failure_message = 'the payment page was closed when the seat hold expired'
		WHERE  id = ANY($1::uuid[])
		  AND  state IN ('created', 'requires_action')`,
		open, FailureCodeSessionExpired); err != nil {
		return false, fmt.Errorf("holdclose: fail payment attempts: %w", err)
	}
	// Exclude only the attempts whose pages the provider confirmed closed.
	// Any other live or accepted payment still owns the stock.
	shopPayment, err := shop.LinkedHoldPaymentOwnsStock(ctx, txq, reservationID)
	if err != nil {
		return false, err
	}
	if shopPayment {
		if err := txq.ClearHoldCloseMark(ctx, reservationID, mark); err != nil {
			return false, fmt.Errorf("holdclose: clear mark: %w", err)
		}
		return false, tx.Commit(ctx)
	}

	now := time.Now().UTC()
	for _, id := range orderIDs {
		if _, _, err := ordering.ExpireIfStillPending(ctx, txq, ordering.ExpireIfStillPendingInput{
			OrderID: id, Actor: ActorHoldClose, Now: now,
		}); err != nil {
			return false, err
		}
	}

	for _, c := range checkouts {
		if c.State == "completed" || c.State == "abandoned" || c.State == "expired" {
			continue
		}
		if _, err := txq.ExpireCheckoutSession(ctx, c.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, fmt.Errorf("holdclose: expire checkout %s: %w", c.ID, err)
		}
	}

	if err := hcheckout.ExpireHoldForOrderTx(ctx, txq, reservationID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("holdclose: commit release: %w", err)
	}
	return true, nil
}

// paymentOwnsHold reports whether a checkout of the reservation is in
// manual_review or one of its payment attempts succeeded. A payment settled as
// a late payment (late_payments) without taking places again, of an abandoned or
// expired checkout, owns nothing. Read inside the release transaction, after the
// checkouts are locked. GetExpiredReservationsHoldAware has the same guard.
func paymentOwnsHold(ctx context.Context, tx pgx.Tx, reservationID uuid.UUID, checkouts []gen.LockedCheckoutOfHold) (bool, error) {
	for _, c := range checkouts {
		if c.State == "manual_review" {
			return true, nil
		}
	}
	var succeeded bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
		    SELECT 1
		    FROM   checkout_sessions cs
		    JOIN   payment_intents pi ON pi.checkout_session_id = cs.id
		    WHERE  cs.reservation_id = $1
		      AND  pi.state = 'succeeded'
		      AND  NOT (cs.state IN ('abandoned', 'expired')
		                AND EXISTS (SELECT 1 FROM late_payments lp
		                            WHERE lp.payment_intent_id = pi.id AND lp.outcome <> 'reacquired'))
		)`, reservationID).Scan(&succeeded); err != nil {
		return false, fmt.Errorf("holdclose: succeeded payment lookup: %w", err)
	}
	return succeeded, nil
}

var _ Store = (*PGStore)(nil)
