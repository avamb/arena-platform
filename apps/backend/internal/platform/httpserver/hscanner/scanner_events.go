// scanner_events.go — Bil24-compatible scanner event publishing (feature #143).
//
// Ticket lifecycle events are published to the outbox table whenever a ticket
// changes state. The payload schema follows the Bil24 order/ticket domain model
// so that Bil24-compatible scanner services can consume the events directly.
//
// Events published:
//
//	v1.scanner.ticket.issued   — ticket created after successful checkout
//	v1.scanner.ticket.revoked  — ticket cancelled (e.g. admin action)
//	v1.scanner.ticket.refunded — ticket cancelled as part of a provider refund
//
// In addition to the Bil24-compatible scanner.* events above, the generic
// scanner-relevant outbox events for the webhook event catalog (feature S-1)
// are also emitted from this file:
//
//	v1.ticket.refunded   — per-ticket cancellation on a provider refund
//	v1.ticket.revoked    — per-ticket cancellation on complimentary revocation
//	v1.session.cancelled — session status transition to "cancelled"
//
// Publishing is best-effort: errors are logged but never propagate to the HTTP
// caller. This keeps the ticket issuance and refund webhook paths clean even
// when the outbox writer or database is temporarily unavailable.
//
// Bil24 compatibility note: Bil24 uses two primary order statuses —
//   - "PAID"      → ticket is valid and scannable
//   - "CANCELLED" → ticket is no longer valid; scanners must reject it
//
// These string values are embedded in the bil24_order_status field of every
// scanner event payload so that legacy Bil24 scanner software can consume
// our events without modification.
package hscanner

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

// ─────────────────────────────────────────────────────────────────────────────
// Event type constants (Bil24-compatible)
// ─────────────────────────────────────────────────────────────────────────────

// Scanner event type identifiers. These string constants are written to the
// outbox event_type column and form the stable webhook contract that scanner
// subscribers filter on.
//
// Naming convention: v1.<domain>.<entity>.<action>
const (
	// ScannerEventTicketIssued is published when a new ticket is created after
	// a successful checkout. Corresponds to Bil24 order status "PAID".
	ScannerEventTicketIssued = "v1.scanner.ticket.issued"

	// ScannerEventTicketRevoked is published when a ticket is cancelled for a
	// reason other than a provider refund (e.g. admin action, expired hold).
	// Corresponds to Bil24 order status "CANCELLED".
	ScannerEventTicketRevoked = "v1.scanner.ticket.revoked"

	// ScannerEventTicketRefunded is published when a payment refund succeeds
	// and the linked tickets are cancelled as a result. Carries refund metadata
	// (amount, currency, refund_id) alongside the Bil24 cancellation signal.
	ScannerEventTicketRefunded = "v1.scanner.ticket.refunded"

	// TicketRefundedEventType is the generic per-ticket cancellation event
	// emitted whenever a provider refund finalizes successfully and the linked
	// tickets are cancelled.  Distinct from ScannerEventTicketRefunded
	// (single-event-per-refund, Bil24-shaped payload): this event is emitted
	// once per cancelled ticket and uses the ticket aggregate.
	TicketRefundedEventType = "v1.ticket.refunded"

	// TicketRevokedEventType is the per-ticket revocation event emitted when
	// a complimentary issuance is revoked.  Differs from the refunded variant
	// because no payment refund is involved.
	TicketRevokedEventType = "v1.ticket.revoked"

	// TicketCancelledEventType is the per-ticket event emitted when an
	// operator cancels a ticket from the admin (AB-49). The ticket stops
	// admitting IMMEDIATELY — the money decision (refund_mode) travels in
	// the payload but never gates this event. AB-50 consumes it to notify
	// the external scanning service (MACS).
	TicketCancelledEventType = "v1.ticket.cancelled"

	// SessionCancelledEventType is emitted once when a session transitions
	// to the "cancelled" status (regardless of how many tickets are attached).
	SessionCancelledEventType = "v1.session.cancelled"
)

// Generic aggregate-type constants for the webhook event catalog.
const (
	// TicketAggregateType is the aggregate_type column value for ticket-scoped
	// outbox events (v1.ticket.*).  Distinct from ScannerAggregateType, which
	// is reserved for Bil24-shaped scanner.* events.
	TicketAggregateType = "ticket"

	// SessionAggregateType is the aggregate_type column value for
	// session-scoped outbox events (v1.session.*).
	SessionAggregateType = "session"
)

// ScannerAggregateType is the aggregate_type value written to the outbox for
// all scanner-domain events. Outbox dispatchers route events to scanner
// webhook subscribers by matching this aggregate type.
const ScannerAggregateType = "scanner.ticket"

// ─────────────────────────────────────────────────────────────────────────────
// Payload builders
// ─────────────────────────────────────────────────────────────────────────────

// BuildTicketIssuedPayload constructs the Bil24-compatible JSON payload for a
// ticket issuance event. The payload includes the full ticket identity, the
// Bil24 order status ("PAID"), and the issuance timestamp in RFC3339 format.
//
// Optional fields (tier_id, holder_email) are omitted when nil so that the
// JSON payload stays minimal for external-platform and guest-list barcodes.
//
// SEAT-C3 (feature #311): seat_key / seat_sector / seat_row / seat_number
// are additive fields populated for tickets issued from an assigned-seats
// reservation. GA tickets omit all four keys so scanner subscribers that
// don't understand seating keep working unchanged.
func BuildTicketIssuedPayload(t gen.TicketRow) map[string]any {
	payload := map[string]any{
		"ticket_id":           t.ID.String(),
		"checkout_session_id": t.CheckoutSessionID.String(),
		"session_id":          t.SessionID.String(),
		"status":              t.Status, // platform status: "active"
		"bil24_order_status":  "PAID",   // Bil24-compatible status for issued tickets
		"issued_at":           t.IssuedAt.UTC().Format(time.RFC3339),
	}
	if t.TierID != nil {
		payload["tier_id"] = t.TierID.String()
	}
	if t.HolderEmail != nil {
		payload["holder_email"] = *t.HolderEmail
	}
	if t.SeatKey != nil {
		payload["seat_key"] = *t.SeatKey
	}
	if t.SeatSector != nil {
		payload["seat_sector"] = *t.SeatSector
	}
	if t.SeatRow != nil {
		payload["seat_row"] = *t.SeatRow
	}
	if t.SeatNumber != nil {
		payload["seat_number"] = *t.SeatNumber
	}
	return payload
}

// BuildTicketRevokedPayload constructs the Bil24-compatible payload for a
// generic ticket revocation event (non-refund cancellations).
// reason is a short lower-snake-case string, e.g. "admin_cancel".
func BuildTicketRevokedPayload(ticketID, checkoutSessionID, reason string) map[string]any {
	return map[string]any{
		"ticket_id":           ticketID,
		"checkout_session_id": checkoutSessionID,
		"reason":              reason,
		"bil24_order_status":  "CANCELLED",
		"revoked_at":          time.Now().UTC().Format(time.RFC3339),
	}
}

// BuildTicketRefundedPayload constructs the Bil24-compatible payload for a
// refund-driven ticket cancellation. It extends the cancellation signal with
// financial context — refund_id, amount in minor units, and currency code —
// so that scanner services can reconcile refund events against order records.
func BuildTicketRefundedPayload(checkoutSessionID, refundID, currency string, amount int64) map[string]any {
	return map[string]any{
		"checkout_session_id": checkoutSessionID,
		"refund_id":           refundID,
		"amount":              amount,
		"currency":            currency,
		"bil24_order_status":  "CANCELLED",
		"refunded_at":         time.Now().UTC().Format(time.RFC3339),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Publishing helpers
// ─────────────────────────────────────────────────────────────────────────────

// PublishScannerEvent appends a single scanner event to the outbox table using
// a short-lived transaction on the server pool. The call is best-effort: any
// error is logged and the method returns without surfacing the failure to the
// HTTP caller.
//
// Silently no-ops when h.pool or h.outboxWriter is nil (e.g. in tests where
// the outbox pipeline is not wired up, or in environments where the scanner
// integration is disabled).
func (h *Handler) PublishScannerEvent(ctx context.Context, event outbox.Event) {
	if h.pool == nil || h.outboxWriter == nil {
		return
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		h.logger.Warn("scanner: begin tx for outbox event",
			slog.String("event_type", event.EventType),
			slog.String("error", err.Error()),
		)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if err := h.outboxWriter.Append(ctx, tx, event); err != nil {
		h.logger.Warn("scanner: append outbox event",
			slog.String("event_type", event.EventType),
			slog.String("error", err.Error()),
		)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		h.logger.Warn("scanner: commit outbox event",
			slog.String("event_type", event.EventType),
			slog.String("error", err.Error()),
		)
	}
}

// PublishTicketIssuedEvents publishes ScannerEventTicketIssued to the outbox
// for each ticket in the slice. Called by issueTicketsForCheckout immediately
// after new tickets are inserted (not during idempotent replay — existing
// tickets have already generated their issued events on first insertion).
func (h *Handler) PublishTicketIssuedEvents(ctx context.Context, tickets []gen.TicketRow) {
	for _, t := range tickets {
		h.PublishScannerEvent(ctx, outbox.Event{
			AggregateType: ScannerAggregateType,
			AggregateID:   t.ID.String(),
			EventType:     ScannerEventTicketIssued,
			Payload:       BuildTicketIssuedPayload(t),
		})
	}
}

// PublishTicketRefundedEvents publishes ScannerEventTicketRefunded to the
// outbox when a refund webhook confirms that a payment was refunded and the
// linked tickets have been cancelled. Called by handleRefundWebhook on the
// "succeeded" transition after CancelTicketsByCheckoutSession completes.
func (h *Handler) PublishTicketRefundedEvents(ctx context.Context, checkoutSessionID, refundID, currency string, amount int64) {
	h.PublishScannerEvent(ctx, outbox.Event{
		AggregateType: ScannerAggregateType,
		AggregateID:   refundID,
		EventType:     ScannerEventTicketRefunded,
		Payload:       BuildTicketRefundedPayload(checkoutSessionID, refundID, currency, amount),
	})
}

// ─────────────────────────────────────────────────────────────────────────────
// Generic webhook catalog events (feature S-1)
// ─────────────────────────────────────────────────────────────────────────────

// BuildTicketRefundedV1Payload constructs the per-ticket payload for the
// generic v1.ticket.refunded webhook event.
func BuildTicketRefundedV1Payload(ticketID, checkoutSessionID, refundID, currency string, amount int64) map[string]any {
	return map[string]any{
		"ticket_id":           ticketID,
		"checkout_session_id": checkoutSessionID,
		"refund_id":           refundID,
		"amount":              amount,
		"currency":            currency,
		"refunded_at":         time.Now().UTC().Format(time.RFC3339),
	}
}

// BuildTicketRevokedV1Payload constructs the per-ticket payload for the
// generic v1.ticket.revoked webhook event (complimentary revocation path).
func BuildTicketRevokedV1Payload(ticketID, complimentaryIssuanceID, reason string) map[string]any {
	payload := map[string]any{
		"ticket_id":  ticketID,
		"reason":     reason,
		"revoked_at": time.Now().UTC().Format(time.RFC3339),
	}
	if complimentaryIssuanceID != "" {
		payload["complimentary_issuance_id"] = complimentaryIssuanceID
	}
	return payload
}

// BuildSessionCancelledPayload constructs the payload for v1.session.cancelled.
func BuildSessionCancelledPayload(sessionID, eventID, previousStatus string) map[string]any {
	payload := map[string]any{
		"session_id":   sessionID,
		"status":       "cancelled",
		"cancelled_at": time.Now().UTC().Format(time.RFC3339),
	}
	if eventID != "" {
		payload["event_id"] = eventID
	}
	if previousStatus != "" {
		payload["previous_status"] = previousStatus
	}
	return payload
}

// PublishTicketRefundedV1Events emits one v1.ticket.refunded outbox event per
// cancelled ticket after a refund finalization succeeds.  Aggregate is "ticket"
// and the aggregate_id is the ticket UUID, so webhook subscribers can fan-out
// by ticket aggregate.  Called by handleRefundWebhook on the "succeeded"
// transition once the linked tickets have been listed.
func (h *Handler) PublishTicketRefundedV1Events(ctx context.Context, ticketIDs []string, checkoutSessionID, refundID, currency string, amount int64) {
	for _, tid := range ticketIDs {
		h.PublishScannerEvent(ctx, outbox.Event{
			AggregateType: TicketAggregateType,
			AggregateID:   tid,
			EventType:     TicketRefundedEventType,
			Payload:       BuildTicketRefundedV1Payload(tid, checkoutSessionID, refundID, currency, amount),
		})
	}
}

// PublishTicketRevokedV1Events emits one v1.ticket.revoked outbox event per
// ticket revoked as part of a complimentary issuance revocation.  Called from
// handleRevokeComplimentaryIssuance after the revocation transaction commits.
func (h *Handler) PublishTicketRevokedV1Events(ctx context.Context, ticketIDs []string, complimentaryIssuanceID, reason string) {
	for _, tid := range ticketIDs {
		h.PublishScannerEvent(ctx, outbox.Event{
			AggregateType: TicketAggregateType,
			AggregateID:   tid,
			EventType:     TicketRevokedEventType,
			Payload:       BuildTicketRevokedV1Payload(tid, complimentaryIssuanceID, reason),
		})
	}
}

// BuildTicketCancelledPayload constructs the payload for v1.ticket.cancelled
// (AB-49 operator cancellation). seat_key is present for assigned-seat
// tickets so the scanning service can invalidate by place as well as id.
func BuildTicketCancelledPayload(ticketID, sessionID, seatKey, reason, refundMode string) map[string]any {
	payload := map[string]any{
		"ticket_id":    ticketID,
		"session_id":   sessionID,
		"reason":       reason,
		"refund_mode":  refundMode,
		"cancelled_at": time.Now().UTC().Format(time.RFC3339),
	}
	if seatKey != "" {
		payload["seat_key"] = seatKey
	}
	return payload
}

// AppendTicketCancelledEventTx writes one v1.ticket.cancelled outbox event
// for a cancelled ticket (AB-49) on the CANCELLATION's own transaction, so
// the cancellation and its event commit together or not at all. It is the
// only writer of v1.ticket.cancelled. An error must roll the cancellation
// back. Without an outbox writer (unit-test servers) it writes nothing.
func (h *Handler) AppendTicketCancelledEventTx(ctx context.Context, tx pgx.Tx, ticket gen.TicketRow, reason, refundMode string) error {
	if h.outboxWriter == nil {
		return nil
	}
	seatKey := ""
	if ticket.SeatKey != nil {
		seatKey = *ticket.SeatKey
	}
	return h.outboxWriter.Append(ctx, tx, outbox.Event{
		AggregateType: TicketAggregateType,
		AggregateID:   ticket.ID.String(),
		EventType:     TicketCancelledEventType,
		Payload: BuildTicketCancelledPayload(
			ticket.ID.String(), ticket.SessionID.String(), seatKey, reason, refundMode,
		),
	})
}

// AppendTicketRefundedV1EventsTx writes one v1.ticket.refunded outbox event
// per ticket on the caller's transaction (the refund engine's publish claim),
// so the claim and the events commit together. Without an outbox writer it
// writes nothing.
func (h *Handler) AppendTicketRefundedV1EventsTx(ctx context.Context, tx pgx.Tx, ticketIDs []string, checkoutSessionID, refundID, currency string, amount int64) error {
	if h.outboxWriter == nil {
		return nil
	}
	for _, tid := range ticketIDs {
		if err := h.outboxWriter.Append(ctx, tx, outbox.Event{
			AggregateType: TicketAggregateType,
			AggregateID:   tid,
			EventType:     TicketRefundedEventType,
			Payload:       BuildTicketRefundedV1Payload(tid, checkoutSessionID, refundID, currency, amount),
		}); err != nil {
			return err
		}
	}
	return nil
}

// AppendInboundRefundEventsTx writes the events of a full inbound provider
// refund (the legacy refund webhook) on the cancellation's transaction: the
// Bil24-shaped v1.scanner.ticket.refunded once per refund and
// v1.ticket.refunded once per cancelled ticket. Without an outbox writer it
// writes nothing.
func (h *Handler) AppendInboundRefundEventsTx(ctx context.Context, tx pgx.Tx, ticketIDs []string, checkoutSessionID, refundID, currency string, amount int64) error {
	if h.outboxWriter == nil {
		return nil
	}
	if err := h.outboxWriter.Append(ctx, tx, outbox.Event{
		AggregateType: ScannerAggregateType,
		AggregateID:   refundID,
		EventType:     ScannerEventTicketRefunded,
		Payload:       BuildTicketRefundedPayload(checkoutSessionID, refundID, currency, amount),
	}); err != nil {
		return err
	}
	return h.AppendTicketRefundedV1EventsTx(ctx, tx, ticketIDs, checkoutSessionID, refundID, currency, amount)
}

// PublishSessionCancelledEvent emits a single v1.session.cancelled outbox event
// when a session status transitions to "cancelled".  Called from
// handleUpdateSession after the UPDATE succeeds, but only when the status
// actually changed from a non-cancelled state.
func (h *Handler) PublishSessionCancelledEvent(ctx context.Context, sessionID, eventID, previousStatus string) {
	h.PublishScannerEvent(ctx, outbox.Event{
		AggregateType: SessionAggregateType,
		AggregateID:   sessionID,
		EventType:     SessionCancelledEventType,
		Payload:       BuildSessionCancelledPayload(sessionID, eventID, previousStatus),
	})
}
