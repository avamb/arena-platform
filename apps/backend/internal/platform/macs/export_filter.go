// export_filter.go — ?tickets= export modes (owner decision 2026-09-18).
//
// MACS's file importer ignores holderStatus on import and stores every
// ticket it is handed as valid (0), so exporting refunded/cancelled/revoked
// tickets alongside active ones (the pre-existing "all" behaviour) lets an
// already-refunded buyer back in at the door. The MACS scanner is fed
// semi-manually for now: the operator exports a "valid tickets" file for
// MACS import and a separate "revoked" list to manually strike entries MACS
// already imported. This file is the filtering step shared by both modes;
// it runs on the neutral orderexport projection, BEFORE the MACS wire
// encoding, so the wire types never even see a ticket the caller did not ask
// for.
//
// A ticket of a category that does not admit (migration 0238,
// ticket_tiers.admits = false: goods handed over by the ticket's barcode) is
// never an entry ticket, whatever its status: "all" and "valid" leave it out.
// MACS keeps a ticket it already imported, so "revoked" lists it, dated by
// the moment its category stopped admitting, for the operator to strike.
// This is the only place the projection is narrowed: the Bil24 export and
// the site webhooks read the same projection and keep such tickets.
package macs

import (
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/orderexport"
)

// ExportMode selects which tickets a MACS export includes.
type ExportMode string

const (
	// ExportModeAll is the pre-existing behaviour: every completed ticket
	// regardless of status. This stays the API default (?tickets= omitted)
	// for backward compatibility with existing callers/tests/docs; the
	// admin UI defaults its primary button to ExportModeValid instead.
	ExportModeAll ExportMode = "all"
	// ExportModeValid includes only tickets in an active platform state.
	// An order left with zero valid tickets is omitted entirely.
	ExportModeValid ExportMode = "valid"
	// ExportModeRevoked includes only refunded/cancelled/revoked tickets —
	// the door "remove these entries" list. An order left with zero
	// matching tickets is omitted entirely.
	ExportModeRevoked ExportMode = "revoked"
)

// ParseExportMode validates the ?tickets= query value. An empty string maps
// to ExportModeAll (the documented API default). Returns ok=false for any
// other value.
func ParseExportMode(raw string) (ExportMode, bool) {
	switch ExportMode(raw) {
	case "":
		return ExportModeAll, true
	case ExportModeAll, ExportModeValid, ExportModeRevoked:
		return ExportMode(raw), true
	default:
		return "", false
	}
}

// filterOrders applies mode (and, for ExportModeRevoked, an optional
// revokedSince cutoff) to the projected orders. Orders left with no
// remaining tickets are dropped so an "orders with zero valid tickets" (or
// zero revoked tickets) never appears with an empty ticketList.
func filterOrders(orders []orderexport.Order, mode ExportMode, revokedSince *time.Time) []orderexport.Order {
	out := make([]orderexport.Order, 0, len(orders))
	for _, o := range orders {
		tickets := make([]orderexport.Ticket, 0, len(o.Tickets))
		for _, t := range o.Tickets {
			if ticketMatchesMode(t, mode, revokedSince) {
				tickets = append(tickets, revokedView(t, mode))
			}
		}
		if len(tickets) == 0 {
			continue
		}
		o.Tickets = tickets
		out = append(out, o)
	}
	return out
}

// ticketMatchesMode is the per-ticket predicate behind filterOrders.
func ticketMatchesMode(t orderexport.Ticket, mode ExportMode, revokedSince *time.Time) bool {
	isValid := t.PlatformStatus == "active" && t.Admits
	switch mode {
	case ExportModeValid:
		return isValid
	case ExportModeRevoked:
		if isValid {
			return false
		}
		if revokedSince == nil {
			return true
		}
		changed := revokedChangeTime(t)
		return changed != nil && !changed.Before(*revokedSince)
	default:
		return t.Admits
	}
}

// AdmittingOnly drops the tickets that do not admit from one projected order
// and reports whether any ticket is left: the order.paid push to MACS is an
// entry feed like the "valid" export.
func AdmittingOnly(o orderexport.Order) (orderexport.Order, bool) {
	tickets := make([]orderexport.Ticket, 0, len(o.Tickets))
	for _, t := range o.Tickets {
		if t.Admits {
			tickets = append(tickets, t)
		}
	}
	o.Tickets = tickets
	return o, len(tickets) > 0
}

// revokedChangeTime is the timestamp a revoked-list consumer cares about:
// the refund date when one was stamped, otherwise the cancellation time (a
// "none" refund-mode cancellation has no refund_date but still changed).
// A still active ticket of a category that does not admit changed when the
// category's flag did.
func revokedChangeTime(t orderexport.Ticket) *time.Time {
	if d := t.RefundOrCancelDate(); d != nil {
		return d
	}
	if !t.Admits {
		return t.AdmitsChangedAt
	}
	return nil
}

// revokedView is how the revoked list shows a still active ticket that does
// not admit: as revoked at the moment its category stopped admitting, so
// MACS reads holderStatus "refunded" and the operator sees when it changed.
func revokedView(t orderexport.Ticket, mode ExportMode) orderexport.Ticket {
	if mode != ExportModeRevoked || t.Admits || t.PlatformStatus != "active" {
		return t
	}
	t.PlatformStatus = "revoked"
	if t.CancelledAt == nil {
		t.CancelledAt = t.AdmitsChangedAt
	}
	return t
}
