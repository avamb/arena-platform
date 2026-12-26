// checkout_buyer_cancel.go — POST /v1/public/checkout/{checkout_token}/cancel
// (spec 62 §5.4 п. 3, П-2).
//
// The buyer pressed "Back" on the provider's page, or the site's own cancel
// button: the order that was not paid is closed and its places go back on
// sale at once, instead of when the payment window ends.
//
// Before anything is written the provider is asked about every open payment
// attempt of the checkout (outside any transaction):
//
//   - paid: the order is completed through the webhook's own state machine
//     (ConfirmedPaymentApplier) and the answer is "paid" — the buyer sees
//     "thank you", nothing is cancelled;
//   - still processing (a pre-authorization, a page mid-payment): 409
//     checkout.payment_in_progress, nothing is cancelled;
//   - unpaid: the order is cancelled. A payment confirmed later is refunded
//     in full (hcheckout late_payment.go, "buyer cancelled first");
//   - not known (no answer, an error, an answer that says nothing definite, no
//     usable configuration, the attempts could not be read): 409
//     checkout.payment_in_progress with details.reason provider_unreachable.
//     Nothing is cancelled and no place is released, with keep_hold too
//     (owner's rule, 2026-12-25). The order still ends through the sweeps,
//     which ask nobody: with its hold, and a cart with goods 15 minutes after
//     its payment page (gen.LinkedPaymentHoldsStockSQL);
//   - already expired: a provider that can be asked is asked too, for
//     ReconcileMargin after the end (precheckExpiredOrder);
//   - a Stripe hosted page is asked about only when it has ended
//     (payment_page_state.go); until then it is 409
//     checkout.payment_in_progress. Paid, but the answer lacks what a payment
//     is applied with: the same 409, Stripe's notice settles it;
//   - an open embedded session (spec 65, also a prepared order the widget
//     cancels on sheet close): EXPIRED at the provider first. Expired (now
//     or already): the cancel goes on. Refused because it is paid or a
//     payment is being processed, or no answer: 409
//     checkout.payment_in_progress, nothing is cancelled.
//
// Asking is checkout_cancel_ask.go; the cancel itself checks under its locks
// that no other payment attempt appeared meanwhile.
//
// Idempotent: a repeat answers the same state with cancelled=true and writes
// nothing. The answer is always the public status the order now has; the
// site then shows it (GET /v1/public/checkout/{token} answers the same).
package hfeed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

// ErrCodePaymentInProgress answers a cancel while a payment may still land.
const ErrCodePaymentInProgress = "checkout.payment_in_progress"

// checkoutCancelMaxBody is how much of a cancel body is read.
const checkoutCancelMaxBody = 4 * 1024

// PublicCheckoutCancelRequest is the optional body of
// POST /v1/public/checkout/{checkout_token}/cancel.
type PublicCheckoutCancelRequest struct {
	// KeepHold keeps the seats of a seat hold of the click in the hold with
	// its expires_at: the order is cancelled and the hold is back on the
	// select step (spec 67 section 4.5). Ignored on the old path.
	KeepHold bool `json:"keep_hold,omitempty"`
}

// CancelReasonProviderUnreachable is details.reason of the 409 when nobody
// could say whether the order was paid.
const CancelReasonProviderUnreachable = "provider_unreachable"

// WithPaymentApplier wires the webhook state machine the cancel route uses
// when the provider says the order was paid after all.
func (h *Handler) WithPaymentApplier(apply ConfirmedPaymentApplier) *Handler {
	h.paymentApplier = apply
	return h
}

// HandlePublicCheckoutCancel serves POST /v1/public/checkout/{checkout_token}/cancel.
func (h *Handler) HandlePublicCheckoutCancel(w http.ResponseWriter, r *http.Request) {
	if h.checkoutQueries == nil || h.reservationQueries == nil || h.pool == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}
	checkoutToken := chi.URLParam(r, "checkout_token")
	if !h.enforceRateLimit(w, r, "checkout.rate_limited", h.rl.CheckCheckoutToken, checkoutToken) {
		return
	}
	ctx := r.Context()

	// The body is optional: {"keep_hold": true} keeps the seats of a hold of
	// the click (spec 67 section 4.5). An unreadable body is refused.
	var req PublicCheckoutCancelRequest
	if body, rerr := io.ReadAll(io.LimitReader(r.Body, checkoutCancelMaxBody)); rerr != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			"checkout.invalid_body", "We could not read the request body.", r,
		))
		return
	} else if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"checkout.invalid_json", "The request body is not valid JSON. Fix it and send it again.", r,
			))
			return
		}
	}

	cs, err := h.checkoutQueries.GetCheckoutSessionByToken(ctx, checkoutToken)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
				"checkout.not_found", "We cannot find this checkout. Open the ticket page again.", r,
			))
			return
		}
		h.writeCancelLookupFailed(w, r, err)
		return
	}

	// Settled states need no provider call.
	switch cs.State {
	case "completed":
		h.writeCancelAnswer(w, checkoutToken, "paid", false)
		return
	case "abandoned":
		h.writeCancelAnswer(w, checkoutToken, "cancelled", true)
		return
	}

	// One time limit for every question of this request, however many times
	// they are asked: it is what the buyer waits at most for the provider.
	askCtx, stopAsking := context.WithTimeout(context.WithoutCancel(ctx), cancelAskTimeout)
	defer stopAsking()
	if cs.State == "expired" {
		switch h.precheckExpiredOrder(ctx, askCtx, cs) {
		case precheckPaid:
			h.writeCancelAnswer(w, checkoutToken, publicStatusPaid, false)
		case precheckInProgress:
			writeCancelPaymentInProgress(w, r)
		case precheckUnreachable:
			writeCancelProviderUnreachable(w, r)
		default:
			h.writeCancelAnswer(w, checkoutToken, publicStatusExpired, false)
		}
		return
	}
	via, _ := audit.ClientChannelFromContext(ctx)
	var res hcheckout.BuyerCancelResult
	for attempt := 1; ; attempt++ {
		verdict, unpaid := h.precheckOpenPayments(ctx, askCtx, cs)
		switch verdict {
		case precheckPaid:
			h.writeCancelAnswer(w, checkoutToken, publicStatusPaid, false)
			return
		case precheckInProgress:
			writeCancelPaymentInProgress(w, r)
			return
		case precheckUnreachable:
			writeCancelProviderUnreachable(w, r)
			return
		}
		res, err = hcheckout.CancelUnpaidCheckout(ctx, h.pool, h.checkoutQueries, h.audit, hcheckout.BuyerCancelInput{
			CheckoutSessionID: cs.ID,
			ActorLabel:        "buyer:checkout_token",
			Via:               via,
			IP:                h.clientIP(r),
			Now:               time.Now().UTC(),
			KeepHold:          req.KeepHold,
			UnpaidAttempts:    unpaid,
		})
		if err != nil || res.Outcome != hcheckout.BuyerCancelPaymentOpen {
			break
		}
		// A payment event is being written, or a new attempt was recorded,
		// after the provider answered. Ask again: by then it is settled.
		if attempt == cancelAskAttempts {
			writeCancelPaymentInProgress(w, r)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cancelAskPause):
		}
	}
	if err != nil {
		h.logger.Error("public_checkout_cancel: cancel failed",
			slog.String("checkout_session_id", cs.ID.String()), slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"checkout.cancel_failed", "We could not cancel the order. Try again in a minute.", r,
		))
		return
	}
	switch res.Outcome {
	case hcheckout.BuyerCancelCancelled:
		h.logger.Info("public_checkout_cancel: the buyer cancelled an unpaid order",
			slog.String("checkout_session_id", cs.ID.String()),
			slog.Bool("hold_kept", res.HoldKept))
		if req.KeepHold {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{
				"checkout_token": checkoutToken,
				"status":         publicStatusCancelled,
				"cancelled":      true,
				"hold_kept":      res.HoldKept,
			})
			return
		}
		h.writeCancelAnswer(w, checkoutToken, publicStatusCancelled, true)
	case hcheckout.BuyerCancelAlreadyCancelled:
		h.writeCancelAnswer(w, checkoutToken, publicStatusCancelled, true)
	case hcheckout.BuyerCancelPaid:
		h.writeCancelAnswer(w, checkoutToken, publicStatusPaid, false)
	case hcheckout.BuyerCancelExpired:
		h.writeCancelAnswer(w, checkoutToken, publicStatusExpired, false)
	default:
		// The checkout may have changed while cancellation was in flight.
		// Use the latest session and the same status mapping as GET.
		current, err := h.checkoutQueries.GetCheckoutSessionByToken(ctx, checkoutToken)
		if err != nil {
			h.writeCancelLookupFailed(w, r, err)
			return
		}
		h.writeCancelAnswer(w, checkoutToken, h.currentPublicStatus(ctx, current), false)
	}
}

func (h *Handler) writeCancelLookupFailed(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.Error("public_checkout_cancel: session lookup failed", slog.String("error", err.Error()))
	httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
		"checkout.lookup_failed", "We could not load this checkout. Try again in a minute.", r,
	))
}

// currentPublicStatus is the public status GET /v1/public/checkout/{token}
// reports for cs: the session state refined by its order through the one
// mapping (checkoutStatusToPublic, then publicOrderStatus).
func (h *Handler) currentPublicStatus(ctx context.Context, cs gen.CheckoutSessionRow) string {
	status := checkoutStatusToPublic(cs.State)
	if ord, err := h.checkoutQueries.GetOrderByCheckoutSession(ctx, cs.ID); err == nil {
		status = publicOrderStatus(status, ord.Status)
	}
	return status
}

func writeCancelPaymentInProgress(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
		ErrCodePaymentInProgress,
		"Your payment is still being processed, so the order cannot be cancelled now. Check the order status in a minute.", r,
	))
}

func writeCancelProviderUnreachable(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
		ErrCodePaymentInProgress,
		"We are checking the payment for this order. If you have paid, do not pay again. Try again a little later.", r,
		map[string]any{"reason": CancelReasonProviderUnreachable},
	))
}

func (h *Handler) writeCancelAnswer(w http.ResponseWriter, token, status string, cancelled bool) {
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"checkout_token": token,
		"status":         status,
		"cancelled":      cancelled,
	})
}
