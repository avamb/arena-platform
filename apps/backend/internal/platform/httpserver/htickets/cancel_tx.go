// cancel_tx.go carries the AB-49 cancellation TRANSACTION, extracted out of
// HandleCancelTicket by feature #509 (W1-B8, spec §7.13) so a second,
// non-HTTP caller — the Bil24-compatible gateway's REFUND_TICKET command —
// runs byte-for-byte the same inventory/gate/audit steps instead of a
// parallel re-implementation.
//
// Two surfaces live here:
//
//   - CancelTicketTx — the transaction itself. It returns a
//     *CancelTicketError carrying the HTTP status + error code each step
//     used to write directly, so HandleCancelTicket keeps its exact
//     per-step response mapping and no HTTP concern leaks into the core.
//   - RefundTicketForGateway — the gateway entry point: cancel with
//     refund_mode=manual under a `gateway:<fid>` audit actor, record the
//     refund_price, and project the consequence onto the ORDER aggregate
//     (orders.status → refunded / partially_refunded plus an
//     order_events.ticket_refunded row).
package htickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// CancelTicketParams is the input of CancelTicketTx. ActorType/ActorID name
// the audit principal: ("user", <uuid>) for the operator endpoint and
// ("system", "") for the Bil24 gateway.
type CancelTicketParams struct {
	TicketID     uuid.UUID
	Reason       string
	RefundMode   string
	RefundAmount *int64
	ActorType    string
	// ActorID MUST be a UUID string or empty: audit_events.actor_id is a
	// nullable uuid column and the writer casts with NULLIF($3,'')::uuid, so
	// any other value aborts the whole cancel transaction with SQLSTATE 22P02.
	ActorID string
	// ActorLabel is a non-UUID principal name (the Bil24 gateway's
	// "gateway:<fid>", spec §7.13). It cannot live in actor_id, so it is
	// recorded as audit metadata "actor" instead. Empty for operator calls.
	ActorLabel string
	// Refund, when non-nil, is the refund decision recorded INSIDE the
	// cancellation transaction: the ticket's refund record and, for a
	// positive amount, the external row in the refunds registry. A
	// cancelled ticket and the money arena says went back can then never
	// disagree, and the v1.ticket.cancelled consumers (the site webhook
	// carries refund_price) never observe the ticket without its amount.
	Refund *CancelRefundRecord
	// RefundID, when non-nil, is a refund arena drove through the payment
	// provider and the provider already ACCEPTED (the refund engine, PAY-03:
	// money first, then the ticket). The cancellation links the ticket to it
	// (tickets.refund_id) and stamps refund_date and refund_price
	// (RefundAmount) in the same transaction. Mutually exclusive with Refund,
	// which books money a seller returned outside arena.
	RefundID *uuid.UUID
	// ScanGuard applies the scanned-ticket rule inside the cancellation
	// transaction (the operator route): refund_mode manual or automatic is
	// refused for a ticket scanned at the gate. manual (money returned
	// outside arena) passes on a live superadmin exception and spends it
	// here; automatic (a refund through the provider) never takes one, an
	// exception is honoured only by the organization's per-ticket route.
	ScanGuard bool
}

// CancelRefundRecord is the refund decision CancelTicketTx records with the
// cancellation. The money itself was returned outside arena (settlement
// 'external'); arena books the fact.
type CancelRefundRecord struct {
	// Date is stamped on tickets.refund_date.
	Date time.Time
	// Price is the refunded amount in MINOR units, or nil when the amount
	// is not decided yet. Zero is a decided "nothing to return" (a free
	// ticket): stamped on the ticket, but no registry row is written.
	Price *int64
	// OrgID is the organization the caller is scoped to; the owning order
	// must belong to it.
	OrgID uuid.UUID
	// Reason and RequestedBy are copied onto the refunds row.
	Reason      string
	RequestedBy string
}

// CancelTicketOutcome reports what the committed transaction changed.
type CancelTicketOutcome struct {
	Ticket           gen.TicketRow
	Release          TicketReleaseOutcome
	CapacityRestored bool
}

// CancelTicketError is a step failure of CancelTicketTx carrying the HTTP
// status and machine-readable code the operator endpoint answers with. Non-
// HTTP callers (the gateway) map Code onto their own protocol instead.
type CancelTicketError struct {
	// Status is the HTTP status the operator endpoint uses.
	Status int
	// Code is the machine-readable error code (ticket.not_active, …).
	Code string
	// Message is the human-readable message.
	Message string
	// Details is the error envelope's details object, nil when there is none
	// (the scanned refusal carries ticket_id and reason).
	Details map[string]any
	// Err is the underlying database error, when there was one.
	Err error
}

// Error implements the error interface.
func (e *CancelTicketError) Error() string {
	if e.Err != nil {
		return e.Code + ": " + e.Message + ": " + e.Err.Error()
	}
	return e.Code + ": " + e.Message
}

// Unwrap exposes the underlying database error to errors.Is/As.
func (e *CancelTicketError) Unwrap() error { return e.Err }

// CancelTicketTx runs the whole AB-49 cancellation transaction for one
// ticket: status transition, inventory release, ledger capacity restore,
// barcode/credential revocation, the audit row and the v1.ticket.cancelled
// outbox event — then commits.
//
// It calls no payment provider. A refund decision it books itself comes in
// through p.Refund (money returned outside arena) or p.RefundID (a refund the
// provider already accepted). The operator route's refund_mode=automatic does
// not come through here: cancelWithRefundTx runs CancelTicketInTx and books
// the refund row in one transaction under the payment's refund lock.
func (h *Handler) CancelTicketTx(ctx context.Context, p CancelTicketParams) (CancelTicketOutcome, *CancelTicketError) {
	var out CancelTicketOutcome
	if h.ticketQueries == nil || h.pool == nil {
		return out, &CancelTicketError{
			Status:  http.StatusServiceUnavailable,
			Code:    "dependency.database_unavailable",
			Message: "database is not available",
		}
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return out, &CancelTicketError{
			Status:  http.StatusServiceUnavailable,
			Code:    "dependency.database_unavailable",
			Message: "failed to begin transaction",
			Err:     err,
		}
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	out, cerr := h.CancelTicketInTx(ctx, tx, p)
	if cerr != nil {
		return CancelTicketOutcome{}, cerr
	}

	if err := tx.Commit(ctx); err != nil {
		return CancelTicketOutcome{}, &CancelTicketError{
			Status:  http.StatusInternalServerError,
			Code:    "ticket.commit_failed",
			Message: "failed to commit cancellation",
			Err:     err,
		}
	}
	return out, nil
}

// CancelTicketInTx is the body of CancelTicketTx on the CALLER's
// transaction, so several tickets (a staff invitation, spec 46) are
// cancelled together or not at all. It does not commit. Its last step
// writes the v1.ticket.cancelled outbox event on the same transaction (the
// scanner pipeline, AB-50, feeds MACS from it), so the cancellation and its
// event commit together. Any error leaves the transaction to be rolled back.
func (h *Handler) CancelTicketInTx(ctx context.Context, tx pgx.Tx, p CancelTicketParams) (CancelTicketOutcome, *CancelTicketError) {
	var out CancelTicketOutcome
	if h.ticketQueries == nil {
		return out, &CancelTicketError{
			Status:  http.StatusServiceUnavailable,
			Code:    "dependency.database_unavailable",
			Message: "database is not available",
		}
	}
	txq := h.ticketQueries.WithTx(tx)

	// Lock order (AGENTS.md): the sessions row comes BEFORE the ticket row
	// and everything after it. CancelTicket below updates the ticket first,
	// and the release then bumps the session: a staff invitation cancelling
	// several tickets of the same session holds the session lock and takes
	// ticket after ticket, so a single cancel of one of them that went
	// ticket-then-session deadlocked against it (40P01). The ticket's
	// session never changes, so reading it unlocked is safe; a ticket that
	// does not exist falls through to CancelTicket's own "not active".
	if pre, perr := txq.GetTicketByID(ctx, p.TicketID); perr == nil {
		if _, lerr := txq.IncrementSessionSeatStatusVersion(ctx, pre.SessionID); lerr != nil {
			h.logger.Error("ticket.cancel: session lock failed",
				slog.String("id", p.TicketID.String()), slog.String("error", lerr.Error()))
			return out, &CancelTicketError{
				Status:  http.StatusInternalServerError,
				Code:    "ticket.cancel_failed",
				Message: "failed to cancel ticket",
				Err:     lerr,
			}
		}
	} else if !errors.Is(perr, pgx.ErrNoRows) {
		return out, &CancelTicketError{
			Status:  http.StatusInternalServerError,
			Code:    "ticket.cancel_failed",
			Message: "failed to cancel ticket",
			Err:     perr,
		}
	}

	// The ticket row next, before its scan state is read: a scan being written
	// right now is waited for and then seen by the check below, a later one
	// waits for this cancellation.
	if lerr := refunds.LockTicketTx(ctx, tx, p.TicketID); lerr != nil {
		h.logger.Error("ticket.cancel: ticket lock failed",
			slog.String("id", p.TicketID.String()), slog.String("error", lerr.Error()))
		return out, &CancelTicketError{
			Status:  http.StatusInternalServerError,
			Code:    "ticket.cancel_failed",
			Message: "failed to cancel ticket",
			Err:     lerr,
		}
	}

	if p.ScanGuard && (p.RefundMode == "manual" || p.RefundMode == "automatic") {
		var blocked bool
		var gerr error
		if p.RefundMode == "automatic" {
			blocked, gerr = refunds.TicketScannedTx(ctx, tx, p.TicketID)
		} else {
			blocked, gerr = refunds.GuardTicketMoneyTx(ctx, tx, p.TicketID, nil, true)
		}
		if gerr != nil {
			return out, &CancelTicketError{Status: http.StatusServiceUnavailable, Code: refunds.CodeEngineUnavailable,
				Message: "whether the ticket was scanned could not be checked; try again", Err: gerr}
		}
		if blocked {
			e := refunds.ScannedRefusal(p.TicketID)
			return out, &CancelTicketError{Status: e.Status, Code: e.Code, Message: e.Message, Details: e.Details}
		}
	}

	cancelled, err := txq.CancelTicket(ctx, p.TicketID, p.Reason, p.RefundMode)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Lost the race with a concurrent cancel — surface as conflict.
			return out, &CancelTicketError{
				Status:  http.StatusConflict,
				Code:    "ticket.not_active",
				Message: "ticket is no longer active",
				Err:     err,
			}
		}
		h.logger.Error("ticket.cancel: transition failed",
			slog.String("id", p.TicketID.String()), slog.String("error", err.Error()))
		return out, &CancelTicketError{
			Status:  http.StatusInternalServerError,
			Code:    "ticket.cancel_failed",
			Message: "failed to cancel ticket",
			Err:     err,
		}
	}

	release, err := ReleaseCancelledTicketInventoryTx(ctx, txq, cancelled)
	if err != nil {
		h.logger.Error("ticket.cancel: inventory release failed",
			slog.String("id", p.TicketID.String()),
			slog.String("session_id", cancelled.SessionID.String()),
			slog.String("error", err.Error()),
		)
		return out, &CancelTicketError{
			Status:  http.StatusInternalServerError,
			Code:    "ticket.release_failed",
			Message: "failed to release the ticket's inventory",
			Err:     err,
		}
	}

	// Restore ledger capacity. Scope mirrors checkout conversion: a
	// released seat/GA-unit row means the reservation confirmed
	// session-level (nil tier) capacity; a row-less legacy/comp ticket
	// confirmed per-tier capacity (see checkout_convert.go).
	capacityRestored := false
	if h.inventoryQueries != nil {
		restoreTier := cancelled.TierID
		if release.RowReleased() {
			restoreTier = nil
		}
		if _, invErr := h.inventoryQueries.WithTx(tx).RestoreSoldCapacity(ctx, cancelled.SessionID, restoreTier, 1); invErr != nil {
			h.logger.Error("ticket.cancel: capacity restore failed",
				slog.String("id", p.TicketID.String()),
				slog.String("session_id", cancelled.SessionID.String()),
				slog.String("error", invErr.Error()),
			)
			return out, &CancelTicketError{
				Status:  http.StatusInternalServerError,
				Code:    "ticket.capacity_restore_failed",
				Message: "failed to restore inventory capacity",
				Err:     invErr,
			}
		}
		capacityRestored = true
	}

	// Revoke barcodes + credentials so the ticket stops admitting.
	RevokeTicketArtifactsTx(ctx, h.logger, h.barcodeQueries, h.credentialQueries, tx, []gen.TicketRow{cancelled})

	if p.Refund != nil {
		recorded, recErr := recordCancelRefundTx(ctx, tx, txq, cancelled, *p.Refund)
		if errors.Is(recErr, ErrGatewayRefundExceedsPrice) {
			return out, &CancelTicketError{
				Status:  http.StatusUnprocessableEntity,
				Code:    "order.refund_exceeds_price",
				Message: "the amount is more than what is left of the ticket's price",
				Err:     recErr,
			}
		}
		if recErr != nil {
			h.logger.Error("ticket.cancel: refund record failed",
				slog.String("id", p.TicketID.String()),
				slog.String("error", recErr.Error()),
			)
			return out, &CancelTicketError{
				Status:  http.StatusInternalServerError,
				Code:    "ticket.refund_record_failed",
				Message: "failed to record the refund",
				Err:     recErr,
			}
		}
		cancelled = recorded
	} else if p.RefundID != nil {
		now := time.Now().UTC()
		recorded, recErr := txq.SetTicketRefundRecord(ctx, cancelled.ID, p.RefundID, &now, p.RefundAmount)
		if recErr != nil {
			h.logger.Error("ticket.cancel: provider refund link failed",
				slog.String("id", p.TicketID.String()),
				slog.String("error", recErr.Error()),
			)
			return out, &CancelTicketError{
				Status:  http.StatusInternalServerError,
				Code:    "ticket.refund_record_failed",
				Message: "failed to record the refund",
				Err:     recErr,
			}
		}
		cancelled = recorded
	}

	// Audit: who cancelled what, when, why, and the refund decision.
	if h.audit != nil {
		meta := map[string]any{
			"session_id":        cancelled.SessionID.String(),
			"reason":            p.Reason,
			"refund_mode":       p.RefundMode,
			"refund_amount":     p.RefundAmount,
			"seat_key":          cancelled.SeatKey,
			"seat_released":     release.SeatReleased,
			"ga_unit_released":  release.GAUnitReleased,
			"capacity_restored": capacityRestored,
		}
		if p.ActorLabel != "" {
			meta["actor"] = p.ActorLabel
		}
		if p.RefundID != nil {
			meta["refund_id"] = p.RefundID.String()
		}
		if auditErr := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt:   time.Now().UTC(),
			ActorType:    p.ActorType,
			ActorID:      p.ActorID,
			Action:       "v1.ticket.cancel",
			ResourceType: "ticket",
			ResourceID:   cancelled.ID.String(),
			RequestID:    logging.RequestID(ctx),
			TraceID:      logging.TraceID(ctx),
			Metadata:     meta,
		}); auditErr != nil {
			h.logger.Error("ticket.cancel: audit write failed", slog.String("error", auditErr.Error()))
			return out, &CancelTicketError{
				Status:  http.StatusInternalServerError,
				Code:    "ticket.audit_failed",
				Message: "failed to write audit event",
				Err:     auditErr,
			}
		}
	}

	// The ticket stops admitting: the scanner pipeline hears it through the
	// outbox event written on this transaction. Without the event the
	// cancellation is not committed.
	if h.appendTicketCancelledEvent != nil {
		if evErr := h.appendTicketCancelledEvent(ctx, tx, cancelled, p.Reason, p.RefundMode); evErr != nil {
			h.logger.Error("ticket.cancel: cancellation event write failed",
				slog.String("id", p.TicketID.String()), slog.String("error", evErr.Error()))
			return out, &CancelTicketError{
				Status:  http.StatusInternalServerError,
				Code:    "ticket.event_failed",
				Message: "failed to record the cancellation event",
				Err:     evErr,
			}
		}
	}

	out.Ticket = cancelled
	out.Release = release
	out.CapacityRestored = capacityRestored
	return out, nil
}

// recordCancelRefundTx books the refund decision of a cancelled ticket
// inside the cancellation transaction: a positive amount becomes an
// external, already-succeeded row in the refunds registry (linked from
// tickets.refund_id), and the ticket gets its refund_date/refund_price.
//
// The registry row names the owning order and takes its currency. A ticket
// with no orders row (pre-#488 legacy data) keeps only the ticket-level
// record — there is no order to attribute the money to.
//
// A positive amount may not exceed what is left of the ticket's price
// (order_items.total less the refunds of the ticket that still count):
// ErrGatewayRefundExceedsPrice. A ticket without an order line has no known
// price and is not capped.
func recordCancelRefundTx(ctx context.Context, tx pgx.Tx, txq *gen.Queries, t gen.TicketRow, r CancelRefundRecord) (gen.TicketRow, error) {
	var refundID *uuid.UUID
	if r.Price != nil && *r.Price > 0 {
		left, priced, err := refunds.TicketPriceLeftTx(ctx, tx, t.ID)
		if err != nil {
			return gen.TicketRow{}, fmt.Errorf("ticket price: %w", err)
		}
		if priced && *r.Price > left {
			return gen.TicketRow{}, fmt.Errorf("%w: %d asked, %d left", ErrGatewayRefundExceedsPrice, *r.Price, max(left, 0))
		}
		order, err := txq.GetOrderByCheckoutSession(ctx, t.CheckoutSessionID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// Legacy ticket without an order aggregate.
		case err != nil:
			return gen.TicketRow{}, fmt.Errorf("order lookup: %w", err)
		case order.OrgID != r.OrgID:
			return gen.TicketRow{}, fmt.Errorf("order %s belongs to another organization", order.ID)
		default:
			reason, requestedBy := r.Reason, r.RequestedBy
			row, iErr := txq.InsertExternalRefund(ctx, r.OrgID, &order.ID, t.ID, *r.Price, order.Currency, &reason, &requestedBy)
			switch {
			case iErr == nil:
				refundID = &row.ID
				if err := refunds.QueueCheckoutLossCheckTx(ctx, tx, t.CheckoutSessionID); err != nil {
					return gen.TicketRow{}, fmt.Errorf("lost dispute check: %w", err)
				}
			case errors.Is(iErr, pgx.ErrNoRows):
				// Already booked for this ticket — the cancellation
				// itself cannot run twice, so this is a leftover row.
			default:
				return gen.TicketRow{}, fmt.Errorf("insert external refund: %w", iErr)
			}
		}
	}
	date := r.Date
	return txq.SetTicketRefundRecord(ctx, t.ID, refundID, &date, r.Price)
}

// ─────────────────────────────────────────────────────────────────────────────
// REFUND_TICKET gateway entry point (feature #509, W1-B8, spec §7.13)
// ─────────────────────────────────────────────────────────────────────────────

// ErrGatewayRefundExceedsPrice: the gateway's refundPrice is more than what
// is left of the ticket's price (order_items.total less the refunds of the
// ticket that still count). Nothing is cancelled or booked.
var ErrGatewayRefundExceedsPrice = errors.New("htickets: refund price exceeds what is left of the ticket's price")

// GatewayRefundParams is the input of RefundTicketForGateway.
type GatewayRefundParams struct {
	// TicketID is the platform tickets.id to cancel + refund.
	TicketID uuid.UUID
	// OrgID is the org the CALLER is scoped to; it gates the orders write
	// so a gateway can never touch another tenant's aggregate. The ticket
	// itself has already been org-checked by the caller.
	OrgID uuid.UUID
	// Reason is the cancellation reason recorded on the ticket and in the
	// audit trail. Required — the gateway substitutes a default.
	Reason string
	// RefundPrice is the refunded amount in MINOR units, or nil when the
	// organizer has not decided the amount yet (spec §7.13: the ticket is
	// still cancelled, tickets.refund_price stays NULL).
	RefundPrice *int64
	// Actor is the audit/order-event principal, "gateway:<fid>".
	Actor string
}

// GatewayRefundResult reports the outcome of a gateway refund.
type GatewayRefundResult struct {
	// Ticket is the cancelled ticket row after the refund record landed.
	Ticket gen.TicketRow
	// RefundDate is the timestamp stamped on tickets.refund_date.
	RefundDate time.Time
	// OrderStatus is the status the owning order ended up in
	// ("refunded" | "partially_refunded"), or "" when the ticket's
	// checkout session has no orders row (pre-#488 legacy data).
	OrderStatus string
}

// RefundTicketForGateway cancels ONE ticket on behalf of the Bil24 gateway
// (spec §7.13): the AB-49 cancellation transaction with refund_mode=manual,
// then the refund record on the ticket, then the ORDER-aggregate projection.
//
// refund_mode=manual is deliberate and never negotiable here: the money is
// returned by the selling site in WooCommerce/the PSP dashboard, so the
// platform performs no financial operation of its own. It books the fact in
// the cancellation transaction: refund_date and the optional refund_price on
// the ticket, plus — for a positive amount — an 'external' row in the refunds
// registry (migration 0102). A failure there rolls the cancellation back, so
// the site retries instead of arena forgetting the money.
//
// The order projection is best-effort: an orders-side failure must never undo
// a committed cancellation (the seat is already back on sale). Failures are
// logged and reported through an empty OrderStatus.
//
// The transaction first takes the refund engine's payment lock on every
// succeeded payment of the ticket's checkout (before the sessions row, the
// order every refund writer uses), so a provider refund of the same money
// cannot be claimed meanwhile. Arena's refunds of the ticket, or of the whole
// payment, that were never sent are stopped in manual_review with an alert
// (refunds.StopUnsentForExternalTx): the site already returned that money. A
// refund that was already sent is left alone; the ops watchdog check
// external_refund_overlap reports it. refundPrice above what is left of the
// ticket's price is ErrGatewayRefundExceedsPrice and nothing is written.
func (h *Handler) RefundTicketForGateway(ctx context.Context, p GatewayRefundParams) (GatewayRefundResult, error) {
	var res GatewayRefundResult
	if h.ticketQueries == nil || h.pool == nil {
		return res, &CancelTicketError{Status: http.StatusServiceUnavailable,
			Code: "dependency.database_unavailable", Message: "database is not available"}
	}

	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return res, &CancelTicketError{Status: http.StatusServiceUnavailable,
			Code: "dependency.database_unavailable", Message: "failed to begin transaction", Err: err}
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	gwFail := func(msg string, err error) (GatewayRefundResult, error) {
		return GatewayRefundResult{}, &CancelTicketError{Status: http.StatusInternalServerError,
			Code: "ticket.cancel_failed", Message: msg, Err: err}
	}

	// The ticket's checkout never changes, so reading it unlocked is safe; a
	// missing ticket falls through to the cancellation's own "not active".
	if pre, perr := h.ticketQueries.WithTx(tx).GetTicketByID(ctx, p.TicketID); perr == nil {
		payments, lerr := refunds.LockCheckoutPaymentsTx(ctx, tx, pre.CheckoutSessionID, p.OrgID)
		if lerr != nil {
			return gwFail("failed to lock the ticket's payment", lerr)
		}
		stopped, serr := refunds.StopUnsentForExternalTx(ctx, tx, p.TicketID, payments)
		if serr != nil {
			return gwFail("failed to stop the unsent refunds of the ticket", serr)
		}
		for _, s := range stopped {
			h.logger.Error("refunds: REFUND NEEDS MANUAL REVIEW",
				slog.String("event", "refund_manual_review"), slog.String("refund_id", s.ID.String()),
				slog.String("failure_code", refunds.FailureExternalOverlap), slog.String("ticket_id", p.TicketID.String()),
				slog.String("actor", p.Actor))
			if h.audit != nil {
				if aerr := h.audit.WriteTx(ctx, tx, audit.Event{
					OccurredAt: time.Now().UTC(), ActorType: "system", Action: "v1.refund.external_overlap_stop",
					ResourceType: "refund", ResourceID: s.ID.String(),
					RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx),
					Metadata: map[string]any{"ticket_id": p.TicketID.String(), "actor": p.Actor,
						"amount": s.Amount, "currency": s.Currency, "failure_code": refunds.FailureExternalOverlap},
				}); aerr != nil {
					return gwFail("failed to write audit event", aerr)
				}
			}
		}
	} else if !errors.Is(perr, pgx.ErrNoRows) {
		return gwFail("failed to load the ticket", perr)
	}

	now := time.Now().UTC()
	outcome, cErr := h.CancelTicketInTx(ctx, tx, CancelTicketParams{
		TicketID:   p.TicketID,
		Reason:     p.Reason,
		RefundMode: RefundModeManual,
		ActorType:  "system",
		// actor_id is a uuid column; the gateway principal is a label.
		ActorLabel:   p.Actor,
		RefundAmount: p.RefundPrice,
		// The site returned the money itself; arena books the fact — the
		// ticket's refund record and, for a positive amount, the external
		// row in the refunds registry — in the cancellation transaction.
		Refund: &CancelRefundRecord{
			Date:        now,
			Price:       p.RefundPrice,
			OrgID:       p.OrgID,
			Reason:      p.Reason,
			RequestedBy: p.Actor,
		},
	})
	if cErr != nil {
		return res, cErr
	}
	if err := tx.Commit(ctx); err != nil {
		return res, &CancelTicketError{Status: http.StatusInternalServerError,
			Code: "ticket.commit_failed", Message: "failed to commit cancellation", Err: err}
	}

	res.Ticket = outcome.Ticket
	res.RefundDate = now
	if outcome.Ticket.RefundDate != nil {
		res.RefundDate = outcome.Ticket.RefundDate.UTC()
	}

	res.OrderStatus = h.projectRefundOntoOrder(ctx, res.Ticket, p, res.RefundDate)
	return res, nil
}

// projectRefundOntoOrder moves the owning order to refunded /
// partially_refunded and appends the order_events.ticket_refunded row
// (spec §7.13, order aggregate migration 0092). Returns the resulting order
// status, or "" when there is no orders row or the projection failed — both
// are non-fatal for an already-committed cancellation.
func (h *Handler) projectRefundOntoOrder(
	ctx context.Context,
	ticket gen.TicketRow,
	p GatewayRefundParams,
	refundDate time.Time,
) string {
	order, err := h.ticketQueries.GetOrderByCheckoutSession(ctx, ticket.CheckoutSessionID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			h.logger.Warn("bil24.refund_ticket: order lookup failed",
				slog.String("ticket_id", ticket.ID.String()),
				slog.String("error", err.Error()),
			)
		}
		return ""
	}
	if order.OrgID != p.OrgID {
		// Defence in depth: the ticket was org-checked by the caller, so a
		// mismatch here means the order aggregate disagrees with the
		// sessions→events chain. Refuse to write across the tenant line.
		h.logger.Error("bil24.refund_ticket: order org mismatch — skipping order projection",
			slog.String("ticket_id", ticket.ID.String()),
			slog.String("order_org", order.OrgID.String()),
			slog.String("caller_org", p.OrgID.String()),
		)
		return ""
	}

	// Partial vs full: an order is fully refunded only once EVERY one of
	// its tickets is cancelled.
	status := "partially_refunded"
	siblings, sErr := h.ticketQueries.ListTicketsByCheckoutSession(ctx, ticket.CheckoutSessionID)
	if sErr != nil {
		h.logger.Warn("bil24.refund_ticket: sibling ticket scan failed — assuming partial refund",
			slog.String("ticket_id", ticket.ID.String()),
			slog.String("error", sErr.Error()),
		)
	} else {
		allCancelled := len(siblings) > 0
		for _, s := range siblings {
			if s.Status == "active" {
				allCancelled = false
				break
			}
		}
		if allCancelled {
			status = "refunded"
		}
	}
	if order.Status == orderStatusRefunded {
		status = orderStatusRefunded // all its money went back earlier; the active tickets are the used ones it kept
	}

	if _, uErr := h.ticketQueries.UpdateOrderStatus(ctx, order.ID, order.OrgID, status, nil, nil); uErr != nil {
		h.logger.Warn("bil24.refund_ticket: order status update failed",
			slog.String("order_id", order.ID.String()),
			slog.String("status", status),
			slog.String("error", uErr.Error()),
		)
		return ""
	}

	payload := map[string]any{
		"ticket_id":        ticket.ID.String(),
		"system_ticket_id": ticket.SystemTicketID,
		"reason":           p.Reason,
		"refund_mode":      RefundModeManual,
		"refund_date":      refundDate.Format(time.RFC3339),
	}
	if p.RefundPrice != nil {
		payload["refund_price"] = *p.RefundPrice
	}
	raw, mErr := json.Marshal(payload)
	if mErr != nil {
		raw = nil
	}
	if _, eErr := h.ticketQueries.InsertOrderEvent(ctx, order.ID, "ticket_refunded", p.Actor, raw); eErr != nil {
		h.logger.Warn("bil24.refund_ticket: order event insert failed",
			slog.String("order_id", order.ID.String()),
			slog.String("error", eErr.Error()),
		)
	}
	return status
}
