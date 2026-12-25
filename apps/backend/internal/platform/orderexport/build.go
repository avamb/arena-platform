// build.go — grouping and money projection (moved from macs/export.go:313-534
// in W1-B7a). The arithmetic is byte-for-byte the pre-extraction behaviour:
// order id = min system_ticket_id, GA price fallback from the order subtotal,
// discount prorated per ticket with the last ticket absorbing the rounding
// remainder (AB-50i).
package orderexport

import (
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
)

// Build groups rows by checkout session and assembles the order/ticket
// projection. Rows are expected in the query's order (checkout session,
// then ordinal); the grouping preserves first-seen order regardless.
// Returns an empty, non-nil slice for empty input.
func Build(rows []Row) []Order {
	if len(rows) == 0 {
		return []Order{}
	}

	orderIdx := map[uuid.UUID]int{}
	orders := make([]Order, 0, 1)

	for _, row := range rows {
		csID := row.CheckoutSessionID

		if _, exists := orderIdx[csID]; !exists {
			orderIdx[csID] = len(orders)
			orders = append(orders, newOrder(row))
		}

		o := &orders[orderIdx[csID]]

		// order.id is orders.system_id (spec 18 §4: the site-visible orderId,
		// the order.paid webhook data.id and every ticketList[].orderId),
		// constant across the order's rows and set once in newOrder(). Only a
		// ticket predating the orders aggregate (tickets.order_id NULL) has no
		// system_id; for those we keep the legacy behaviour — the minimum
		// system_ticket_id of the order — so historical exports do not change
		// shape. The min-fallback never runs for an order that HAS a system_id,
		// so a small ticket id can never clobber a ≥1e9 order id.
		if row.OrderSystemID == nil && (o.ID == 0 || row.SystemTicketID < o.ID) {
			o.ID = row.SystemTicketID
		}

		o.Tickets = append(o.Tickets, newTicket(row, o.ID))
	}

	for i := range orders {
		finalizeMoney(&orders[i])
	}
	return orders
}

// newOrder builds the order header from the first row of its group.
func newOrder(row Row) Order {
	userID := ""
	if row.OrderUserID != nil {
		userID = row.OrderUserID.String()
	}
	buyerEmail := ""
	if row.HolderEmail != nil {
		buyerEmail = *row.HolderEmail
	}
	paymentProvider := ""
	if row.PaymentProvider != nil {
		paymentProvider = *row.PaymentProvider
	}
	orderID := int64(0) // set to min system_ticket_id below when no orders.system_id
	if row.OrderSystemID != nil {
		orderID = *row.OrderSystemID
	}
	return Order{
		CheckoutSessionID: row.CheckoutSessionID,
		ID:                orderID, // orders.system_id, or min system_ticket_id (legacy)
		CompletedAt:       row.OrderCompletedAt,
		Currency:          row.OrderCurrency,
		Subtotal:          row.OrderSubtotal,
		Discount:          row.OrderDiscount,
		Total:             row.OrderTotal,
		DiscountReason:    discountReason(row),
		PaymentProvider:   paymentProvider,
		BuyerUserID:       userID,
		BuyerEmail:        buyerEmail,
		IsTest:            row.OrderIsTest,
	}
}

// newTicket projects one row into a ticket. Per-ticket discount/charge are
// finalized later (they need the whole order).
func newTicket(row Row, orderID int64) Ticket {
	seated := row.SeatKey != nil
	seat := SeatLocation{}
	if row.SeatSector != nil {
		seat.Sector = *row.SeatSector
	}
	if row.SeatRow != nil {
		seat.Row = *row.SeatRow
	}
	if row.SeatNumber != nil {
		seat.Number = *row.SeatNumber
	}

	tierName := ""
	if row.TierName != nil {
		tierName = *row.TierName
	}

	// The stored EAN-13 credential wins. Since feature #502 (widened by the
	// "random EAN-13" change) every issuance and backfill path always
	// leaves a stored credential, so this DERIVED fallback only fires for
	// a ticket that predates #502 and has never been backfilled — a legacy
	// case, not the normal path. It uses the retired deterministic
	// PlatformCode formula (prefix + zero-padded system_ticket_id + check
	// digit) rather than a random draw because there is no stored state to
	// read here: the projection must still emit a checksum-valid number
	// (never one that would make a WordPress site fall back from EAN13 to
	// Code128, spec §10 M4 / §11) without minting or persisting anything.
	barcode := ean13.PlatformCode(row.SystemTicketID)
	if row.BarcodeStr != nil && *row.BarcodeStr != "" {
		barcode = *row.BarcodeStr
	}

	cityName := ""
	if row.CityName != nil {
		cityName = *row.CityName
	}

	price := row.SoldPrice
	var itemDiscount, serviceCharge *int64
	if row.PromoLimited && row.ItemDiscount != nil {
		itemDiscount, serviceCharge = row.ItemDiscount, row.ItemCharge
	}
	return Ticket{
		itemDiscount:    itemDiscount,
		ServiceCharge:   serviceCharge,
		ID:              row.SystemTicketID,
		SeatID:          row.SeatSystemID,
		OrderID:         orderID, // rewritten once the order id is final
		TicketUUID:      row.TicketID,
		Seated:          seated,
		Seat:            seat,
		TierName:        tierName,
		Price:           price,
		Discount:        0, // finalizeMoney
		Charge:          price,
		TotalPrice:      price,
		DiscountReason:  discountReason(row),
		Barcode:         barcode,
		PlatformStatus:  row.TicketStatus,
		RefundDate:      row.RefundDate,
		RefundPrice:     row.RefundPrice,
		CancelledAt:     row.CancelledAt,
		Admits:          row.TierAdmits,
		AdmitsChangedAt: row.TierAdmitsChangedAt,
		Event: Event{
			EventID:        row.EventID,
			SessionID:      row.SessionID,
			EventName:      row.EventName,
			OrgLegalName:   row.OrgLegalName,
			OrgName:        row.OrgName,
			VenueID:        row.VenueID,
			VenueName:      row.VenueName,
			CityID:         row.CityID,
			CityName:       cityName,
			Currency:       row.OrderCurrency,
			SessionStartAt: row.SessionStartAt,
			ShowTimeLocal:  showTimeLocal(row),
		},
	}
}

// discountReason is the human-readable cause of a discount:
//   - invitation order         → "Приглашение" (orders.source complimentary:
//     the ticket keeps its face value, discounted in full)
//   - promo applied            → "Промокод {code}" (the MACS report format)
//   - no promo, no provider    → "Внешняя система" (comp / externally settled)
//   - ordinary paid purchase   → ""
func discountReason(row Row) string {
	if row.OrderSource != nil && *row.OrderSource == ordering.SourceComplimentary {
		return "Приглашение"
	}
	if row.PromoCodeName != nil {
		return "Промокод " + *row.PromoCodeName
	}
	if row.PaymentProvider == nil {
		return "Внешняя система"
	}
	return ""
}

// showTimeLocal renders the session start as venue-local wall clock with no
// timezone suffix. An unset or unloadable timezone falls back to UTC.
func showTimeLocal(row Row) string {
	loc := time.UTC
	if row.VenueTimezone != nil && *row.VenueTimezone != "" {
		if l, err := time.LoadLocation(*row.VenueTimezone); err == nil {
			loc = l
		}
	}
	return row.SessionStartAt.In(loc).Format("2006-01-02T15:04:05") // allow:timeformat: local wall clock without TZ, required by MACS and the Bil24 wire
}

// limitedDiscounts reports whether every ticket carries its own order line
// discount (an order whose code is limited to some categories).
func limitedDiscounts(tickets []Ticket) bool {
	for _, t := range tickets {
		if t.itemDiscount == nil {
			return false
		}
	}
	return len(tickets) > 0
}

// finalizeMoney fills the per-ticket money that can only be known once the
// whole order is grouped, and back-fills the final order id onto tickets.
func finalizeMoney(o *Order) {
	n := len(o.Tickets)

	// (a) Untiered GA tickets (no tier, no reservation GA item) report a
	//     sold price of 0: fall back to an even split of the subtotal so
	//     the export never claims a free ticket for a paid order.
	if o.Subtotal > 0 && n > 0 {
		for j := range o.Tickets {
			if o.Tickets[j].Price == 0 {
				o.Tickets[j].Price = o.Subtotal / int64(n)
				o.Tickets[j].Charge = o.Tickets[j].Price
				o.Tickets[j].TotalPrice = o.Tickets[j].Price
			}
		}
	}

	// (b) Prorate the order discount over the tickets by price; the last
	//     ticket absorbs the rounding remainder so the per-ticket
	//     discounts sum to the order discount EXACTLY (AB-50i). A code
	//     limited to some categories discounts only their tickets: those
	//     carry the discount stored on their order line.
	if limitedDiscounts(o.Tickets) {
		for j := range o.Tickets {
			t := &o.Tickets[j]
			t.Discount = *t.itemDiscount
			t.Charge = t.Price - t.Discount
			t.TotalPrice = t.Charge
		}
	} else if o.Subtotal > 0 && o.Discount > 0 {
		var allocated int64
		for j := range o.Tickets {
			var d int64
			if j == n-1 {
				d = o.Discount - allocated
			} else {
				d = o.Tickets[j].Price * o.Discount / o.Subtotal
				allocated += d
			}
			o.Tickets[j].Discount = d
			o.Tickets[j].Charge = o.Tickets[j].Price - d
			o.Tickets[j].TotalPrice = o.Tickets[j].Charge
		}
	}

	// (c) The order id is only final after every ticket has been seen.
	for j := range o.Tickets {
		o.Tickets[j].OrderID = o.ID
	}
}
