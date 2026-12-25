// checkout_convert.go — atomic reservation → 'converted' transition on checkout
// completion (feature #360, PR2-04 BLOCKER).
//
// # Problem
//
// Before this fix, SellReservationSeatsTx and ConfirmCapacity had zero
// production callers on the checkout-completion path. As a result:
//
//   - Paid seats stayed in state 'held' in session_seats.
//   - capacity_held was never moved to capacity_sold in inventory_ledger.
//   - The reservation remained in state 'draft' or 'active'.
//
// The TTL worker's GetExpiredReservations query selects reservations with
// state IN ('draft', 'active') AND expires_at < now(). When the TTL elapsed,
// it released the held seats back to 'available' and decremented capacity_held
// — even though valid tickets already existed for those seats. This allowed the
// same seats to be resold while valid tickets existed.
//
// # Fix
//
// convertReservationTx performs all three operations in one transaction:
//
//  1. sellReservationSeatsTx: held → sold for each session_seat row linked to
//     the reservation. Idempotent: already-sold seats are counted but not
//     re-transitioned, so webhook replays are safe.
//  2. ConfirmCapacity: moves reservation.Quantity units from capacity_held →
//     capacity_sold in inventory_ledger.
//  3. UpdateReservationState(id, "converted"): moves the reservation out of
//     the ('draft'|'active') set polled by GetExpiredReservations.
//
// The function is idempotent: if the reservation is already 'converted' it
// returns nil immediately so replayed webhooks and retried API calls are safe.
//
// # Call sites
//
// HandleCompleteCheckout (free branch):
//
//	after CompleteFreeCheckoutSession succeeds.
//
// HandleCompleteCheckout (paid branch):
//
//	after CompleteCheckoutSession succeeds.
//
// HandlePaymentWebhook (payment.succeeded event):
//
//	after issuing tickets, before returning 200 to the provider.
//
// All three call sites treat a convertReservationTx error as non-fatal (the
// checkout/payment state is already persisted), but log it at Error so alerts
// fire and the on-call engineer can inspect the affected reservation.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// ErrReservationEnded: a completed checkout whose hold has already given its
// places back. The tickets have no places behind them; a person must look.
var ErrReservationEnded = errors.New("the hold of a completed checkout has ended, its places may be sold again")

// convertReservationInTx performs the held→sold reservation conversion within
// an already-open transaction. q must be gen.New(tx) bound to an active tx.
// Idempotent: returns nil when reservation is already in a terminal state.
// Does NOT commit or rollback — the caller manages the transaction.
//
// PR2-27 (feature #383): this function is called from within
// completeCheckoutWithPromoTx so that completion and conversion commit
// atomically, permanently closing the window described in PR2-04 where a
// convert failure after a committed checkout left the reservation 'active'
// and eligible for TTL expiry / resale.
func (h *Handler) convertReservationInTx(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) error {
	return ConvertReservationInTx(ctx, q, reservationID)
}

// ConvertReservationInTx is the exported, receiver-free form of
// convertReservationInTx. It exists so other httpserver sub-packages (the
// Bil24 compat gateway's PAY_ORDER command, feature #494) can run the
// held→sold conversion inline inside their own transaction without importing
// the parent httpserver package or constructing an hcheckout.Handler.
//
// q must be gen.New(tx) bound to an active transaction. The function neither
// commits nor rolls back. It is idempotent: a reservation already in
// 'converted' state returns nil, and so does an 'expired' or 'cancelled' one
// unless its checkout is completed and still owes tickets: that is
// ErrReservationEnded. The
// checkout.convert_reservation job then ends in worker_dead_letter, which the
// ops watchdog reports.
func ConvertReservationInTx(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) error {
	if q == nil {
		return nil
	}
	// Lock the reservation row before deciding anything. Duplicate
	// checkout.convert_reservation jobs (a retry racing the first run, the
	// inline webhook call racing the worker) used to read the state unlocked,
	// both see 'active', and both move Quantity from held to sold: the loser
	// either failed on ConfirmCapacity (held < quantity) or, with another
	// reservation still holding places on the session, confirmed that other
	// reservation's places a second time. Under the lock the second copy
	// waits, then reads 'converted' and returns as an idempotent replay.
	// Lock order matches the hold mutations (hold_mutation.go): reservation
	// row, then the sessions row (sellReservationSeatsTx), then
	// inventory_ledger (ConfirmCapacity).
	reservation, err := q.LockReservationForUpdate(ctx, reservationID)
	if err != nil {
		return fmt.Errorf("convertReservationInTx: lock reservation %s: %w", reservationID, err)
	}
	switch reservation.State {
	case "converted":
		return nil
	case "expired", "cancelled":
		// The places went back to sale. Nothing to do for a purchase that
		// ended too, but a completed checkout must never lose them quietly.
		// Ticket issuance that was given up because the money went back closes
		// the hold itself and leaves its mark.
		var paid bool
		if err := q.DB().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM checkout_sessions cs
			WHERE cs.reservation_id = $1 AND cs.state = 'completed'
			  AND NOT EXISTS (SELECT 1 FROM audit_events a WHERE a.resource_type = 'checkout_session'
			      AND a.resource_id = cs.id::text AND a.action = $2))`, reservationID, refunds.AuditIssuanceVoided).Scan(&paid); err != nil {
			return fmt.Errorf("convertReservationInTx: look for a completed checkout of reservation %s: %w", reservationID, err)
		}
		if paid {
			return fmt.Errorf("convertReservationInTx: reservation %s is %s: %w", reservationID, reservation.State, ErrReservationEnded)
		}
		return nil
	}
	sold, alreadySold, err := sellReservationSeatsTx(ctx, q, reservation.SessionID, reservationID)
	if err != nil {
		return fmt.Errorf("convertReservationInTx: sell seats for reservation %s: %w", reservationID, err)
	}
	if sold > 0 || alreadySold > 0 {
		slog.InfoContext(ctx, "convertReservationInTx: seats transitioned",
			slog.String("reservation_id", reservationID.String()),
			slog.Int("sold", sold),
			slog.Int("already_sold", alreadySold),
		)
	}
	// AB-51: reservations with linked seat/GA-unit rows reserved
	// session-level capacity (nil tier); confirm mirrors that. Row-less
	// legacy reservations mirror their original per-tier reserve.
	confirmTier := reservation.TierID
	if sold > 0 || alreadySold > 0 {
		confirmTier = nil
	}
	if _, err := q.ConfirmCapacity(ctx, reservation.SessionID, confirmTier, reservation.Quantity); err != nil {
		return fmt.Errorf("convertReservationInTx: confirm capacity for reservation %s: %w", reservationID, err)
	}
	if _, err := q.UpdateReservationState(ctx, reservationID, "converted"); err != nil {
		return fmt.Errorf("convertReservationInTx: update state to converted for reservation %s: %w", reservationID, err)
	}
	slog.InfoContext(ctx, "convertReservationInTx: reservation converted",
		slog.String("reservation_id", reservationID.String()),
		slog.String("session_id", reservation.SessionID.String()),
		slog.Int("quantity", int(reservation.Quantity)),
	)
	return nil
}

// convertReservationTx atomically transitions a reservation to 'converted'
// after checkout completion. It delegates all conversion logic to
// convertReservationInTx, which runs within the transaction opened here.
//
// Idempotent like ConvertReservationInTx, with the same ErrReservationEnded.
//
// Returns an error if any DB operation fails. Callers SHOULD log at Error
// and continue — the checkout/payment state is already persisted; a failed
// convert can be retried by re-triggering the completion path.
//
// Used by the webhook path (as an inline best-effort call after commit) and
// by ConvertReservationTx (exported for the checkout.convert_reservation worker
// job, PR2-27).
func (h *Handler) convertReservationTx(ctx context.Context, reservationID uuid.UUID) error {
	if h.reservationQueries == nil || h.inventoryQueries == nil || h.pool == nil {
		// Dependencies unavailable (e.g. unit-test server with nil queries).
		// Skip conversion silently — callers log at their own level.
		return nil
	}

	// The conversion takes its locks in the same order as every hold
	// mutation, so a deadlock should not happen; if one ever does (or a
	// serialization failure), the whole transaction is retried, as the hold
	// mutations do (retry.go).
	return retryOnSerializationFailure(ctx, holdMutationRetryAttempts, func() error {
		tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("convertReservationTx: begin tx: %w", err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck

		if err := h.convertReservationInTx(ctx, gen.New(tx), reservationID); err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("convertReservationTx: commit tx for reservation %s: %w", reservationID, err)
		}
		return nil
	})
}

// ConvertReservationTx is the exported form of convertReservationTx, for use
// by the arena-worker binary when processing checkout.convert_reservation jobs
// (PR2-27, feature #383).
func (h *Handler) ConvertReservationTx(ctx context.Context, reservationID uuid.UUID) error {
	return h.convertReservationTx(ctx, reservationID)
}
