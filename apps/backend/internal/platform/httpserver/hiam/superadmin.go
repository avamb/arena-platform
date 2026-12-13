// superadmin.go implements the platform superadmin console HTTP API (feature #166).
//
// The superadmin console provides read-only cross-tenant views for platform
// operators who need to inspect data across all organizations. Every request
// must carry a mandatory X-Admin-Reason header explaining the business reason
// for the access (audit trail requirement).
//
// Role requirement: platform_superadmin (or admin, which inherits all permissions).
// Permission checked: superadmin.read
//
// Endpoints:
//
//	GET /v1/admin/organizations  — list all organizations (all tenants)
//	GET /v1/admin/orders         — list all checkout sessions (all tenants)
//	GET /v1/admin/tickets        — list all tickets (all tenants)
//	GET /v1/admin/refunds        — list all refunds (all tenants)
//
// Query parameters (all endpoints):
//
//	?org_id=<uuid>   — filter by organization UUID (optional)
//	?limit=<int>     — page size (default 50, max 200)
//	?offset=<int>    — page offset (default 0)
//
// Additional filters:
//
//	GET /v1/admin/orders  — ?state=<state>  (e.g. "completed", "created")
//	GET /v1/admin/tickets — ?status=<status> (e.g. "active", "cancelled")
//	GET /v1/admin/refunds — ?state=<state>  (e.g. "succeeded", "requested")
//
// Every request is recorded in audit_events with:
//
//	action        = "superadmin.<entity>.list"
//	resource_type = "superadmin"
//	resource_id   = "<entity>"
//	metadata      = {"reason": "<X-Admin-Reason>", "filters": {...}}
package hiam

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/barcodes/ean13"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
)

// superadminAdminReasonHeader is the required request header that carries the
// human-readable business reason for the superadmin access (audit trail).
const superadminAdminReasonHeader = "X-Admin-Reason"

// superadminDefaultLimit is the default number of records returned when no
// limit query parameter is specified.
const superadminDefaultLimit = 50

// superadminMaxLimit is the maximum page size accepted by the superadmin endpoints.
const superadminMaxLimit = 200

// superadminOrderSearchMaxLen caps GET /v1/admin/orders?q=; an order number,
// an email or a phone is far shorter.
const superadminOrderSearchMaxLen = 100

// parseSuperadminPagination extracts limit and offset from the request query
// parameters. Returns the validated values or writes an error response and
// returns false for ok.
func parseSuperadminPagination(w http.ResponseWriter, r *http.Request) (limit int32, offset int32, ok bool) {
	limit = superadminDefaultLimit
	offset = 0

	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 1 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.invalid_limit",
				"limit must be a positive integer", r))
			return 0, 0, false
		}
		if n > superadminMaxLimit {
			n = superadminMaxLimit
		}
		limit = int32(n)
	}

	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.invalid_offset",
				"offset must be a non-negative integer", r))
			return 0, 0, false
		}
		offset = int32(n)
	}

	return limit, offset, true
}

// parseSuperadminOrgID parses the optional ?org_id query parameter.
// Returns (nil, true) when absent, (nil, false) with error written when malformed,
// or (&id, true) when present and valid.
func parseSuperadminOrgID(w http.ResponseWriter, r *http.Request) (*uuid.UUID, bool) {
	raw := r.URL.Query().Get("org_id")
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.invalid_org_id",
			"org_id must be a valid UUID", r))
		return nil, false
	}
	return &id, true
}

// requireAdminReason validates the X-Admin-Reason header. Returns the reason
// string on success or writes a 400 error and returns "" on failure.
func requireAdminReason(w http.ResponseWriter, r *http.Request) (string, bool) {
	reason := strings.TrimSpace(r.Header.Get(superadminAdminReasonHeader))
	if reason == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.missing_reason",
			"X-Admin-Reason header is required for superadmin operations", r))
		return "", false
	}
	return reason, true
}

// logSuperadminAudit records the superadmin read in audit_events.
// entity is a short label like "organizations", "orders", "tickets", "refunds".
// filters is a map of the query filters applied (for metadata).
// This is a fire-and-forget write — audit failure is logged but does NOT abort
// the response, since the access has already occurred.
func (h *Handler) logSuperadminAudit(r *http.Request, entity, reason string, filters map[string]any) {
	if h.audit == nil {
		return
	}
	actorID := ""
	actorType := "anonymous"
	if a, ok := auth.ActorFromContext(r.Context()); ok {
		actorID = a.ID
		actorType = "user"
	}

	ev := audit.Event{
		OccurredAt:   time.Now().UTC(),
		ActorType:    actorType,
		ActorID:      actorID,
		Action:       "superadmin." + entity + ".list",
		ResourceType: "superadmin",
		ResourceID:   entity,
		RequestID:    logging.RequestID(r.Context()),
		TraceID:      logging.TraceID(r.Context()),
		IP:           httputil.ExtractClientIP(r),
		Metadata: map[string]any{
			"reason":  reason,
			"filters": filters,
		},
	}

	if err := h.audit.Write(r.Context(), ev); err != nil {
		h.logger.Warn("superadmin: audit write failed",
			slog.String("entity", entity),
			slog.Any("error", err),
		)
	}
}

// HandleSuperadminListOrganizations serves GET /v1/admin/organizations.
// handleSuperadminListOrganizations is the legacy name for this operation.
func (h *Handler) HandleSuperadminListOrganizations(w http.ResponseWriter, r *http.Request) {
	if h.superadminQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("superadmin.unavailable", "superadmin console not configured", r))
		return
	}

	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}

	limit, offset, ok := parseSuperadminPagination(w, r)
	if !ok {
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(search) > 200 {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.invalid_query",
			"q must be at most 200 characters", r))
		return
	}

	rows, err := h.superadminQueries.ListOrganizationsPage(r.Context(), search, limit, offset)
	if err != nil {
		h.logger.Error("superadmin: list organizations failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("superadmin.internal", "failed to list organizations", r))
		return
	}
	total, err := h.superadminQueries.CountOrganizationsPage(r.Context(), search)
	if err != nil {
		h.logger.Error("superadmin: count organizations failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("superadmin.internal", "failed to count organizations", r))
		return
	}

	h.logSuperadminAudit(r, "organizations", reason, map[string]any{
		"q": search, "limit": limit, "offset": offset,
	})

	orgs := make([]map[string]any, 0, len(rows))
	for _, o := range rows {
		m := map[string]any{
			"id":                         o.ID.String(),
			"display_number":             o.DisplayNumber,
			"name":                       o.Name,
			"slug":                       o.Slug,
			"country":                    o.Country,
			"default_locale":             o.DefaultLocale,
			"reservation_ttl_seconds":    o.ReservationTTLSeconds,
			"created_at":                 o.CreatedAt.Format(time.RFC3339),
			"updated_at":                 o.UpdatedAt.Format(time.RFC3339),
			"legal_name":                 o.LegalName,
			"tax_id":                     o.TaxID,
			"tax_id_scheme":              o.TaxIDScheme,
			"registration_number":        o.RegistrationNumber,
			"legal_address_line1":        o.LegalAddressLine1,
			"legal_address_line2":        o.LegalAddressLine2,
			"legal_address_postal_code":  o.LegalAddressPostalCode,
			"legal_address_city":         o.LegalAddressCity,
			"legal_address_country":      o.LegalAddressCountry,
			"contact_email":              o.ContactEmail,
			"contact_phone":              o.ContactPhone,
			"website_url":                o.WebsiteURL,
			"kyb_status":                 o.KybStatus,
			"sender_email":               o.SenderEmail,
			"sender_verification_status": o.SenderVerificationStatus,
		}
		if o.KybVerifiedAt != nil {
			m["kyb_verified_at"] = o.KybVerifiedAt.Format(time.RFC3339)
		} else {
			m["kyb_verified_at"] = nil
		}
		if o.DeletedAt != nil {
			m["deleted_at"] = o.DeletedAt.Format(time.RFC3339)
		} else {
			m["deleted_at"] = nil
		}
		orgs = append(orgs, m)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"organizations": orgs,
		"total":         total,
		"limit":         limit,
		"offset":        offset,
	})
}

// HandleSuperadminListOrders serves GET /v1/admin/orders.
// handleSuperadminListOrders is the legacy name for this operation.
func (h *Handler) HandleSuperadminListOrders(w http.ResponseWriter, r *http.Request) {
	if h.superadminQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("superadmin.unavailable", "superadmin console not configured", r))
		return
	}

	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}

	orgID, ok := parseSuperadminOrgID(w, r)
	if !ok {
		return
	}

	limit, offset, ok := parseSuperadminPagination(w, r)
	if !ok {
		return
	}

	var stateFilter *string
	if v := strings.TrimSpace(r.URL.Query().Get("state")); v != "" {
		stateFilter = &v
	}

	// q finds an order the way support is asked about it: by the number the
	// site shows (orders.system_id), the site's own reference, or the buyer's
	// email, name or phone.
	var search *string
	if v := strings.TrimSpace(r.URL.Query().Get("q")); v != "" {
		if len(v) > superadminOrderSearchMaxLen {
			httputil.WriteJSON(w, http.StatusBadRequest,
				httputil.ErrorEnvelope("superadmin.invalid_search", "q must be at most 100 characters", r))
			return
		}
		search = &v
	}

	// W1-A6d (feature #489, spec §14.2): reads the `orders` aggregate table
	// instead of checkout_sessions, while preserving the response's JSON
	// keys for backward compatibility. user_id has no orders analogue (orders
	// carries customer_id, not a user_id); it is repurposed to surface the
	// buyer's customer_id, which is the closest equivalent identity.
	rows, err := h.superadminQueries.ListAllOrders(r.Context(), orgID, stateFilter, search, limit, offset)
	if err != nil {
		h.logger.Error("superadmin: list orders failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("superadmin.internal", "failed to list orders", r))
		return
	}

	filters := map[string]any{"limit": limit, "offset": offset}
	if orgID != nil {
		filters["org_id"] = orgID.String()
	}
	if stateFilter != nil {
		filters["state"] = *stateFilter
	}
	if search != nil {
		filters["q"] = *search
	}
	h.logSuperadminAudit(r, "orders", reason, filters)

	orders := make([]map[string]any, 0, len(rows))
	for _, o := range rows {
		m := map[string]any{
			"id":             o.ID.String(),
			"system_id":      o.SystemID,
			"org_id":         o.OrgID.String(),
			"org_name":       o.OrgName,
			"channel_id":     o.ChannelID.String(),
			"event_id":       o.EventID.String(),
			"event_name":     o.EventName,
			"reservation_id": o.ReservationID.String(),
			"state":          o.Status,
			"source":         o.Source,
			"external_ref":   o.ExternalRef,
			"buyer_name":     o.BuyerName,
			"buyer_email":    o.BuyerEmail,
			"buyer_phone":    o.BuyerPhone,
			"created_at":     o.CreatedAt.Format(time.RFC3339),
			"updated_at":     o.UpdatedAt.Format(time.RFC3339),
			"total":          o.Total,
			"currency":       o.Currency,
		}
		if o.CustomerID != nil {
			m["user_id"] = o.CustomerID.String()
		} else {
			m["user_id"] = nil
		}
		if o.PaidAt != nil {
			m["completed_at"] = o.PaidAt.Format(time.RFC3339)
		} else {
			m["completed_at"] = nil
		}
		orders = append(orders, m)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"orders": orders,
		"total":  len(orders),
		"limit":  limit,
		"offset": offset,
	})
}

// HandleSuperadminListTickets serves GET /v1/admin/tickets.
// handleSuperadminListTickets is the legacy name for this operation.
func (h *Handler) HandleSuperadminListTickets(w http.ResponseWriter, r *http.Request) {
	if h.superadminQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("superadmin.unavailable", "superadmin console not configured", r))
		return
	}

	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}

	orgID, ok := parseSuperadminOrgID(w, r)
	if !ok {
		return
	}

	limit, offset, ok := parseSuperadminPagination(w, r)
	if !ok {
		return
	}

	var statusFilter *string
	if v := strings.TrimSpace(r.URL.Query().Get("status")); v != "" {
		statusFilter = &v
	}

	// event_id / session_id (reconciliation console, feature TICKET-BOARD):
	// scope the list to one event or one session so an operator can compare
	// Arena against a MACS export for exactly the session they are checking
	// at the door.
	eventID, ok := parseSuperadminOptionalUUID(w, r, "event_id")
	if !ok {
		return
	}
	sessionID, ok := parseSuperadminOptionalUUID(w, r, "session_id")
	if !ok {
		return
	}

	// review_hold=true narrows the list to tickets parked for review.
	reviewHoldOnly := false
	if v := strings.TrimSpace(r.URL.Query().Get("review_hold")); v != "" {
		if v != "true" {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.invalid_review_hold",
				"review_hold must be true when set", r))
			return
		}
		reviewHoldOnly = true
	}

	rows, err := h.superadminQueries.ListTicketsForReconciliation(
		r.Context(), orgID, statusFilter, eventID, sessionID, limit, offset, reviewHoldOnly)
	if err != nil {
		h.logger.Error("superadmin: list tickets failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("superadmin.internal", "failed to list tickets", r))
		return
	}

	filters := map[string]any{"limit": limit, "offset": offset}
	if orgID != nil {
		filters["org_id"] = orgID.String()
	}
	if statusFilter != nil {
		filters["status"] = *statusFilter
	}
	if eventID != nil {
		filters["event_id"] = eventID.String()
	}
	if sessionID != nil {
		filters["session_id"] = sessionID.String()
	}
	if reviewHoldOnly {
		filters["review_hold"] = true
	}
	h.logSuperadminAudit(r, "tickets", reason, filters)

	tickets := make([]map[string]any, 0, len(rows))
	for _, t := range rows {
		m := map[string]any{
			"id":                  t.ID.String(),
			"checkout_session_id": t.CheckoutSessionID.String(),
			"session_id":          t.SessionID.String(),
			"event_id":            t.EventID.String(),
			"status":              t.Status,
			"issued_at":           t.IssuedAt.Format(time.RFC3339),
			"created_at":          t.CreatedAt.Format(time.RFC3339),
			"updated_at":          t.UpdatedAt.Format(time.RFC3339),
		}
		if t.TierID != nil {
			m["tier_id"] = t.TierID.String()
		} else {
			m["tier_id"] = nil
		}
		// category is the ticket tier's display name — nil for an
		// untiered/GA ticket, matching the MACS export's "category" field.
		m["category"] = t.TierName
		if t.HolderEmail != nil {
			m["holder_email"] = *t.HolderEmail
		} else {
			m["holder_email"] = nil
		}
		// AB-49: seat + cancellation/refund record for the support console.
		m["seat_key"] = t.SeatKey
		m["seat_sector"] = t.SeatSector
		m["seat_row"] = t.SeatRow
		m["seat_number"] = t.SeatNumber
		m["cancellation_reason"] = t.CancellationReason
		m["refund_mode"] = t.RefundMode
		m["refund_price"] = t.RefundPrice
		m["review_hold"] = t.ReviewHold
		m["review_hold_reason"] = t.ReviewHoldReason
		if t.RefundID != nil {
			m["refund_id"] = t.RefundID.String()
		} else {
			m["refund_id"] = nil
		}
		m["order_system_id"] = t.OrderSystemID
		// barcode falls back to the derived platform EAN-13 code the same
		// way the MACS export does, so this column always has a value once
		// a ticket exists. Since the "random EAN-13" change this fallback
		// only fires for a legacy pre-#502/un-backfilled ticket — every
		// current issuance path always leaves a stored credential;
		// PlatformCode is the retired deterministic formula kept only as a
		// pure function of system_ticket_id, never persisted state.
		if t.BarcodeStr != nil && *t.BarcodeStr != "" {
			m["barcode"] = *t.BarcodeStr
		} else {
			m["barcode"] = ean13.PlatformCode(t.SystemTicketID)
		}
		if t.CancelledAt != nil {
			m["cancelled_at"] = t.CancelledAt.Format(time.RFC3339)
		} else {
			m["cancelled_at"] = nil
		}
		if t.RefundDate != nil {
			m["refund_date"] = t.RefundDate.Format(time.RFC3339)
		} else {
			m["refund_date"] = nil
		}
		tickets = append(tickets, m)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"tickets": tickets,
		"total":   len(tickets),
		"limit":   limit,
		"offset":  offset,
	})
}

// parseSuperadminOptionalUUID parses an optional UUID query parameter by
// name. Returns (nil, true) when absent, (nil, false) with a 400 written
// when malformed, or (&id, true) when present and valid.
func parseSuperadminOptionalUUID(w http.ResponseWriter, r *http.Request, name string) (*uuid.UUID, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope("superadmin.invalid_"+name,
			name+" must be a valid UUID", r))
		return nil, false
	}
	return &id, true
}

// HandleSuperadminListRefunds serves GET /v1/admin/refunds.
// handleSuperadminListRefunds is the legacy name for this operation.
func (h *Handler) HandleSuperadminListRefunds(w http.ResponseWriter, r *http.Request) {
	if h.superadminQueries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable,
			httputil.ErrorEnvelope("superadmin.unavailable", "superadmin console not configured", r))
		return
	}

	reason, ok := requireAdminReason(w, r)
	if !ok {
		return
	}

	orgID, ok := parseSuperadminOrgID(w, r)
	if !ok {
		return
	}

	limit, offset, ok := parseSuperadminPagination(w, r)
	if !ok {
		return
	}

	var stateFilter *string
	if v := strings.TrimSpace(r.URL.Query().Get("state")); v != "" {
		stateFilter = &v
	}

	rows, err := h.superadminQueries.ListAllRefunds(r.Context(), orgID, stateFilter, limit, offset)
	if err != nil {
		h.logger.Error("superadmin: list refunds failed", slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError,
			httputil.ErrorEnvelope("superadmin.internal", "failed to list refunds", r))
		return
	}

	filters := map[string]any{"limit": limit, "offset": offset}
	if orgID != nil {
		filters["org_id"] = orgID.String()
	}
	if stateFilter != nil {
		filters["state"] = *stateFilter
	}
	h.logSuperadminAudit(r, "refunds", reason, filters)

	refunds := make([]map[string]any, 0, len(rows))
	for _, rf := range rows {
		m := map[string]any{
			"id":                rf.ID.String(),
			"payment_intent_id": nil,
			"org_id":            rf.OrgID.String(),
			"settlement":        rf.Settlement,
			"order_id":          nil,
			"ticket_id":         nil,
			"amount":            rf.Amount,
			"currency":          rf.Currency,
			"state":             rf.State,
			"requested_at":      rf.RequestedAt.Format(time.RFC3339),
			"created_at":        rf.CreatedAt.Format(time.RFC3339),
			"updated_at":        rf.UpdatedAt.Format(time.RFC3339),
		}
		if rf.PaymentIntentID != nil {
			m["payment_intent_id"] = rf.PaymentIntentID.String()
		}
		if rf.OrderID != nil {
			m["order_id"] = rf.OrderID.String()
		}
		if rf.TicketID != nil {
			m["ticket_id"] = rf.TicketID.String()
		}
		if rf.Reason != nil {
			m["reason"] = *rf.Reason
		} else {
			m["reason"] = nil
		}
		if rf.RequestedBy != nil {
			m["requested_by"] = *rf.RequestedBy
		} else {
			m["requested_by"] = nil
		}
		if rf.ProviderRefundID != nil {
			m["provider_refund_id"] = *rf.ProviderRefundID
		} else {
			m["provider_refund_id"] = nil
		}
		if rf.ApprovedAt != nil {
			m["approved_at"] = rf.ApprovedAt.Format(time.RFC3339)
		} else {
			m["approved_at"] = nil
		}
		if rf.SucceededAt != nil {
			m["succeeded_at"] = rf.SucceededAt.Format(time.RFC3339)
		} else {
			m["succeeded_at"] = nil
		}
		refunds = append(refunds, m)
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"refunds": refunds,
		"total":   len(refunds),
		"limit":   limit,
		"offset":  offset,
	})
}
