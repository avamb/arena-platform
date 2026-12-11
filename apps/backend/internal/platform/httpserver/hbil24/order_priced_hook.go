package hbil24

import (
	"sync/atomic"

	"github.com/google/uuid"
)

// orderPricedHook runs after CREATE_ORDER_EXT has priced the cart and before
// its order transaction begins. Tests use it to change the hold in between;
// production never sets it.
var orderPricedHook atomic.Pointer[func(reservationID uuid.UUID)]

// SetOrderPricedHook installs fn as the hook between CREATE_ORDER_EXT's
// pricing and its order transaction and returns the function that removes
// it. For tests only: the hook is process-wide.
func SetOrderPricedHook(fn func(reservationID uuid.UUID)) (restore func()) {
	orderPricedHook.Store(&fn)
	return func() { orderPricedHook.Store(nil) }
}

func runOrderPricedHook(reservationID uuid.UUID) {
	if fn := orderPricedHook.Load(); fn != nil && *fn != nil {
		(*fn)(reservationID)
	}
}
