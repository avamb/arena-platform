// Package horders implements the org-scoped order read/cancel surface
// (W1-A6d, feature #489, spec §14.2):
//
//	GET  /v1/organizations/{org_id}/orders             — search / list
//	GET  /v1/organizations/{org_id}/orders/{id}         — detail (items/events/tickets)
//	POST /v1/organizations/{org_id}/orders/{id}/cancel  — cancel a pending order
//
// List/Get require the `order.read` permission; Cancel requires `order.write`.
// Every route is additionally scoped via GetOrderByID's own org_id predicate,
// so an id belonging to another organization is indistinguishable from a
// missing one (404), matching the tenant-isolation rule used across the rest
// of the org-scoped surface (hcustomers, hcatalog, ...).
package horders

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

const (
	defaultLimit = 50
	maxLimit     = 200
)

// TxStarter is the narrow transaction-starting surface HandleCancel needs to
// release the order's hold via hcheckout.ReleaseHold.
type TxStarter interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Handler holds the shared dependencies for the orders read/cancel handlers.
type Handler struct {
	queries *gen.Queries
	pool    TxStarter
	logger  *slog.Logger
}

// New constructs a Handler. A nil queries/pool is allowed; handlers self-gate
// with a 503 dependency.database_unavailable envelope.
func New(queries *gen.Queries, pool TxStarter, logger *slog.Logger) *Handler {
	return &Handler{queries: queries, pool: pool, logger: logger}
}

// orderSummary is the shape returned for one order by both the list and
// detail endpoints.
func orderSummary(o gen.OrderRow) map[string]any {
	m := map[string]any{
		"id":                  o.ID.String(),
		"system_id":           o.SystemID,
		"org_id":              o.OrgID.String(),
		"channel_id":          o.ChannelID.String(),
		"event_id":            o.EventID.String(),
		"session_id":          o.SessionID.String(),
		"checkout_session_id": o.CheckoutSessionID.String(),
		"reservation_id":      o.ReservationID.String(),
		"source":              o.Source,
		"status":              o.Status,
		"currency":            o.Currency,
		"subtotal":            o.Subtotal,
		"discount":            o.Discount,
		"charge":              o.Charge,
		"total":               o.Total,
		"charge_percent_bp":   o.ChargePercentBP,
		"buyer_name":          o.BuyerName,
		"buyer_email":         o.BuyerEmail,
		"buyer_phone":         o.BuyerPhone,
		"payment_method":      o.PaymentMethod,
		"external_ref":        o.ExternalRef,
		"is_test":             o.IsTest,
		"created_at":          o.CreatedAt.Format(time.RFC3339),
		"updated_at":          o.UpdatedAt.Format(time.RFC3339),
	}
	if o.CustomerID != nil {
		m["customer_id"] = o.CustomerID.String()
	} else {
		m["customer_id"] = nil
	}
	if o.PromoCodeID != nil {
		m["promo_code_id"] = o.PromoCodeID.String()
	} else {
		m["promo_code_id"] = nil
	}
	if o.PaidAt != nil {
		m["paid_at"] = o.PaidAt.Format(time.RFC3339)
	} else {
		m["paid_at"] = nil
	}
	if o.CancelledAt != nil {
		m["cancelled_at"] = o.CancelledAt.Format(time.RFC3339)
	} else {
		m["cancelled_at"] = nil
	}
	if o.ExpiresAt != nil {
		m["expires_at"] = o.ExpiresAt.Format(time.RFC3339)
	} else {
		m["expires_at"] = nil
	}
	return m
}

// HandleList serves GET /v1/organizations/{org_id}/orders (EC-04, spec 35
// §5.5). Filters: q (one value classified into barcode / order number /
// e-mail / phone / name similarity — see classifyQuery), tab (recent |
// paid | unpaid | refunds — see tabFilter), status, session_id, event_id, from/to
// (RFC3339 created_at range), session_from/session_to (RFC3339 range of the session start), plus limit/offset paging with total_count.
func (h *Handler) HandleList(w http.ResponseWriter, r *http.Request) {
	if h.queries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("dependency.database_unavailable", "orders store not configured", r))
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	limit, offset, ok := parsePagination(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) > 200 {
		httputil.WriteJSON(w, http.StatusBadRequest,
			httputil.ErrorEnvelope("orders.invalid_query", "q must be at most 200 characters", r))
		return
	}
	tab, ok := tabFilter(r.URL.Query().Get("tab"))
	if !ok {
		httputil.WriteJSON(w, http.StatusBadRequest,
			httputil.ErrorEnvelope("orders.invalid_tab", "tab must be recent, paid, unpaid or refunds", r))
		return
	}
	params := gen.OrderSearchParams{
		OrgID:  orgID,
		Status: strings.TrimSpace(r.URL.Query().Get("status")),
		Tab:    tab,
	}
	classifyQuery(q).apply(&params)

	params.SessionID, ok = h.scopedIDParam(w, r, orgID, "session_id", h.orgOwnsSession)
	if !ok {
		return
	}
	params.EventID, ok = h.scopedIDParam(w, r, orgID, "event_id", h.orgOwnsEvent)
	if !ok {
		return
	}
	if params.From, ok = parseTimeParam(w, r, "from"); !ok {
		return
	}
	if params.To, ok = parseTimeParam(w, r, "to"); !ok {
		return
	}
	// EC-V3: the show's date range, next to the order-date range above.
	if params.SessionFrom, ok = parseTimeParam(w, r, "session_from"); !ok {
		return
	}
	if params.SessionTo, ok = parseTimeParam(w, r, "session_to"); !ok {
		return
	}

	rows, err := h.queries.SearchOrdersByOrg(r.Context(), params, limit, offset)
	if err != nil {
		h.logger.Error("horders: list failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to list orders", r))
		return
	}
	total, err := h.queries.CountOrdersByOrg(r.Context(), params)
	if err != nil {
		h.logger.Error("horders: count failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to count orders", r))
		return
	}

	ids := make([]uuid.UUID, 0, len(rows))
	for _, o := range rows {
		ids = append(ids, o.ID)
	}
	letters := h.listDeliveryStates(r.Context(), ids) // letters.go
	failedLetters := h.failedLetterOrders(r.Context(), rows)
	notIssued := h.ticketsNotIssued(r.Context(), ids...)
	cards := h.listTicketCards(r.Context(), ids)   // list_cards.go
	goods := h.orderGoods(r.Context(), orgID, ids) // goods.go
	out := make([]map[string]any, 0, len(rows))
	for _, o := range rows {
		m := orderSummary(o.OrderRow)
		m["delivery_state"] = deliveryNone
		if st, ok := letters[o.ID]; ok {
			m["delivery_state"] = st
		}
		m["letter_failed"] = failedLetters[o.ID]
		m["tickets_not_issued_reason"] = notIssued[o.ID]
		m["tickets"] = cards[o.ID]
		m["goods"] = goods[o.ID]
		m["event_name"] = o.EventName
		m["session_start_at"] = o.SessionStartAt.UTC().Format(time.RFC3339)
		m["session_timezone"] = o.SessionTimezone
		out = append(out, m)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"orders":      out,
		"limit":       limit,
		"offset":      offset,
		"total_count": total,
		"has_more":    int64(offset)+int64(len(out)) < total,
	})
}

// HandleGet serves GET /v1/organizations/{org_id}/orders/{id} — order detail
// including its line items, audit-trail events, issued tickets (with
// category, price, EAN-13 and entry time), per-ticket delivery, the payment
// behind the order, the unpaid reason and the sales channel (EC-05).
func (h *Handler) HandleGet(w http.ResponseWriter, r *http.Request) {
	if h.queries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("dependency.database_unavailable", "orders store not configured", r))
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	orderID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	// GetOrderByID is org-scoped: an id belonging to another org comes back
	// as pgx.ErrNoRows, indistinguishable from a truly missing order.
	order, err := h.queries.GetOrderByID(r.Context(), orderID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound,
				httputil.ErrorEnvelope("orders.not_found", "order not found", r))
			return
		}
		h.logger.Error("horders: get failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to load order", r))
		return
	}

	itemRows, err := h.queries.ListOrderItemsByOrder(r.Context(), orderID)
	if err != nil {
		h.logger.Error("horders: list items failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to load order items", r))
		return
	}

	items := make([]map[string]any, 0, len(itemRows))
	for _, it := range itemRows {
		item := map[string]any{
			"id":         it.ID.String(),
			"ordinal":    it.Ordinal,
			"kind":       it.Kind,
			"tier_id":    it.TierID.String(),
			"unit_price": it.UnitPrice,
			"discount":   it.Discount,
			"charge":     it.Charge,
			"total":      it.Total,
		}
		if it.SessionSeatID != nil {
			item["session_seat_id"] = it.SessionSeatID.String()
		} else {
			item["session_seat_id"] = nil
		}
		if it.TicketID != nil {
			item["ticket_id"] = it.TicketID.String()
		} else {
			item["ticket_id"] = nil
		}
		items = append(items, item)
	}

	// Tickets, delivery, payment and channel (EC-05) — see detail.go.
	extras, err := h.loadDetailExtras(r.Context(), order)
	if err != nil {
		h.logger.Error("horders: load tickets failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to load order tickets", r))
		return
	}

	// Event name, session start and the venue's zone (0-2): the card carries
	// them itself, so a client never borrows them from the list row.
	facts, err := h.queries.GetOrderEventFacts(r.Context(), orderID, orgID)
	if err != nil {
		h.logger.Error("horders: load event facts failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to load order event", r))
		return
	}

	eventRows, err := h.queries.ListOrderEventsByOrder(r.Context(), orderID)
	if err != nil {
		h.logger.Error("horders: list events failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to load order events", r))
		return
	}
	events := make([]map[string]any, 0, len(eventRows))
	for _, e := range eventRows {
		events = append(events, map[string]any{
			"id":         e.ID.String(),
			"type":       e.Type,
			"actor":      e.Actor,
			"payload":    json.RawMessage(e.Payload),
			"created_at": e.CreatedAt.Format(time.RFC3339),
		})
	}

	resp := orderSummary(order)
	// Keep the card readable on a failed lookup, but never report a false zero.
	refunded, cashback, err := refunds.OrderRefundTotals(r.Context(), h.queries.DB(), orderID, orgID)
	if err != nil {
		h.logger.Error("horders: load refunded amount failed", slog.Any("error", err))
		resp["refunded_minor"] = nil
		resp["referral_cashback_minor"] = nil
	} else {
		resp["refunded_minor"] = refunded
		resp["referral_cashback_minor"] = cashback
	}
	resp["event_name"] = facts.EventName
	resp["session_start_at"] = facts.SessionStartAt.UTC().Format(time.RFC3339)
	resp["venue_timezone"] = facts.VenueTimezone
	resp["items"] = items
	resp["tickets"] = extras.tickets
	resp["goods"] = h.orderGoods(r.Context(), orgID, []uuid.UUID{orderID})[orderID]
	resp["events"] = events
	resp["delivery"] = extras.delivery
	resp["delivery_state"] = extras.state
	resp["payment"] = extras.payment
	resp["unpaid_reason"] = extras.reason
	resp["tickets_not_issued_reason"] = h.ticketsNotIssued(r.Context(), order.ID)[order.ID]
	resp["channel"] = extras.channel
	resp["letters"] = extras.letters
	resp["letter_failed"] = anyLetterFailed(extras.letters)
	resp["referral"] = h.loadOrderReferral(r.Context(), order) // referral.go
	h.addRecipients(r.Context(), order.ID, extras.delivery)    // letters.go
	resp["refund_letter"] = h.refundLetter(r.Context(), order.ID)
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// HandleCancel serves POST /v1/organizations/{org_id}/orders/{id}/cancel.
// Only a pending_payment order can be cancelled (ordering.Cancel's guard);
// anything else answers 409 orders.invalid_transition. A successful
// cancellation also releases the order's hold via hcheckout.ReleaseHold —
// ordering.Cancel only flips the order's own status/audit-trail, it never
// touches reservations (spec §14.1).
func (h *Handler) HandleCancel(w http.ResponseWriter, r *http.Request) {
	if h.queries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("dependency.database_unavailable", "orders store not configured", r))
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	orderID, ok := httputil.UUIDPathParam(w, r, "id")
	if !ok {
		return
	}

	_, err := h.queries.GetOrderByID(r.Context(), orderID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound,
				httputil.ErrorEnvelope("orders.not_found", "order not found", r))
			return
		}
		h.logger.Error("horders: cancel lookup failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to load order", r))
		return
	}

	actorLabel := ordering.ActorSystem
	if a, ok := auth.ActorFromContext(r.Context()); ok && a.ID != "" {
		actorLabel = "user:" + a.ID
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	updated, err := ordering.Cancel(r.Context(), h.queries, ordering.CancelInput{
		OrderID: orderID,
		OrgID:   orgID,
		Actor:   actorLabel,
		Reason:  strings.TrimSpace(body.Reason),
	})
	if err != nil {
		if errors.Is(err, ordering.ErrInvalidTransition) {
			httputil.WriteJSON(w, http.StatusConflict,
				httputil.ErrorEnvelope("orders.invalid_transition", "order cannot be cancelled from its current status", r))
			return
		}
		h.logger.Error("horders: cancel failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("orders.internal", "failed to cancel order", r))
		return
	}

	// Cancel is idempotent, so a retry after a failed release reaches this step again.
	if _, relErr := hcheckout.ReleaseHold(r.Context(), h.pool, h.queries, updated.ReservationID); relErr != nil {
		var notReleasable *hcheckout.NotReleasableError
		if !errors.As(relErr, &notReleasable) && !errors.Is(relErr, hcheckout.ErrHoldNotFound) {
			h.logger.Error("horders: release hold failed", slog.Any("error", relErr), slog.String("order_id", orderID.String()))
			// The order is cancelled either way. Only goods of a shared cart left
			// open make this a failure the caller has to retry.
			open, openErr := shop.HoldHasOpenLinkedShopOrder(r.Context(), h.queries, updated.ReservationID)
			if openErr != nil || open {
				httputil.WriteJSON(w, http.StatusInternalServerError,
					httputil.ErrorEnvelope("orders.internal", "order cancelled but hold release failed, retry cancellation", r))
				return
			}
		}
	}

	httputil.WriteJSON(w, http.StatusOK, orderSummary(updated))
}
