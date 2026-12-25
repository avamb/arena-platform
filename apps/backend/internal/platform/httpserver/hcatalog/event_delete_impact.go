// event_delete_impact.go — the dry run of deleting an event, and the guard the
// delete itself shares with it (EC-10, spec 35 §6.1).
//
//	GET /v1/organizations/{org_id}/events/{event_id}/delete-impact   (event.delete)
//
// An event that has sold anything — a paid, partially refunded or refunded
// order, or any issued ticket — cannot be deleted: its buyers hold valid
// tickets. The only exit is the archive, which hides the event and leaves the
// tickets alone. The dry run says so BEFORE anybody types a confirmation.
// An event without sales whose buyers hold places or are paying right now is
// not deleted either (event.has_open_orders): the payment would issue tickets
// for an event that is gone.
package hcatalog

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// eventDeleteBlockedPaidOrders is the `blocked` value of the dry run, and the
// tail of the 409 code, when the event has sales. eventDeleteBlockedOpenOrders
// is the same for an event without sales whose buyers are paying right now.
const (
	eventDeleteBlockedPaidOrders = "has_paid_orders"
	eventDeleteBlockedOpenOrders = "has_open_orders"
)

// eventDeleteImpactResponse is the body of the dry run.
type eventDeleteImpactResponse struct {
	EventID    string `json:"event_id"`
	Status     string `json:"status"`
	Sessions   int64  `json:"sessions"`
	PaidOrders int64  `json:"paid_orders"`
	Tickets    int64  `json:"tickets"`
	// Purchases under way: live holds, orders waiting for a payment or a
	// decision, payments that may still succeed.
	LiveHolds    int64  `json:"live_holds"`
	OpenOrders   int64  `json:"open_orders"`
	OpenPayments int64  `json:"open_payments"`
	CanDelete    bool   `json:"can_delete"`
	CanArchive   bool   `json:"can_archive"`
	Blocked      string `json:"blocked"`
}

// eventHasSales reports whether the impact forbids deleting the event.
func eventHasSales(imp gen.EventDeleteImpactRow) bool {
	return imp.PaidOrders > 0 || imp.Tickets > 0
}

// eventDeleteBlock says why the event cannot be deleted, "" when it can. Sales
// come first: they never go away, a purchase under way ends by itself.
func eventDeleteBlock(imp gen.EventDeleteImpactRow) string {
	switch {
	case eventHasSales(imp):
		return eventDeleteBlockedPaidOrders
	case imp.LiveHolds > 0 || imp.OpenOrders > 0 || imp.OpenPayments > 0:
		return eventDeleteBlockedOpenOrders
	}
	return ""
}

// writeEventHasOpenOrders answers 409 event.has_open_orders with the counts.
func writeEventHasOpenOrders(w http.ResponseWriter, r *http.Request, imp gen.EventDeleteImpactRow) {
	httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
		"event.has_open_orders",
		"buyers are paying for this event right now: try again later or archive it instead",
		r,
		map[string]any{
			"live_holds":    imp.LiveHolds,
			"open_orders":   imp.OpenOrders,
			"open_payments": imp.OpenPayments,
			"sessions":      imp.Sessions,
		},
	))
}

// writeEventHasPaidOrders answers 409 event.has_paid_orders with the counts the
// caller needs to explain it.
func writeEventHasPaidOrders(w http.ResponseWriter, r *http.Request, imp gen.EventDeleteImpactRow) {
	httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
		"event.has_paid_orders",
		"an event with paid orders cannot be deleted: archive it instead",
		r,
		map[string]any{
			"paid_orders": imp.PaidOrders,
			"tickets":     imp.Tickets,
			"sessions":    imp.Sessions,
		},
	))
}

// HandleEventDeleteImpact answers what deleting the event would touch and
// whether it is allowed. It writes nothing. An event of another organization
// (or a deleted one) is the route's own 404.
func (h *Handler) HandleEventDeleteImpact(w http.ResponseWriter, r *http.Request) {
	if h.eventQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	eventID, ok := httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	if !h.requireOrgMembership(w, r, h.eventQueries, orgID) {
		return
	}

	ev, err := h.eventQueries.GetEventRaw(ctx, eventID)
	if err != nil || ev.OrgID != orgID || ev.DeletedAt != nil {
		if err == nil || errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("event.not_found", "event not found", r))
			return
		}
		h.logger.Error("event: delete impact load failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"event.delete_impact_failed", "failed to compute the delete impact", r,
		))
		return
	}
	imp, err := h.eventQueries.EventDeleteImpact(ctx, eventID)
	if err != nil {
		h.logger.Error("event: delete impact count failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"event.delete_impact_failed", "failed to compute the delete impact", r,
		))
		return
	}
	out := eventDeleteImpactResponse{
		EventID:    eventID.String(),
		Status:     ev.Status,
		Sessions:   imp.Sessions,
		PaidOrders: imp.PaidOrders,
		Tickets:    imp.Tickets,

		LiveHolds:    imp.LiveHolds,
		OpenOrders:   imp.OpenOrders,
		OpenPayments: imp.OpenPayments,

		CanArchive: IsValidEventTransition(ev.Status, "archived"),
		Blocked:    eventDeleteBlock(imp),
	}
	out.CanDelete = out.Blocked == ""
	httputil.WriteJSON(w, http.StatusOK, out)
}
