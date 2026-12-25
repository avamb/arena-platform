package hcatalog

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesstate"
)

// sales_state.go computes `sales_state` for the organization events list
// (EC-02, spec 35 §5.3) on the SERVER, so the Telegram bot and admin-web
// never disagree about which events are "on sale". The facts come from one
// batched query (gen.ListEventSalesFacts); the decision is the pure function
// below.

// Sales states of an event, as the list reports them.
const (
	SalesStateOnSale   = "on_sale"  // a future session is selling right now
	SalesStateUpcoming = "upcoming" // future sessions exist, none is selling yet (or any more)
	SalesStateSoldOut  = "sold_out" // future sessions exist and no free place is left in any of them
	SalesStateArchived = "archived" // every session has ended, or the event is cancelled/archived
	SalesStateDraft    = "draft"    // future sessions exist but the event, or every one of them, is a draft: nobody can buy
	// SalesStateExternal: every future session is sold by a partner box
	// office (sessions.sales_mode = 'external', migration 0221) — the
	// session list's salesstate.External, for the whole event.
	SalesStateExternal = salesstate.External
)

// salesStateFor decides the state from the event's lifecycle status and its
// session facts. ok=false means the event has no active session at all.
//
// Precedence: a cancelled or archived event is archived whatever its
// sessions say; so is an event whose sessions have all ended. A draft with
// future sessions is "draft" whatever its sessions say: every public surface
// sells only published events, so calling it "on sale" told the organizer
// the opposite of the truth (UXH-01, 24.10.2026). Then a session selling now
// wins; then an empty hall (no free place in any live
// category of any future session) is sold out; everything else — sales not
// yet open, a closed category that still has places, a sale that ended
// before the start — is upcoming.
func salesStateFor(eventStatus string, f gen.EventSalesFacts, ok bool) string {
	if eventStatus == "cancelled" || eventStatus == "archived" {
		return SalesStateArchived
	}
	if !ok || f.FutureSessions == 0 {
		return SalesStateArchived
	}
	// A published event whose future dates are all still drafts sells
	// nothing either.
	if eventStatus == "draft" || f.FutureDraftSessions >= f.FutureSessions {
		return SalesStateDraft
	}
	// Only partner box offices sell it: it is neither sold out nor upcoming
	// here (it owns no seats). A mixed event falls through: its external
	// sessions own no seats, so the rule below speaks of its platform ones.
	if f.FutureExternalSessions >= f.FutureSessions-f.FutureDraftSessions {
		return SalesStateExternal
	}
	switch {
	case f.Selling:
		return SalesStateOnSale
	case !f.PlacesLeft:
		return SalesStateSoldOut
	default:
		return SalesStateUpcoming
	}
}

// hydrateSalesStates fills SalesState, NextSessionAt and SessionCount on the
// given responses from one ListEventSalesFacts round trip. A failed lookup
// logs and leaves SalesState empty rather than failing the list — the
// caller can still show the events, and an empty state is visibly "unknown"
// rather than a wrong answer.
func (h *Handler) hydrateSalesStates(ctx context.Context, responses []eventResponse) {
	if h.eventQueries == nil || len(responses) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(responses))
	for _, r := range responses {
		if id, err := uuid.Parse(r.ID); err == nil {
			ids = append(ids, id)
		}
	}
	facts, err := h.eventQueries.ListEventSalesFacts(ctx, ids)
	if err != nil {
		h.logger.Warn("event: sales-state hydration failed", slog.String("error", err.Error()))
		return
	}
	for i := range responses {
		id, err := uuid.Parse(responses[i].ID)
		if err != nil {
			continue
		}
		f, ok := facts[id]
		responses[i].SalesState = salesStateFor(responses[i].Status, f, ok)
		responses[i].SessionCount = int(f.SessionCount)
		responses[i].NextSessionAt = nil
		if ok && f.NextSessionAt != nil {
			s := f.NextSessionAt.UTC().Format(time.RFC3339)
			responses[i].NextSessionAt = &s
		}
	}
}
