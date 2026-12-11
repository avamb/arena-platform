package hbil24

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

// errCartChangedWhileOrdering is the transient refusal of an order whose
// hold changed after it was priced: the site sends CREATE_ORDER_EXT again
// and the cart is priced as it now stands.
var errCartChangedWhileOrdering = errors.New("hbil24: the cart changed while the order was written")

// orderHoldUnchangedTx runs first in the order transaction. CREATE_ORDER_EXT
// priced the cart (and judged the add-on rule) on the pool before the
// transaction; an UN_RESERVE in between is allowed, since no order existed
// yet, and would leave an order written for tickets the hold no longer
// holds — an add-on alone, paid at the price of the main ticket too.
//
// It locks the reservation row (the hold-mutation lock order: the
// reservation before sessions and the ledger), re-reads the hold through the
// transaction, refuses add-ons alone (101 bil24.addon_requires_main, an
// invitation exempt) and refuses any other change since pricing as transient
// (-1). It reports whether the order may be written; after false the answer
// has been written and the caller only returns.
func (h *Handler) orderHoldUnchangedTx(
	ctx context.Context,
	w http.ResponseWriter,
	req bil24Request,
	cc cartCtx,
	txq *gen.Queries,
	reservationID uuid.UUID,
	priced []orderUnit,
) bool {
	locked, err := txq.LockReservationForUpdate(ctx, reservationID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.writeCartHoldError(w, req, cc, nil, cartPricing{}, &hcheckout.NotMutableError{Reason: "reservation gone"})
			return false
		}
		h.orderTransient(w, req, cc, "lock the hold failed", err)
		return false
	}
	if locked.State != "draft" && locked.State != "active" {
		h.writeCartHoldError(w, req, cc, nil, cartPricing{}, &hcheckout.NotMutableError{State: locked.State, Reason: "reservation closed"})
		return false
	}
	items, err := txq.ListReservationGAItems(ctx, reservationID)
	if err != nil {
		h.orderTransient(w, req, cc, "re-read the GA lines failed", err)
		return false
	}
	seats, err := txq.ListReservationSeats(ctx, reservationID)
	if err != nil {
		h.orderTransient(w, req, cc, "re-read the seats failed", err)
		return false
	}
	held := expandOrderUnits(items, seats, cartPricing{})

	if !req.Complimentary {
		ids := make([]uuid.UUID, 0, len(held))
		for _, u := range held {
			ids = append(ids, u.tierID)
		}
		if err := hcheckout.CheckAddonCompanions(ctx, txq, ids); err != nil {
			if errors.Is(err, hcheckout.ErrAddonWithoutMain) {
				h.writeAddonRequiresMain(w, req, cc)
				return false
			}
			h.orderTransient(w, req, cc, "add-on re-check failed", err)
			return false
		}
	}
	if !sameOrderTiers(held, priced) {
		h.orderTransient(w, req, cc, "cart re-check", errCartChangedWhileOrdering)
		return false
	}
	return true
}

// sameOrderTiers reports whether two unit lists hold the same number of
// tickets of every category.
func sameOrderTiers(a, b []orderUnit) bool {
	if len(a) != len(b) {
		return false
	}
	count := make(map[uuid.UUID]int, len(a))
	for _, u := range a {
		count[u.tierID]++
	}
	for _, u := range b {
		count[u.tierID]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return true
}
