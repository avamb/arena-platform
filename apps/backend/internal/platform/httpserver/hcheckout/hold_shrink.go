// hold_shrink.go — W1-A5a (feature #483): the removing half of the
// mutable-hold primitives (ShrinkHold), plus RefreshHoldExpiry and
// ReacquireHold. See hold_mutation.go for the shared types, the locking
// discipline and the pricing rules.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// ─────────────────────────────────────────────────────────────────────────────
// ShrinkHold
// ─────────────────────────────────────────────────────────────────────────────

// ShrinkHold removes seats and/or GA quantity from an open reservation in
// its own transaction. See ShrinkHoldTx for semantics and error contract.
func ShrinkHold(ctx context.Context, pool TxStarter, q *gen.Queries, in HoldMutationInput) (HoldMutationResult, error) {
	return inHoldTx(ctx, pool, q, "shrink", func(txq *gen.Queries) (HoldMutationResult, error) {
		return ShrinkHoldTx(ctx, txq, in)
	})
}

// ShrinkHoldTx removes seats and/or GA quantity from an open reservation
// inside the caller's transaction.
//
// Sequence: lock the reservation → bump seat_status_version → release the
// requested seats ('held' → 'available', scoped by reservation_id, so a
// seat belonging to someone else is never touched) and the requested GA
// units → shrink the reservation_ga_items lines (dropping emptied ones) →
// return the freed session-level capacity → rewrite reservations.quantity.
//
// A reservation left holding nothing is transitioned to 'cancelled'
// (Cancelled=true in the result): a cart emptied by UN_RESERVE must not
// linger as an open hold.
//
// Requests to remove more than the reservation actually holds are clamped
// rather than rejected — UN_RESERVE is idempotent by design.
//
// Error contract: ErrHoldInvalidInput, ErrHoldNotFound, *NotMutableError.
func ShrinkHoldTx(ctx context.Context, txq *gen.Queries, in HoldMutationInput) (HoldMutationResult, error) {
	if txq == nil {
		return HoldMutationResult{}, errors.New("hcheckout: ShrinkHoldTx requires queries")
	}
	seatKeys, _, normErr := normalizeSeatKeys(in.SeatKeys)
	if normErr != nil {
		return HoldMutationResult{}, ErrHoldInvalidInput
	}
	gaLines, _, err := validateGATiers(in.GATiers)
	if err != nil {
		return HoldMutationResult{}, err
	}
	if len(seatKeys) == 0 && len(gaLines) == 0 {
		return HoldMutationResult{}, ErrHoldInvalidInput
	}

	res, err := lockOpenReservationTx(ctx, txq, in.ReservationID)
	if err != nil {
		return HoldMutationResult{}, err
	}
	// The session's admission mode is still read so a shrink against a
	// missing / soft-deleted session fails the same way every other hold
	// mutation does.
	if _, err := sessionHoldMode(ctx, txq, res.SessionID); err != nil {
		return HoldMutationResult{}, err
	}

	newVersion, err := txq.IncrementSessionSeatStatusVersion(ctx, res.SessionID)
	if err != nil {
		return HoldMutationResult{}, fmt.Errorf("hcheckout: bump seat_status_version: %w", err)
	}

	var freed []gen.SessionSeatRow
	if len(seatKeys) > 0 {
		seats, err := releaseSeatKeysTx(ctx, txq, res, seatKeys, newVersion)
		if err != nil {
			return HoldMutationResult{}, err
		}
		freed = append(freed, seats...)
	}
	if len(gaLines) > 0 {
		units, err := shrinkGALinesTx(ctx, txq, res, gaLines, newVersion)
		if err != nil {
			return HoldMutationResult{}, err
		}
		freed = append(freed, units...)
	}

	// A released GA place keeps its category: since migration 0101 the
	// category owns it, so there is nothing to un-stamp (the pre-0101
	// fungible pool needed a ResetAvailableGAPoolTierStamps sweep here).

	removed := int32(len(freed)) //nolint:gosec // bounded by the reservation's own seat count

	// Emptiness is decided by what the cart still HOLDS, not by subtracting
	// from reservations.quantity. A cart whose quantity ever ran ahead of its
	// rows — a legacy pre-AB-51 GA hold, or one left behind by a partially
	// failed mutation — would otherwise never reach zero and would linger for
	// ever as an un-shrinkable open hold that owns nothing.
	remaining, err := remainingHoldSizeTx(ctx, txq, res.ID)
	if err != nil {
		return HoldMutationResult{}, err
	}
	if remaining > 0 && !in.deferAddonCheck {
		if err := shrunkHoldAddonsOKTx(ctx, txq, res.ID); err != nil {
			return HoldMutationResult{}, err
		}
	}

	// Hand back everything the cart no longer claims. Normally that is exactly
	// the rows just freed; when quantity ran ahead of the rows the surplus goes
	// back too, so cancelling cannot leak the phantom into the ledger.
	release := res.Quantity - remaining
	if release < removed {
		release = removed
	}
	if release > 0 {
		if _, err := txq.ReleaseCapacity(ctx, res.SessionID, nil, release); err != nil {
			return HoldMutationResult{}, fmt.Errorf("hcheckout: release shrunk capacity: %w", err)
		}
	}

	// The shrink half of a replacement: the extension that follows in the
	// same transaction fills the hold again, and ReplaceHoldLinesTx writes
	// the final quantity.
	if remaining == 0 && in.keepOpenEmpty {
		return HoldMutationResult{Reservation: res, Seats: freed}, nil
	}

	// A cart emptied by UN_RESERVE is cancelled outright: everything it
	// held is already back in inventory, so an open hold would be a lie.
	if remaining == 0 {
		if err := txq.DeleteReservationGAItems(ctx, res.ID); err != nil {
			return HoldMutationResult{}, fmt.Errorf("hcheckout: clear GA lines: %w", err)
		}
		cancelled, err := txq.UpdateReservationStateGuarded(ctx, res.ID, res.State, "cancelled")
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return HoldMutationResult{}, &NotMutableError{State: res.State, Reason: "reservation closed concurrently"}
			}
			return HoldMutationResult{}, fmt.Errorf("hcheckout: cancel emptied reservation: %w", err)
		}
		if err := shop.CloseLinkedShopOrdersOfHoldTx(ctx, txq, res.ID, shop.StatusCancelled); err != nil {
			return HoldMutationResult{}, err
		}
		return HoldMutationResult{
			Reservation:  cancelled,
			Seats:        freed,
			LockedPrices: map[uuid.UUID]int64{},
			Cancelled:    true,
		}, nil
	}

	updated, err := txq.UpdateReservationQuantity(ctx, res.ID, remaining)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HoldMutationResult{}, &NotMutableError{State: res.State, Reason: "reservation closed concurrently"}
		}
		return HoldMutationResult{}, fmt.Errorf("hcheckout: shrink reservation quantity: %w", err)
	}
	updated, err = refreshExpiryTx(ctx, txq, updated, in)
	if err != nil {
		return HoldMutationResult{}, err
	}
	prices, err := LockedTierPrices(ctx, txq, res.ID)
	if err != nil {
		return HoldMutationResult{}, fmt.Errorf("hcheckout: read locked prices: %w", err)
	}
	if !in.deferAddonCheck {
		if err := releaseProductsWithoutEntryTx(ctx, txq, res.ID); err != nil {
			return HoldMutationResult{}, err
		}
	}
	return HoldMutationResult{Reservation: updated, Seats: freed, LockedPrices: prices}, nil
}

func releaseProductsWithoutEntryTx(ctx context.Context, q *gen.Queries, reservationID uuid.UUID) error {
	var hasProducts bool
	if err := q.DB().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM checkout_sessions cs JOIN shop_orders o ON o.checkout_session_id = cs.id
			WHERE cs.reservation_id = $1 AND o.origin = 'ticket_cart' AND o.status = 'pending_payment'
		)`, reservationID).Scan(&hasProducts); err != nil || !hasProducts {
		return err
	}
	tiers, err := heldTierIDsTx(ctx, q, reservationID)
	if err != nil {
		return err
	}
	nonAdmitting, err := q.ListNonAdmittingTierIDs(ctx, tiers)
	if err != nil {
		return err
	}
	for _, tier := range tiers {
		if !nonAdmitting[tier] {
			return nil
		}
	}
	return shop.CloseLinkedShopOrdersOfHoldTx(ctx, q, reservationID, shop.StatusCancelled)
}

// shrunkHoldAddonsOKTx refuses (ErrAddonWithoutMain) a shrink that leaves a
// hold with an order waiting for payment holding add-on tickets only
// (migration 0197: an add-on is sold only together with a main ticket).
//
// Without an order the rule is not applied here: the gateway site builds its
// cart one RESERVE / UN_RESERVE at a time, so a cart of add-ons only is a
// legitimate moment between two commands, and CREATE_ORDER_EXT, checkout
// start, quote and recover judge the whole cart before an order exists. Once
// an order exists the hold is what will be paid: the gateway site may take
// the buyer's money at any moment, and PAY_ORDER must then accept it and
// issues tickets for what the hold holds. So the shrink is the last point
// where the rule can be kept without refusing money already taken.
//
// An invitation (orders.source 'complimentary') is exempt, as it is at
// CREATE_ORDER_EXT: the organizer may give add-ons alone.
//
// The tier list mirrors what the order is priced from: the GA lines of a
// categoryList hold, otherwise one entry per linked seat or place.
func shrunkHoldAddonsOKTx(ctx context.Context, txq *gen.Queries, reservationID uuid.UUID) error {
	source, open, err := txq.OpenOrderSourceOfReservation(ctx, reservationID)
	if err != nil {
		return fmt.Errorf("hcheckout: open order lookup: %w", err)
	}
	if !open || source == ordering.SourceComplimentary {
		return nil
	}
	tierIDs, err := heldTierIDsTx(ctx, txq, reservationID)
	if err != nil {
		return err
	}
	return CheckAddonCompanions(ctx, txq, tierIDs)
}

// heldTierIDsTx lists the categories a reservation holds, one entry per GA
// line of a categoryList hold, otherwise one per linked seat or place that
// carries a category.
func heldTierIDsTx(ctx context.Context, txq *gen.Queries, reservationID uuid.UUID) ([]uuid.UUID, error) {
	seats, err := txq.ListReservationSeats(ctx, reservationID)
	if err != nil {
		return nil, fmt.Errorf("hcheckout: list held seats: %w", err)
	}
	items, err := txq.ListReservationGAItems(ctx, reservationID)
	if err != nil {
		return nil, fmt.Errorf("hcheckout: list held GA lines: %w", err)
	}
	seated := false
	for _, s := range seats {
		if s.Kind == "seat" {
			seated = true
			break
		}
	}
	out := make([]uuid.UUID, 0, len(seats)+len(items))
	if !seated && len(items) > 0 {
		for _, it := range items {
			out = append(out, it.TierID)
		}
		return out, nil
	}
	for _, s := range seats {
		if s.TierID != nil {
			out = append(out, *s.TierID)
		}
	}
	return out, nil
}

// remainingHoldSizeTx reports how many tickets a reservation still holds:
// the number of session_seats rows linked to it, or — for a legacy
// pre-AB-51 GA hold that owns no rows at all — the sum of its GA lines.
// Taking the larger of the two keeps mixed carts correct (there every
// ticket, seat or GA unit, has a row, so the link count dominates) while
// still seeing a row-less legacy hold as non-empty.
func remainingHoldSizeTx(ctx context.Context, txq *gen.Queries, reservationID uuid.UUID) (int32, error) {
	linked, err := txq.ListReservationSeats(ctx, reservationID)
	if err != nil {
		return 0, fmt.Errorf("hcheckout: count remaining seats: %w", err)
	}
	items, err := txq.ListReservationGAItems(ctx, reservationID)
	if err != nil {
		return 0, fmt.Errorf("hcheckout: count remaining GA lines: %w", err)
	}
	var gaTotal int32
	for _, it := range items {
		gaTotal += it.Quantity
	}
	rows := int32(len(linked)) //nolint:gosec // bounded by the reservation's seat count
	if gaTotal > rows {
		return gaTotal, nil
	}
	return rows, nil
}

// releaseSeatKeysTx flips the named seats of THIS reservation back to
// 'available' and drops their links. Seat keys the reservation does not
// hold are ignored (idempotent UN_RESERVE).
func releaseSeatKeysTx(
	ctx context.Context,
	txq *gen.Queries,
	res gen.ReservationRow,
	seatKeys []string,
	statusVersion int64,
) ([]gen.SessionSeatRow, error) {
	linked, err := txq.ListReservationSeats(ctx, res.ID)
	if err != nil {
		return nil, fmt.Errorf("hcheckout: list reservation seats: %w", err)
	}
	wanted := make(map[string]struct{}, len(seatKeys))
	for _, k := range seatKeys {
		wanted[k] = struct{}{}
	}
	freed := make([]gen.SessionSeatRow, 0, len(seatKeys))
	for _, s := range linked {
		if _, ok := wanted[s.SeatKey]; !ok {
			continue
		}
		row, err := txq.ReleaseSessionSeat(ctx, s.ID, res.ID, statusVersion)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Already transitioned (e.g. concurrent sell) — drop the
				// stale link but do not count it as freed capacity.
				if _, dErr := txq.DeleteReservationSeat(ctx, res.ID, s.ID); dErr != nil {
					return nil, fmt.Errorf("hcheckout: unlink seat %s: %w", s.SeatKey, dErr)
				}
				continue
			}
			return nil, fmt.Errorf("hcheckout: release seat %s: %w", s.SeatKey, err)
		}
		if _, err := txq.DeleteReservationSeat(ctx, res.ID, s.ID); err != nil {
			return nil, fmt.Errorf("hcheckout: unlink seat %s: %w", s.SeatKey, err)
		}
		freed = append(freed, row)
	}
	return freed, nil
}

// shrinkGALinesTx releases up to Quantity GA units per tier line and
// decrements the matching reservation_ga_items row by the number of units
// actually released; a line the shrink consumed is deleted by the query
// itself (migration 0063 forbids quantity = 0).
func shrinkGALinesTx(
	ctx context.Context,
	txq *gen.Queries,
	res gen.ReservationRow,
	gaLines []HoldTierQuantity,
	statusVersion int64,
) ([]gen.SessionSeatRow, error) {
	var freed []gen.SessionSeatRow
	for i := range gaLines {
		tierID := gaLines[i].TierID
		units, err := txq.ReleaseGAUnitsForReservationTier(
			ctx, res.SessionID, res.ID, &tierID, statusVersion, gaLines[i].Quantity,
		)
		if err != nil {
			return nil, fmt.Errorf("hcheckout: release GA units: %w", err)
		}
		for _, u := range units {
			if _, err := txq.DeleteReservationSeat(ctx, res.ID, u.ID); err != nil {
				return nil, fmt.Errorf("hcheckout: unlink GA unit %s: %w", u.SeatKey, err)
			}
		}
		// Legacy pre-AB-51 reservations hold no units; their GA line is
		// still the source of truth, so shrink it by the request instead.
		dec := int32(len(units)) //nolint:gosec // bounded by the requested quantity
		if dec == 0 {
			dec = gaLines[i].Quantity
		}
		if _, err := txq.DecrementReservationGAItemQuantity(ctx, res.ID, tierID, dec); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("hcheckout: shrink GA line: %w", err)
		}
		freed = append(freed, units...)
	}
	return freed, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// RefreshHoldExpiry
// ─────────────────────────────────────────────────────────────────────────────

// RefreshHoldExpiry slides the TTL of the given open reservations to
// now+ttl in one transaction. Closed reservations are skipped silently and
// are simply absent from the returned slice, so a caller that needs to
// detect a swept cart compares len(result) with len(ids).
//
// This is the Bil24 "every RESERVE call refreshes cartTimeout" rule
// (spec §7.4) expressed as a primitive.
func RefreshHoldExpiry(
	ctx context.Context,
	pool TxStarter,
	q *gen.Queries,
	ids []uuid.UUID,
	ttl time.Duration,
) ([]gen.ReservationRow, error) {
	if pool == nil || q == nil {
		return nil, errors.New("hcheckout: RefreshHoldExpiry requires a pool and queries")
	}
	if len(ids) == 0 || ttl <= 0 {
		return nil, ErrHoldInvalidInput
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return nil, fmt.Errorf("hcheckout: begin refresh tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := RefreshHoldExpiryTx(ctx, q.WithTx(tx), ids, ttl, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("hcheckout: commit refresh: %w", err)
	}
	return rows, nil
}

// RefreshHoldExpiryTx is RefreshHoldExpiry inside the caller's transaction;
// `now` is the instant the TTL is measured from.
func RefreshHoldExpiryTx(
	ctx context.Context,
	txq *gen.Queries,
	ids []uuid.UUID,
	ttl time.Duration,
	now time.Time,
) ([]gen.ReservationRow, error) {
	if txq == nil {
		return nil, errors.New("hcheckout: RefreshHoldExpiryTx requires queries")
	}
	if len(ids) == 0 || ttl <= 0 {
		return nil, ErrHoldInvalidInput
	}
	rows, err := txq.RefreshReservationsExpiry(ctx, ids, now.UTC().Add(ttl))
	if err != nil {
		return nil, fmt.Errorf("hcheckout: refresh hold expiry: %w", err)
	}
	return rows, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// SetHoldExpiryTx — payment-window contract (owner decision 2026-09-13)
// ─────────────────────────────────────────────────────────────────────────────

// SetHoldExpiryTx moves a single reservation's expires_at to an EXACT
// absolute instant inside the caller's transaction — never a relative TTL —
// touching only the reservations row: no inventory_ledger, no session_seats,
// no sessions.seat_status_version bump. It is what CREATE_ORDER_EXT uses to
// align a hold's expiry with its order's payment deadline
// (orders.expires_at = reservations.expires_at = now + window + grace, set
// in the SAME transaction that writes the order).
//
// Because it touches neither `sessions` nor `inventory_ledger`, it carries
// no lock-order obligation with those two (see the hold-mutation lock-order
// rule on createGAHoldTx); the only lock taken is the UPDATE's own row lock
// on `reservations`.
//
// Uses SetReservationExpiry, an EXACT set — unlike RefreshReservationsExpiry
// (used by every cart mutation: ExtendHold/ShrinkHold/ReacquireHold/
// RefreshHoldExpiry, all GREATEST-guarded so a plain cart action can never
// shorten a hold) this call CAN move expires_at earlier. That is
// deliberate: CREATE_ORDER_EXT is the one authoritative "restart" of the
// window, and a channel's overridden payment_window_seconds may be SHORTER
// than the platform's default cart TTL a preceding same-request
// cartRefreshAll already applied — the order's own deadline must win
// either way. A plain cart RESERVE/UN_RESERVE issued AFTER this call still
// cannot claw the deadline back down, because those go through the
// GREATEST-guarded primitive instead. Returns ErrHoldNotFound when the
// reservation does not exist or is no longer draft/active.
func SetHoldExpiryTx(ctx context.Context, txq *gen.Queries, reservationID uuid.UUID, expiresAt time.Time) (gen.ReservationRow, error) {
	if txq == nil {
		return gen.ReservationRow{}, errors.New("hcheckout: SetHoldExpiryTx requires queries")
	}
	row, err := txq.SetReservationExpiry(ctx, reservationID, expiresAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return gen.ReservationRow{}, ErrHoldNotFound
		}
		return gen.ReservationRow{}, fmt.Errorf("hcheckout: set hold expiry: %w", err)
	}
	return row, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// ExpireHoldForOrderTx — payment-window contract (owner decision 2026-09-13)
// ─────────────────────────────────────────────────────────────────────────────

// ExpireHoldForOrderTx releases one reservation's hold (seats + capacity)
// and transitions it to 'expired', inside the CALLER's own transaction. It
// mirrors exactly what reservation.expire_sweep's own per-row step
// (expireReservation, reservation_processor.go) does, but for exactly one
// reservation the caller already knows is dead and inside a transaction the
// caller controls.
//
// Used by hbil24 PAY_ORDER: when a buyer's payment attempt arrives after the
// order's fixed payment window has passed and reservation.expire_sweep has
// not yet processed it, PAY_ORDER performs the sweep's job itself in the
// SAME transaction that also expires the order (ordering.ExpireIfStillPending),
// so the late payment attempt and the seat release commit atomically — no
// manual review, by owner decision.
//
// Lock order matches every other hold mutation: the reservation row first,
// then releaseReservationSeatsTx bumps sessions.seat_status_version, then
// releaseHoldCapacityTx touches inventory_ledger.
//
// Idempotent: a reservation already outside draft/active (already
// cancelled/converted/expired by a concurrent transition) is left
// completely alone — zero writes — and the function returns nil.
func ExpireHoldForOrderTx(ctx context.Context, txq *gen.Queries, reservationID uuid.UUID) error {
	if txq == nil {
		return errors.New("hcheckout: ExpireHoldForOrderTx requires queries")
	}
	// The reservation row is locked FIRST, as every other hold mutation
	// does (ReleaseHold, Extend/Shrink/Reacquire, the held→sold conversion):
	// reading it unlocked and taking the sessions row first let a
	// conversion of the same seated hold (reservation row, then sessions)
	// deadlock against this expiry (sessions, then reservation row).
	res, err := txq.LockReservationForUpdate(ctx, reservationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("hcheckout: lock reservation: %w", err)
	}
	if res.State != "draft" && res.State != "active" {
		return nil
	}

	releasedSeats, err := releaseReservationSeatsTx(ctx, txq, res.SessionID, res.ID)
	if err != nil {
		return fmt.Errorf("hcheckout: release seats: %w", err)
	}

	if _, err := txq.UpdateReservationStateGuarded(ctx, res.ID, res.State, "expired"); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Lost a race to a concurrent transition between the read above
			// and this guarded write — nothing more to do.
			return nil
		}
		return fmt.Errorf("hcheckout: expire reservation: %w", err)
	}

	if err := releaseHoldCapacityTx(ctx, txq, res.SessionID, res.ID, res.TierID, res.Quantity, releasedSeats); err != nil {
		return fmt.Errorf("hcheckout: release capacity: %w", err)
	}
	return shop.CloseLinkedShopOrdersOfHoldTx(ctx, txq, res.ID, shop.StatusExpired)
}

// ─────────────────────────────────────────────────────────────────────────────
// ReacquireHold
// ─────────────────────────────────────────────────────────────────────────────

// ReacquireHold re-asserts the holds of an open reservation and refreshes
// its TTL. It exists because a cart's seats can be released underneath it
// (an operator freeing a seat, a partially-failed mutation): the gateway
// then needs to know, atomically, whether the cart is still whole.
//
// In one transaction it locks the reservation, locks every linked seat in
// seat_key order, re-holds the ones that fell back to 'available', and
// rejects the whole call with *SeatConflictsError when a seat was taken by
// somebody else. reservations.quantity is recomputed from the surviving
// links, and expires_at slides to now+TTL when in.TTL > 0.
//
// The reservation state machine has no edge out of converted / expired /
// cancelled, so a closed cart is never revived: the caller receives
// *NotMutableError and must start a new cart. A reservation holding no
// seats at all (legacy GA rows aside) is likewise not reacquirable.
func ReacquireHold(ctx context.Context, pool TxStarter, q *gen.Queries, in HoldMutationInput) (HoldMutationResult, error) {
	return inHoldTx(ctx, pool, q, "reacquire", func(txq *gen.Queries) (HoldMutationResult, error) {
		return ReacquireHoldTx(ctx, txq, in)
	})
}

// ReacquireHoldTx is ReacquireHold inside the caller's transaction.
func ReacquireHoldTx(ctx context.Context, txq *gen.Queries, in HoldMutationInput) (HoldMutationResult, error) {
	if txq == nil {
		return HoldMutationResult{}, errors.New("hcheckout: ReacquireHoldTx requires queries")
	}
	res, err := lockOpenReservationTx(ctx, txq, in.ReservationID)
	if err != nil {
		return HoldMutationResult{}, err
	}

	linked, err := txq.ListReservationSeats(ctx, res.ID)
	if err != nil {
		return HoldMutationResult{}, fmt.Errorf("hcheckout: list reservation seats: %w", err)
	}
	if len(linked) == 0 {
		// Legacy GA reservations (no unit rows) carry their quantity on
		// the reservation itself — there is nothing to re-assert, so the
		// call degrades to a TTL refresh.
		items, err := txq.ListReservationGAItems(ctx, res.ID)
		if err != nil {
			return HoldMutationResult{}, fmt.Errorf("hcheckout: list GA lines: %w", err)
		}
		if len(items) == 0 {
			return HoldMutationResult{}, &NotMutableError{State: res.State, Reason: "reservation holds nothing"}
		}
		refreshed, err := refreshExpiryTx(ctx, txq, res, in)
		if err != nil {
			return HoldMutationResult{}, err
		}
		prices, err := LockedTierPrices(ctx, txq, res.ID)
		if err != nil {
			return HoldMutationResult{}, fmt.Errorf("hcheckout: read locked prices: %w", err)
		}
		return HoldMutationResult{Reservation: refreshed, LockedPrices: prices}, nil
	}

	seatKeys := make([]string, 0, len(linked))
	for _, s := range linked {
		seatKeys = append(seatKeys, s.SeatKey)
	}
	newVersion, err := txq.IncrementSessionSeatStatusVersion(ctx, res.SessionID)
	if err != nil {
		return HoldMutationResult{}, fmt.Errorf("hcheckout: bump seat_status_version: %w", err)
	}
	locked, err := txq.LockSessionSeatsForHold(ctx, res.SessionID, seatKeys)
	if err != nil {
		return HoldMutationResult{}, fmt.Errorf("hcheckout: lock seats: %w", err)
	}

	held := make([]gen.SessionSeatRow, 0, len(locked))
	var conflicts []map[string]string
	for _, s := range locked {
		switch {
		case s.Status == "held" && s.ReservationID != nil && *s.ReservationID == res.ID:
			// Still ours — nothing to do.
			held = append(held, s)
		case s.Status == seatStatusAvailable:
			row, hErr := txq.HoldSessionSeat(ctx, s.ID, res.ID, newVersion)
			if hErr != nil {
				if errors.Is(hErr, pgx.ErrNoRows) {
					conflicts = append(conflicts, map[string]string{"seat_key": s.SeatKey, "status": "unavailable"})
					continue
				}
				return HoldMutationResult{}, fmt.Errorf("hcheckout: re-hold seat %s: %w", s.SeatKey, hErr)
			}
			held = append(held, row)
		default:
			conflicts = append(conflicts, map[string]string{"seat_key": s.SeatKey, "status": s.Status})
		}
	}
	if len(conflicts) > 0 {
		return HoldMutationResult{}, &SeatConflictsError{Conflicts: conflicts}
	}
	if len(held) == 0 {
		// Every linked seat vanished from session_seats (a rebind wiped the
		// map underneath the cart). reservations.quantity is CHECKed > 0, so
		// there is no honest row to write — the cart must be restarted.
		return HoldMutationResult{}, &NotMutableError{State: res.State, Reason: "reservation holds nothing"}
	}

	updated := res
	if qty := int32(len(held)); qty != res.Quantity { //nolint:gosec // bounded by the reservation's seat count
		updated, err = txq.UpdateReservationQuantity(ctx, res.ID, qty)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return HoldMutationResult{}, &NotMutableError{State: res.State, Reason: "reservation closed concurrently"}
			}
			return HoldMutationResult{}, fmt.Errorf("hcheckout: recompute reservation quantity: %w", err)
		}
	}
	updated, err = refreshExpiryTx(ctx, txq, updated, in)
	if err != nil {
		return HoldMutationResult{}, err
	}
	prices, err := LockedTierPrices(ctx, txq, res.ID)
	if err != nil {
		return HoldMutationResult{}, fmt.Errorf("hcheckout: read locked prices: %w", err)
	}
	return HoldMutationResult{Reservation: updated, Seats: held, LockedPrices: prices}, nil
}
