// hold_replace.go — the gateway cart reconciled to new GA lines in ONE
// transaction (CREATE_ORDER_EXT, spec §7.7 step 3).
//
// Shrinking and extending in two transactions left the cart half-changed
// when the extension failed (the shrink was already committed), and judged
// the add-on rule after the shrink alone, so swapping one main category for
// another next to an add-on (A + wine → B + wine) was refused although the
// final cart is valid. Here the shrink comes first (the peak footprint stays
// the larger of the two carts, not their sum), then the extension, then the
// add-on rule on the final cart; any refusal rolls the whole thing back and
// leaves the hold, and the order priced from it, as they were.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// ReplaceHoldInput names the GA quantities to release (Drop) and to add
// (Add), as deltas, on one open reservation.
type ReplaceHoldInput struct {
	ReservationID uuid.UUID
	Drop          []HoldTierQuantity
	Add           []HoldTierQuantity
	TTL           time.Duration
}

// ReplaceHoldLines runs ReplaceHoldLinesTx in its own transaction, retried
// as a whole on a serialization failure like every hold mutation.
func ReplaceHoldLines(ctx context.Context, pool TxStarter, q *gen.Queries, in ReplaceHoldInput) (HoldMutationResult, error) {
	return inHoldTx(ctx, pool, q, "replace", func(txq *gen.Queries) (HoldMutationResult, error) {
		return ReplaceHoldLinesTx(ctx, txq, in)
	})
}

// ReplaceHoldLinesTx shrinks, then extends, then checks the add-on rule on
// the result, inside the caller's transaction. Lock order is the one of the
// two primitives it calls: the reservation row, then sessions, then the
// ledger. A shrink that empties the hold keeps it open when something is
// added after it; only a replacement that adds nothing cancels an emptied
// hold, as ShrinkHold does.
//
// Error contract: the union of ShrinkHoldTx and ExtendHoldTx, plus
// ErrAddonWithoutMain.
func ReplaceHoldLinesTx(ctx context.Context, txq *gen.Queries, in ReplaceHoldInput) (HoldMutationResult, error) {
	if txq == nil {
		return HoldMutationResult{}, errors.New("hcheckout: ReplaceHoldLinesTx requires queries")
	}
	if len(in.Drop) == 0 && len(in.Add) == 0 {
		return HoldMutationResult{}, ErrHoldInvalidInput
	}
	var out HoldMutationResult
	if len(in.Drop) > 0 {
		shrunk, err := ShrinkHoldTx(ctx, txq, HoldMutationInput{
			ReservationID:   in.ReservationID,
			GATiers:         in.Drop,
			deferAddonCheck: true,
			keepOpenEmpty:   len(in.Add) > 0,
		})
		if err != nil {
			return HoldMutationResult{}, err
		}
		if shrunk.Cancelled {
			return shrunk, nil
		}
		out = shrunk
	}
	if len(in.Add) > 0 {
		grown, err := ExtendHoldTx(ctx, txq, HoldMutationInput{
			ReservationID: in.ReservationID,
			GATiers:       in.Add,
			TTL:           in.TTL,
		})
		if err != nil {
			return HoldMutationResult{}, err
		}
		out = grown
	}

	// The shrink of an emptied hold left reservations.quantity as it was;
	// the extension then added to it. Write what the hold really holds.
	remaining, err := remainingHoldSizeTx(ctx, txq, in.ReservationID)
	if err != nil {
		return HoldMutationResult{}, err
	}
	if remaining > 0 && remaining != out.Reservation.Quantity {
		fixed, err := txq.UpdateReservationQuantity(ctx, in.ReservationID, remaining)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return HoldMutationResult{}, &NotMutableError{State: out.Reservation.State, Reason: "reservation closed concurrently"}
			}
			return HoldMutationResult{}, fmt.Errorf("hcheckout: write replaced reservation quantity: %w", err)
		}
		out.Reservation = fixed
	}
	if remaining > 0 {
		if err := shrunkHoldAddonsOKTx(ctx, txq, in.ReservationID); err != nil {
			return HoldMutationResult{}, err
		}
	}
	return out, nil
}
