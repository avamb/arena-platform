// held_units.go — what a closed hold was made of.
//
// Closing a hold (expiry, cancel) deletes its reservation_seats rows, so the
// reservation alone no longer says whether it held numbered seats. The
// order's items still do: order_items.session_seat_id names the place of
// every unit, a numbered seat (kind 'seat') as well as a general admission
// place (kind 'ga_unit'). A hold of the click keeps its seat keys in
// hold_policy->'seat_keys' too.
package hcheckout

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

const seatKindSeat = "seat"

// HeldSeat is one numbered seat of a closed hold and the price its order
// charged for it.
type HeldSeat struct {
	ID        uuid.UUID
	Key       string
	UnitPrice int64
}

// HeldUnits is what is still known about the units of a closed hold.
type HeldUnits struct {
	AdmissionMode    string
	SessionCancelled bool
	// Items is the number of units of the order, 0 without an order.
	Items int32
	// Seats are the order's numbered seats of this session.
	Seats []HeldSeat
	// GAUnits counts the order's general admission places by category.
	GAUnits map[uuid.UUID]int32
	// Unplaced counts items that name no place of this session.
	Unplaced int32
	// ItemsSubtotal is the sum of the items' unit prices.
	ItemsSubtotal int64
	// SnapshotKeys is hold_policy->'seat_keys' of a hold of the click.
	SnapshotKeys []string
	// seatTierLines: a price line of the hold belongs to a category that
	// owns numbered seats.
	seatTierLines bool
}

// LoadHeldUnits reads the units of reservation res from its order's items
// (orderID nil: there is no order) and from the hold's own snapshot. It takes
// no locks.
func LoadHeldUnits(ctx context.Context, q *gen.Queries, res gen.ReservationRow, orderID *uuid.UUID) (HeldUnits, error) {
	u := HeldUnits{GAUnits: map[uuid.UUID]int32{}}
	var snapshot []byte
	if err := q.DB().QueryRow(ctx, `
		SELECT s.admission_mode, s.status = 'cancelled', r.hold_policy->'seat_keys',
		       EXISTS (SELECT 1 FROM reservation_ga_items gi
		                 JOIN session_seats ss ON ss.session_id = r.session_id
		                  AND ss.tier_id = gi.tier_id AND ss.kind = 'seat'
		                WHERE gi.reservation_id = r.id)
		  FROM reservations r JOIN sessions s ON s.id = r.session_id
		 WHERE r.id = $1`, res.ID).
		Scan(&u.AdmissionMode, &u.SessionCancelled, &snapshot, &u.seatTierLines); err != nil {
		return HeldUnits{}, fmt.Errorf("load the session of the hold: %w", err)
	}
	if len(snapshot) > 0 {
		if err := json.Unmarshal(snapshot, &u.SnapshotKeys); err != nil {
			return HeldUnits{}, fmt.Errorf("read the hold's seat keys: %w", err)
		}
	}
	if orderID == nil {
		return u, nil
	}
	rows, err := q.DB().Query(ctx, `
		SELECT oi.tier_id, oi.unit_price, ss.id, ss.seat_key, ss.kind
		  FROM order_items oi
		  LEFT JOIN session_seats ss ON ss.id = oi.session_seat_id AND ss.session_id = $2
		 WHERE oi.order_id = $1
		 ORDER BY oi.ordinal`, *orderID, res.SessionID)
	if err != nil {
		return HeldUnits{}, fmt.Errorf("list the places of the order: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			tier      uuid.UUID
			price     int64
			id        *uuid.UUID
			key, kind *string
		)
		if err := rows.Scan(&tier, &price, &id, &key, &kind); err != nil {
			return HeldUnits{}, fmt.Errorf("scan a place of the order: %w", err)
		}
		u.Items++
		u.ItemsSubtotal += price
		switch {
		case id == nil:
			u.Unplaced++
		case *kind == seatKindSeat:
			u.Seats = append(u.Seats, HeldSeat{ID: *id, Key: *key, UnitPrice: price})
		default:
			u.GAUnits[tier]++
		}
	}
	return u, rows.Err()
}

// MayHaveSeats reports whether the hold had numbered seats, or could have had
// them for all that is still known. lines are the hold's general admission
// lines, quantity its size. Only false allows treating the hold as pure
// general admission.
func (u HeldUnits) MayHaveSeats(lines []gen.ReservationGAItemRow, quantity int32) bool {
	if len(u.Seats) > 0 || len(u.SnapshotKeys) > 0 || u.AdmissionMode == admissionAssignedSeats {
		return true
	}
	if u.AdmissionMode == admissionGeneralAdmission {
		return false
	}
	// A session with both kinds of places: the lines must explain every unit.
	return gaLinesQuantity(lines) != quantity || (u.seatTierLines && (u.Items == 0 || u.Unplaced > 0))
}

func gaLinesQuantity(lines []gen.ReservationGAItemRow) int32 {
	var n int32
	for _, l := range lines {
		n += l.Quantity
	}
	return n
}

// seatedComposition returns the seats and the general admission places to
// take again for a hold with numbered seats, or errSeatsUnknown when the
// order's items do not describe exactly that hold.
func (u HeldUnits) seatedComposition(lines []gen.ReservationGAItemRow, quantity int32) ([]HeldSeat, []GAUnitLine, error) {
	if len(u.Seats) == 0 || u.Unplaced > 0 || u.Items != quantity {
		return nil, nil, errSeatsUnknown
	}
	held := make(map[string]bool, len(u.Seats))
	for _, s := range u.Seats {
		held[s.Key] = true
	}
	if len(held) != len(u.Seats) {
		return nil, nil, errSeatsUnknown // one seat named twice
	}
	if len(u.SnapshotKeys) > 0 {
		if len(u.SnapshotKeys) != len(u.Seats) {
			return nil, nil, errSeatsUnknown
		}
		for _, k := range u.SnapshotKeys {
			if !held[k] {
				return nil, nil, errSeatsUnknown
			}
		}
	}
	// In the order of the lines, which is the order every hold takes places.
	var ga []GAUnitLine
	matched := 0
	for _, l := range lines {
		n := u.GAUnits[l.TierID]
		if n == 0 {
			continue // the price line of a category of seats
		}
		if n > l.Quantity {
			return nil, nil, errSeatsUnknown
		}
		id := l.TierID
		ga = append(ga, GAUnitLine{TierID: &id, Quantity: n})
		matched++
	}
	if matched != len(u.GAUnits) {
		return nil, nil, errSeatsUnknown
	}
	return u.Seats, ga, nil
}
