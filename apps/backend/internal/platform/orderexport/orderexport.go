// Package orderexport is the NEUTRAL database projection of a completed
// order and its issued tickets.
//
// W1-B7a (spec §3.5, §9.3): the projection used to live inside the MACS
// adapter (`macs/export.go`), which made every other consumer of the same
// facts — the Bil24-compatible WordPress webhook wire (`bil24wire`), the
// gateway GET_ORDER command, admin exports — either import MACS or
// re-derive the joins by hand. The projection is now here and carries NO
// wire vocabulary: no camelCase JSON tags, no MACS integer status codes,
// no Bil24 enums. Money stays in minor units, times stay `time.Time`
// (plus the venue-local wall-clock string, which needs the venue timezone
// and therefore has to be resolved next to the query).
//
// Adapters (macs, bil24wire) are ENCODERS over these structs. Behaviour is
// identical to the pre-extraction MACS builder: the MACS golden file
// `macs/testdata/sample_tickets.json` is unchanged by the move.
package orderexport

import (
	"time"

	"github.com/google/uuid"
)

// Order is one completed checkout session with its issued tickets.
//
// ID is the integer order id on the wire: the minimum system_ticket_id of
// the order. It is derived here (not in an adapter) because both the MACS
// export and the Bil24 wire must agree on it, and because ticket.OrderID
// back-references it.
type Order struct {
	CheckoutSessionID uuid.UUID
	ID                int64
	CompletedAt       time.Time
	Currency          string
	// Subtotal, Discount and Total are minor units (bigint in the DB).
	Subtotal int64
	Discount int64
	Total    int64
	// DiscountReason is "Промокод <code>" when a promo code was applied,
	// "Внешняя система" for a comp/externally-settled order, "" otherwise.
	DiscountReason string
	// PaymentProvider is the checkout payment provider slug ("" when none,
	// i.e. an externally-settled or complimentary order).
	PaymentProvider string
	// BuyerUserID is the platform user UUID as a string, "" for guests.
	BuyerUserID string
	BuyerEmail  string
	// IsTest marks an order that came through a test sales channel, so a
	// webhook or MACS consumer can tell it from a real sale.
	IsTest  bool
	Tickets []Ticket
}

// TicketQuantity is the number of tickets in the order.
func (o Order) TicketQuantity() int { return len(o.Tickets) }

// Ticket is one issued ticket with its per-ticket money already prorated.
type Ticket struct {
	ID         int64 // system_ticket_id
	SeatID     int64 // system_seat_id, or a disjoint synthetic id for GA
	OrderID    int64 // Order.ID of the owning order
	TicketUUID uuid.UUID
	Seated     bool // false for general admission (Seat is then zero)
	Seat       SeatLocation
	TierName   string
	Price      int64 // sold unit price, minor units
	Discount   int64 // prorated share of Order.Discount
	Charge     int64 // Price - Discount
	TotalPrice int64 // == Charge
	// ServiceCharge is the ticket's own share of the service charge when the
	// order's items decide it (a code limited to some categories), else nil:
	// the adapter spreads the order's charge by price.
	ServiceCharge  *int64
	DiscountReason string
	Barcode        string
	// PlatformStatus is the platform ticket status ("active", "cancelled",
	// "revoked") — adapters map it onto their own vocabulary.
	PlatformStatus string
	RefundDate     *time.Time
	RefundPrice    *int64
	// CancelledAt is tickets.cancelled_at — set on every cancel/revoke, even
	// when no refund_date was stamped (e.g. a "none" refund mode). Used by
	// the MACS revoked-list export to answer "what changed since X" without
	// requiring a refund to have happened.
	CancelledAt *time.Time
	// Admits is false for a ticket of a category that does not admit
	// (migration 0238): goods handed over by the ticket's barcode. The
	// projection keeps every such ticket; only an entry feed (MACS) leaves it
	// out. AdmitsChangedAt is when the category's flag last changed.
	Admits          bool
	AdmitsChangedAt *time.Time
	Event           Event
	// itemDiscount is the ticket's own order line discount, set only for an
	// order whose code is limited to some categories (finalizeMoney).
	itemDiscount *int64
}

// RefundOrCancelDate is when the ticket stopped being valid: the refund date
// when one was stamped, otherwise the cancellation time. A cancellation with
// refund mode "none" stamps only cancelled_at, yet every wire that carries a
// refundDate (site webhooks, MACS) must still say when it happened — the site
// showed "date ?" and the MACS CSV an empty date (functional run 2026-09-19,
// F-31). Nil for a ticket that is still valid.
func (t Ticket) RefundOrCancelDate() *time.Time {
	if t.RefundDate != nil {
		return t.RefundDate
	}
	return t.CancelledAt
}

// Event is the denormalized event/session context of a ticket.
type Event struct {
	EventID uuid.UUID
	// SessionID is the event SESSION the ticket belongs to. Both wire
	// adapters key their integer `actionEventId` off the session (spec §9.3
	// and MACS М3), not off the event, so the projection has to carry it.
	SessionID uuid.UUID
	EventName string
	// OrgLegalName is organizations.legal_name with a fallback to name.
	OrgLegalName string
	// OrgName is the organizer DISPLAY name: the event's promoter
	// (event_promoters → org_promoters.name, migration 0113) when linked,
	// else organizations.name. No wire adapter emits it today; the legal
	// owner fields stay on OrgLegalName.
	OrgName   string
	VenueID   uuid.UUID
	VenueName string
	CityID    *uuid.UUID
	CityName  string
	Currency  string
	// SessionStartAt is the session start in UTC.
	SessionStartAt time.Time
	// ShowTimeLocal is SessionStartAt rendered as venue-local wall clock
	// without a timezone suffix ("2006-01-02T15:04:05"). Both MACS and the
	// Bil24 wire want local time; resolving the location needs
	// venues.timezone, which only the query knows.
	ShowTimeLocal string
}

// SeatLocation is the sector/row/number triple of a seated ticket.
type SeatLocation struct {
	Sector string
	Row    string
	Number string
}
