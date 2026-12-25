// cancel.go implements the AB-49 operator ticket cancellation — the
// primitive that did not exist: the ONLY path that cancelled a ticket
// before this feature was the inbound payment-refund webhook, so money
// drove cancellation and no seat was ever returned to sale.
//
//	POST /v1/tickets/{id}/cancel
//
// # The governing rule (owner, 2026-08-01)
//
// Ticket cancellation is the primary operator action and the SOLE driver
// of inventory and gate state. By itself, immediately, and regardless of
// any money movement it: invalidates the ticket, returns its seat (or GA
// unit) to sale, restores capacity, revokes barcodes/credentials, and
// enqueues a scanner notification so the ticket stops admitting.
//
// The money refund is a separate, optional, possibly-later action:
//
//	none      — nothing owed (comp ticket, no-refund policy).
//	manual    — organizer refunds from the provider's own dashboard; the
//	            platform records an OUTSTANDING OBLIGATION and performs
//	            no financial operation. It must never read as done.
//	automatic — the operator confirms the amount (full or partial) and
//	            the platform books a refunds row IN the cancellation
//	            transaction, under the payment's refund lock. A refund
//	            that cannot be booked (no budget left on the payment or
//	            the ticket, a scanned ticket)
//	            refuses the whole request: the ticket stays active. The
//	            provider call itself happens later (refund engine).
//
// # Seat state machine (owner-confirmed)
//
// sold -> available happens ONLY here (and in the other terminal ticket
// transitions: complimentary revocation, inbound refund webhook). There
// is no 'refunded' seat status — refund_date/refund_price live on the
// TICKET (the Bil24 export shape); the seat is resellable at once.
package htickets

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/refunds"
)

// cancelBodyLimit caps the JSON payload for the cancel endpoint.
const cancelBodyLimit = 64 * 1024

// Refund modes an operator can choose at cancellation.
const (
	RefundModeNone      = "none"
	RefundModeManual    = "manual"
	RefundModeAutomatic = "automatic"
)

// cancelTicketRequest is the strict-decoded request body.
type cancelTicketRequest struct {
	// Reason is the operator-supplied cancellation reason. Required —
	// this is an audited, money-adjacent action.
	Reason string `json:"reason"`
	// RefundMode is the money decision: none | manual | automatic.
	RefundMode string `json:"refund_mode"`
	// RefundAmount is the confirmed amount in minor units for
	// refund_mode=automatic (full or partial, validated against the
	// payment intent's remaining refundable balance and what is left of
	// the ticket's price). Ignored otherwise.
	RefundAmount *int64 `json:"refund_amount"`
}

// cancelTicketResponse is the 200 envelope.
type cancelTicketResponse struct {
	Ticket           TicketResponse `json:"ticket"`
	SeatReleased     bool           `json:"seat_released"`
	GAUnitReleased   bool           `json:"ga_unit_released"`
	CapacityRestored bool           `json:"capacity_restored"`
	// Refund reports the financial consequence for refund_mode=automatic:
	// nil for none/manual. state mirrors the refunds row.
	Refund *cancelRefundSummary `json:"refund"`
	// RefundTaskFailed is always false. The refund of refund_mode=automatic
	// is booked in the cancellation transaction, so a refund that cannot be
	// booked fails the whole request and nothing is cancelled. The field
	// stays in the answer for clients that read it.
	RefundTaskFailed bool `json:"refund_task_failed"`
}

// cancelRefundSummary is the trimmed refunds-row view embedded in the
// cancel response.
type cancelRefundSummary struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// HandleCancelTicket serves POST /v1/tickets/{id}/cancel.
//
// Auth: JWT + "ticket.cancel" permission (applyAuth at mount) plus org
// membership resolved from the ticket's session in the shim layer.
func (h *Handler) HandleCancelTicket(w http.ResponseWriter, r *http.Request) {
	if h.ticketQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "database is not available", r,
		))
		return
	}
	ctx := r.Context()

	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"ticket.invalid_id", "ticket id must be a valid UUID", r,
		))
		return
	}

	req, ok := readCancelTicketRequest(w, r)
	if !ok {
		return
	}

	// Load the ticket for guards + inventory coordinates.
	ticket, err := h.ticketQueries.GetTicketByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"ticket.not_found", "ticket not found", r,
			))
			return
		}
		h.logger.Error("ticket.cancel: lookup failed", slog.String("id", id.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"ticket.lookup_failed", "failed to load ticket", r,
		))
		return
	}
	if ticket.Status != "active" {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"ticket.not_active",
			"only active tickets can be cancelled",
			r,
			map[string]any{"current_status": ticket.Status},
		))
		return
	}

	// For refund_mode=automatic resolve the payment intent up front so a
	// misconfigured request fails before anything is written. The refund
	// row itself is booked in the cancellation transaction below, under
	// the payment's refund lock, with the budget checked once more there.
	var refundIntent *gen.PaymentIntentRow
	var refundAmount int64
	if req.RefundMode == RefundModeAutomatic {
		intent, amount, errCode, errMsg := h.resolveAutomaticRefundTarget(ctx, ticket, req.RefundAmount)
		if errCode != "" {
			httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelope(errCode, errMsg, r))
			return
		}
		refundIntent = intent
		refundAmount = amount
	}

	// ── The cancellation transaction ─────────────────────────────────────
	// Everything inventory- and gate-related happens here, atomically. The
	// body lives in the exported CancelTicketInTx so non-HTTP callers (the
	// Bil24 gateway's REFUND_TICKET, feature #509) run the identical steps.
	// For refund_mode=automatic the refund row the operator asked for is
	// booked in the SAME transaction: a ticket is never cancelled without
	// it, and a refused refund leaves the ticket active.
	actor, _ := auth.ActorFromContext(ctx)
	outcome, summary, cancelErr := h.cancelWithRefundTx(ctx, CancelTicketParams{
		TicketID:     id,
		Reason:       req.Reason,
		RefundMode:   req.RefundMode,
		RefundAmount: req.RefundAmount,
		ActorType:    "user",
		ActorID:      actor.ID,
		ScanGuard:    true,
	}, refundIntent, refundAmount)
	if cancelErr != nil {
		if cancelErr.Details != nil {
			httputil.WriteJSON(w, cancelErr.Status, httputil.ErrorEnvelopeWithDetails(
				cancelErr.Code, cancelErr.Message, r, cancelErr.Details,
			))
			return
		}
		httputil.WriteJSON(w, cancelErr.Status, httputil.ErrorEnvelope(
			cancelErr.Code, cancelErr.Message, r,
		))
		return
	}
	cancelled := outcome.Ticket
	release := outcome.Release
	capacityRestored := outcome.CapacityRestored

	resp := cancelTicketResponse{
		Ticket:           TicketFromRow(cancelled),
		SeatReleased:     release.SeatReleased,
		GAUnitReleased:   release.GAUnitReleased,
		CapacityRestored: capacityRestored,
		Refund:           summary,
	}
	switch req.RefundMode {
	case RefundModeManual:
		// Outstanding obligation: record the date the obligation was
		// taken. refund_price stays NULL — the platform does not know
		// what the organizer will return outside it.
		now := time.Now().UTC()
		if updated, recErr := h.ticketQueries.SetTicketRefundRecord(ctx, cancelled.ID, nil, &now, nil); recErr != nil {
			h.logger.Warn("ticket.cancel: manual refund record failed", slog.String("error", recErr.Error()))
		} else {
			resp.Ticket = TicketFromRow(updated)
		}
	}

	h.logger.Info("ticket.cancelled",
		slog.String("ticket_id", cancelled.ID.String()),
		slog.String("session_id", cancelled.SessionID.String()),
		slog.String("refund_mode", req.RefundMode),
		slog.Bool("seat_released", release.SeatReleased),
		slog.Bool("ga_unit_released", release.GAUnitReleased),
		slog.String("event", "v1.ticket.cancel"),
	)

	httputil.WriteJSON(w, http.StatusOK, resp)
}

// readCancelTicketRequest slurps and strictly validates the body.
func readCancelTicketRequest(w http.ResponseWriter, r *http.Request) (cancelTicketRequest, bool) {
	var req cancelTicketRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, cancelBodyLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"ticket.invalid_body", "request body is not valid JSON: "+err.Error(), r,
		))
		return req, false
	}
	// One JSON object and nothing after it: a body with trailing data could
	// be read as two different requests by two readers.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"ticket.invalid_body", "request body must hold exactly one JSON object", r,
		))
		return req, false
	}
	if req.Reason == "" {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"ticket.reason_required", "reason is required", r,
			map[string]any{"field": "reason"},
		))
		return req, false
	}
	switch req.RefundMode {
	case RefundModeNone, RefundModeManual, RefundModeAutomatic:
	default:
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"ticket.invalid_refund_mode",
			"refund_mode must be one of: none, manual, automatic",
			r,
			map[string]any{"field": "refund_mode", "value": req.RefundMode},
		))
		return req, false
	}
	if req.RefundMode == RefundModeAutomatic {
		if req.RefundAmount == nil || *req.RefundAmount <= 0 {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"ticket.invalid_refund_amount",
				"refund_amount (minor units, > 0) is required for refund_mode=automatic",
				r,
				map[string]any{"field": "refund_amount"},
			))
			return req, false
		}
	}
	return req, true
}

// resolveAutomaticRefundTarget locates the succeeded payment intent of
// the ticket's checkout session and validates the confirmed amount
// against the remaining refundable balance. Returns a non-empty errCode
// on failure (mapped to 422 by the caller).
func (h *Handler) resolveAutomaticRefundTarget(
	ctx context.Context,
	ticket gen.TicketRow,
	amount *int64,
) (*gen.PaymentIntentRow, int64, string, string) {
	if h.reservationQueries == nil {
		return nil, 0, "ticket.refund_unavailable", "payment queries are not available"
	}
	intents, err := h.reservationQueries.ListPaymentIntentsByCheckout(ctx, ticket.CheckoutSessionID)
	if err != nil {
		return nil, 0, "ticket.refund_unavailable", "failed to look up payment intents for the order"
	}
	var succeeded *gen.PaymentIntentRow
	for i := range intents {
		if intents[i].State == "succeeded" {
			succeeded = &intents[i]
			break
		}
	}
	if succeeded == nil {
		return nil, 0, "ticket.no_succeeded_payment",
			"the order has no succeeded payment intent — use refund_mode=none or manual"
	}
	refunded, err := h.reservationQueries.SumNonFailedRefundsByIntent(ctx, succeeded.ID)
	if err != nil {
		return nil, 0, "ticket.refund_unavailable", "failed to compute the refunded total"
	}
	remaining := succeeded.Amount - refunded
	if *amount > remaining {
		return nil, 0, "ticket.refund_amount_exceeds_refundable",
			"refund_amount exceeds the remaining refundable balance of the order's payment"
	}
	return succeeded, *amount, "", ""
}

// errAutomaticRefundExceeds: the payment has no room left for this refund.
var errAutomaticRefundExceeds = errors.New("automatic refund would exceed the payment")

// automaticRefundOverTicketError: the amount is more than what is left of the
// ticket's price (refunds.TicketPriceLeftTx). Left is never negative.
type automaticRefundOverTicketError struct{ Left int64 }

func (e *automaticRefundOverTicketError) Error() string {
	return "automatic refund would exceed what is left of the ticket's price"
}

// errAutomaticRefundScanned: the ticket was scanned at the gate; an
// automatic refund never takes a superadmin's exception.
var errAutomaticRefundScanned = errors.New("automatic refund refused: the ticket was scanned at the gate")

// cancelWithRefundTx runs the operator cancellation in ONE transaction. For
// refund_mode=automatic (intent non-nil) it takes the payment's refund lock
// FIRST — every refund writer locks the payment before the sessions row —
// then cancels the ticket and books the refund under that lock
// (recordAutomaticRefundTx). Any refusal rolls the whole cancellation back.
func (h *Handler) cancelWithRefundTx(ctx context.Context, p CancelTicketParams, intent *gen.PaymentIntentRow, amount int64) (CancelTicketOutcome, *cancelRefundSummary, *CancelTicketError) {
	if h.ticketQueries == nil || h.pool == nil {
		return CancelTicketOutcome{}, nil, &CancelTicketError{
			Status:  http.StatusServiceUnavailable,
			Code:    "dependency.database_unavailable",
			Message: "database is not available",
		}
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return CancelTicketOutcome{}, nil, &CancelTicketError{
			Status:  http.StatusServiceUnavailable,
			Code:    "dependency.database_unavailable",
			Message: "failed to begin transaction",
			Err:     err,
		}
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	if intent != nil {
		if err := refunds.LockPayment(ctx, tx, intent.ID); err != nil {
			return CancelTicketOutcome{}, nil, &CancelTicketError{Status: http.StatusServiceUnavailable,
				Code: refunds.CodeEngineUnavailable, Message: "the payment could not be locked; try again", Err: err}
		}
	}

	// refund_mode=manual: the organizer returns the money outside arena. A
	// dispute at the buyer's bank refuses it like any other refund
	// (refunds/disputed.go); refund_mode=none moves no money and passes.
	if p.RefundMode == RefundModeManual {
		if derr := refunds.CheckTicketDisputesTx(ctx, tx, p.TicketID, 0); derr != nil {
			return CancelTicketOutcome{}, nil, disputeCancelError(derr)
		}
	}

	out, cerr := h.CancelTicketInTx(ctx, tx, p)
	if cerr != nil {
		return CancelTicketOutcome{}, nil, cerr
	}

	var summary *cancelRefundSummary
	if intent != nil {
		requestedBy := "ticket.cancel:" + out.Ticket.ID.String()
		refund, updated, rerr := h.recordAutomaticRefundTx(ctx, tx, intent, out.Ticket.ID, amount, p.Reason, requestedBy)
		var overTicket *automaticRefundOverTicketError
		_, disputed := refunds.AsDisputeRefusal(rerr)
		switch {
		case disputed:
			return CancelTicketOutcome{}, nil, disputeCancelError(rerr)
		case errors.As(rerr, &overTicket):
			return CancelTicketOutcome{}, nil, &CancelTicketError{Status: http.StatusUnprocessableEntity,
				Code:    "ticket.refund_amount_exceeds_ticket",
				Message: "refund_amount exceeds what is left of the ticket's price",
				Details: map[string]any{"ticket_id": out.Ticket.ID.String(), "requested": amount, "remaining": overTicket.Left}}
		case errors.Is(rerr, errAutomaticRefundExceeds):
			return CancelTicketOutcome{}, nil, &CancelTicketError{Status: http.StatusUnprocessableEntity,
				Code:    "ticket.refund_amount_exceeds_refundable",
				Message: "refund_amount exceeds the remaining refundable balance of the order's payment"}
		case errors.Is(rerr, errAutomaticRefundScanned):
			e := refunds.ScannedRefusal(out.Ticket.ID)
			return CancelTicketOutcome{}, nil, &CancelTicketError{Status: e.Status, Code: e.Code, Message: e.Message, Details: e.Details}
		case rerr != nil:
			h.logger.Error("ticket.cancel: automatic refund record failed",
				slog.String("ticket_id", out.Ticket.ID.String()), slog.String("error", rerr.Error()))
			return CancelTicketOutcome{}, nil, &CancelTicketError{Status: http.StatusInternalServerError,
				Code: "ticket.refund_record_failed", Message: "failed to record the refund", Err: rerr}
		}
		out.Ticket = updated
		summary = &cancelRefundSummary{
			ID:       refund.ID.String(),
			State:    refund.State,
			Amount:   refund.Amount,
			Currency: refund.Currency,
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return CancelTicketOutcome{}, nil, &CancelTicketError{
			Status:  http.StatusInternalServerError,
			Code:    "ticket.commit_failed",
			Message: "failed to commit cancellation",
			Err:     err,
		}
	}
	return out, summary, nil
}

// disputeCancelError maps the result of a refunds dispute check to the
// cancel route's error: the refusal as it is (409 refund.payment_disputed),
// a database error as a 500. Nothing is cancelled either way.
func disputeCancelError(err error) *CancelTicketError {
	if ref, ok := refunds.AsDisputeRefusal(err); ok {
		return &CancelTicketError{Status: ref.Status, Code: ref.Code, Message: ref.Message, Details: ref.Details}
	}
	return &CancelTicketError{Status: http.StatusInternalServerError, Code: "ticket.refund_check_failed",
		Message: "failed to check the payment's disputes", Err: err}
}

// recordAutomaticRefundTx books the requested refund on the caller's
// transaction, which must already hold the payment's refund lock
// (refunds.LockPayment): the same budget check every other refund writer
// runs, so it can never race the refund engine or refund.sweep into an
// over-refund (PAY-03 review). The refund is marked with the ticket it
// speaks for (refunds.cancelled_ticket_id): the refund engine reads that
// marker, never requested_by, which a POST /v1/refunds client controls
// (PAY-03 fifth review, M-4). The ticket gets its refund_id, refund_date
// and refund_price in the same transaction.
//
// The amount is also capped by the ticket: at most its order line's total
// less the refunds of the ticket that still count, under ticket_id or
// cancelled_ticket_id (refunds.TicketPriceLeftTx, the per-ticket rule of the
// refund engine). A ticket without an order line has no known price and only
// the payment caps it.
func (h *Handler) recordAutomaticRefundTx(ctx context.Context, tx pgx.Tx, intent *gen.PaymentIntentRow, ticketID uuid.UUID, amount int64, reason, requestedBy string) (gen.RefundRow, gen.TicketRow, error) {
	if h.reservationQueries == nil || h.ticketQueries == nil {
		return gen.RefundRow{}, gen.TicketRow{}, errors.New("payment queries are not available")
	}
	q := h.reservationQueries.WithTx(tx)
	already, err := q.SumNonFailedRefundsByIntent(ctx, intent.ID)
	if err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	if already+amount > intent.Amount {
		return gen.RefundRow{}, gen.TicketRow{}, errAutomaticRefundExceeds
	}
	left, priced, err := refunds.TicketPriceLeftTx(ctx, tx, ticketID)
	if err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	if priced && amount > left {
		return gen.RefundRow{}, gen.TicketRow{}, &automaticRefundOverTicketError{Left: max(left, 0)}
	}
	// A dispute at the buyer's bank refuses the refund (refunds/disputed.go).
	if err := refunds.CheckDisputesTx(ctx, tx, intent.ID, amount); err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	row, err := q.InsertRefund(ctx, intent.ID, intent.OrgID, amount, intent.Currency, &reason, &requestedBy)
	if err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE refunds SET cancelled_ticket_id = $2 WHERE id = $1`, row.ID, ticketID); err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	// The scan rule once more, in the transaction that writes the refund: an
	// automatic refund never takes a superadmin's exception.
	blocked, err := refunds.TicketScannedTx(ctx, tx, ticketID)
	if err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	if blocked {
		return gen.RefundRow{}, gen.TicketRow{}, errAutomaticRefundScanned
	}
	now := time.Now().UTC()
	updated, err := h.ticketQueries.WithTx(tx).SetTicketRefundRecord(ctx, ticketID, &row.ID, &now, &amount)
	if err != nil {
		return gen.RefundRow{}, gen.TicketRow{}, err
	}
	return row, updated, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Shared inventory-release core (admin cancel, inbound refund webhook,
// complimentary revocation)
// ─────────────────────────────────────────────────────────────────────────────

// TicketReleaseOutcome reports what a ReleaseCancelledTicketInventoryTx
// call actually freed.
type TicketReleaseOutcome struct {
	SeatReleased   bool
	GAUnitReleased bool
}

// RowReleased is true when a session_seats row (seat or GA unit) moved
// back to available — the signal that the reservation confirmed
// session-level capacity and the ledger restore must use a nil tier.
func (o TicketReleaseOutcome) RowReleased() bool {
	return o.SeatReleased || o.GAUnitReleased
}

// ReleaseCancelledTicketInventoryTx returns a cancelled ticket's place
// to sale inside the caller's transaction:
//
//   - assigned seat or stamped GA unit (ticket.SeatKey != nil):
//     conditional sold->target via ReleaseSoldSessionSeatTo /
//     ReleaseSoldGAUnitBySeatKeyTo, guarded against other ACTIVE tickets on
//     the same place; target is 'unavailable' when a staff invitation took
//     the place from the organizer's blocked places
//     (order_items.seat_origin, SeatReleaseTargetTx), else 'available';
//   - GA ticket: exactly one sold GA unit of the ticket's reservation +
//     tier via ReleaseSoldGAUnitForReservation; zero rows means a legacy
//     pre-AB-51 reservation (ledger-only restore) — not an error;
//   - bumps sessions.seat_status_version first so widget/feed caches
//     invalidate (skipped when the ticket has neither seat nor
//     reservation rows to release).
//
// The caller remains responsible for RestoreSoldCapacity — the ledger
// scope depends on RowReleased() (see checkout_convert.go's confirm
// mirror rule).
func ReleaseCancelledTicketInventoryTx(
	ctx context.Context,
	txq *gen.Queries,
	ticket gen.TicketRow,
) (TicketReleaseOutcome, error) {
	var out TicketReleaseOutcome

	if ticket.SeatKey != nil && *ticket.SeatKey != "" {
		version, err := txq.IncrementSessionSeatStatusVersion(ctx, ticket.SessionID)
		if err != nil {
			return out, err
		}
		// Since AB-51 every GA ticket carries the seat_key of the concrete
		// ga_unit row it consumed ("ga|t3|000012", "ga|c3|000012", and the
		// pre-0101 "ga|pool|000003" keys migration 0101 deliberately did
		// not rename), so a seat_key alone does not mean an assigned seat.
		// Release exactly that place through the ga_unit twin of
		// ReleaseSoldSessionSeat; the 'seat' query would answer ErrNoRows
		// for it (kind mismatch) and the operator got "ticket.release_failed"
		// for every GA ticket sold through the site (found live 2026-09-13).
		//
		// The place returns to ITS OWN category: ReleaseSoldGAUnitBySeatKey
		// never touches tier_id, and since migration 0101 the category owns
		// the row for good. Nothing resets it to a shared pool any more.
		// A staff invitation may have taken the place from the organizer's
		// blocked places (spec 46, owner decision R-2): order_items.seat_origin
		// sends it back there, everything else goes back on sale.
		target, err := SeatReleaseTargetTx(ctx, txq, ticket.ID)
		if err != nil {
			return out, err
		}
		if strings.HasPrefix(*ticket.SeatKey, "ga|") {
			if _, err := txq.ReleaseSoldGAUnitBySeatKeyTo(ctx, ticket.SessionID, *ticket.SeatKey, version, target); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return out, errors.New("GA unit " + *ticket.SeatKey + " is not releasable (not sold, or an active ticket still references it)")
				}
				return out, err
			}
			out.GAUnitReleased = true
			return out, nil
		}
		if _, err := txq.ReleaseSoldSessionSeatTo(ctx, ticket.SessionID, *ticket.SeatKey, version, target); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Either the seat is not 'sold' or another ACTIVE ticket
				// still references it — both are inconsistencies the
				// caller must not paper over.
				return out, errors.New("seat " + *ticket.SeatKey + " is not releasable (not sold, or an active ticket still references it)")
			}
			return out, err
		}
		out.SeatReleased = true
		return out, nil
	}

	// GA ticket: resolve the reservation via the checkout session, then
	// free one sold unit of the ticket's tier.
	cs, err := txq.GetCheckoutSessionByID(ctx, ticket.CheckoutSessionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, nil // orphaned checkout — nothing to release
		}
		return out, err
	}
	version, err := txq.IncrementSessionSeatStatusVersion(ctx, ticket.SessionID)
	if err != nil {
		return out, err
	}
	// Legacy shape only: a pre-AB-51 GA ticket carries no seat_key, so the
	// concrete place has to be found through the reservation. Every ticket
	// issued since AB-51 takes the seat_key branch above.
	if _, err := txq.ReleaseSoldGAUnitForReservation(ctx, ticket.SessionID, cs.ReservationID, ticket.TierID, version); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Legacy pre-AB-51 reservation without unit rows: the ledger
			// restore (caller) is the whole release.
			return out, nil
		}
		return out, err
	}
	out.GAUnitReleased = true
	return out, nil
}

// RevokeTicketArtifactsTx revokes every barcode and the static_qr/pdf/ean13
// credentials of the given tickets inside the caller's transaction.
// Best-effort per artifact (a missing credential is normal); errors are
// logged, never returned — a stray barcode row must not block a
// cancellation, and the scanner pipeline is additionally told via the
// cancellation event.
func RevokeTicketArtifactsTx(
	ctx context.Context,
	logger *slog.Logger,
	barcodeQ, credentialQ *gen.Queries,
	tx pgx.Tx,
	tickets []gen.TicketRow,
) {
	// Every statement runs in its own SAVEPOINT: one that fails must not abort
	// the transaction and leave the other tickets' barcodes scannable.
	step := func(fn func(sp pgx.Tx) error) error {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if err := fn(sp); err != nil {
			_ = sp.Rollback(ctx)
			return err
		}
		return sp.Commit(ctx)
	}
	if barcodeQ != nil {
		for _, t := range tickets {
			var barcodes []gen.BarcodeRow
			if err := step(func(sp pgx.Tx) error {
				var e error
				barcodes, e = barcodeQ.WithTx(sp).ListBarcodesByTicketID(ctx, t.ID)
				return e
			}); err != nil {
				logger.Warn("ticket.cancel: list barcodes failed",
					slog.String("ticket_id", t.ID.String()), slog.String("error", err.Error()))
				continue
			}
			for _, b := range barcodes {
				if err := step(func(sp pgx.Tx) error {
					_, e := barcodeQ.WithTx(sp).RevokeBarcode(ctx, b.ID)
					return e
				}); err != nil {
					logger.Warn("ticket.cancel: revoke barcode failed",
						slog.String("barcode_id", b.ID.String()), slog.String("error", err.Error()))
				}
			}
		}
	}
	if credentialQ != nil {
		for _, t := range tickets {
			for _, credType := range []string{"static_qr", "pdf", "ean13"} {
				if err := step(func(sp pgx.Tx) error {
					_, e := credentialQ.WithTx(sp).RevokeCredential(ctx, t.ID, credType)
					if errors.Is(e, pgx.ErrNoRows) {
						return nil
					}
					return e
				}); err != nil {
					logger.Warn("ticket.cancel: revoke credential failed",
						slog.String("ticket_id", t.ID.String()),
						slog.String("type", credType),
						slog.String("error", err.Error()))
				}
			}
		}
	}
}
