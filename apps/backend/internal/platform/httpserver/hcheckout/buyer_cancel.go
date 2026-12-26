// buyer_cancel.go — the buyer cancels an unpaid order (spec 62 §5.4 п. 3,
// П-2): "Back" on the provider's page, or the site's own cancel button.
//
// One transaction, retried whole on a deadlock like every hold mutation:
//
//  1. a hold_token checkout locks the reservation first, then the checkout
//     and order. The old path locks the checkout and order before the
//     reservation. The checkout must still point to the reservation read
//     before locking;
//  2. the state is decided from the rows read under those locks: a checkout
//     already completed (or an order already paid) is NOT cancelled — the
//     buyer sees "thank you"; an expired one is left as it is (its places
//     went back with the sweep); an abandoned one answers as cancelled again
//     (idempotent);
//  3. the hold goes back through releaseHoldTx — the one release path shared
//     with ReleaseHold, which keeps the lock order sessions → inventory_ledger
//     and the seat/GA/legacy capacity branches in one place;
//  4. the checkout becomes 'abandoned', the order 'cancelled'
//     (order_events.cancelled reason buyer_cancelled), and an audit row is
//     written on the same transaction.
//
// The payment intent is deliberately LEFT OPEN: if the provider still
// confirms a payment after this (the buyer paid on another tab, the provider
// did not answer the pre-check), that event must reach the webhook state
// machine, which turns it into a full refund (late_payment.go). A terminal
// intent would swallow it.
//
// Asking the provider whether the order was paid is the caller's job, done
// BEFORE this function (a network call never runs inside the transaction).
// UnpaidAttempts names the attempts the provider answered about; under the
// locks an attempt it does not name, or one a payment event is moving at this
// moment, stops the cancel (BuyerCancelPaymentOpen).
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/ordering"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// BuyerCancelReason is the order_events.cancelled reason of a buyer's cancel.
const BuyerCancelReason = "buyer_cancelled"

// PaymentStartRefusedReason is the order_events.cancelled reason when the
// payment provider refused for good to open the payment page right after
// the hold was taken (F-BR-03): the places go back at once.
const PaymentStartRefusedReason = "payment_start_refused"

// BuyerCancelOutcome is what CancelUnpaidCheckout did.
type BuyerCancelOutcome string

// Outcomes of CancelUnpaidCheckout.
const (
	// BuyerCancelCancelled: the hold went back, the order is cancelled.
	BuyerCancelCancelled BuyerCancelOutcome = "cancelled"
	// BuyerCancelAlreadyCancelled: a repeat; nothing was written.
	BuyerCancelAlreadyCancelled BuyerCancelOutcome = "already_cancelled"
	// BuyerCancelPaid: the order was paid first; nothing was cancelled.
	BuyerCancelPaid BuyerCancelOutcome = "paid"
	// BuyerCancelExpired: the order had already expired; nothing to do.
	BuyerCancelExpired BuyerCancelOutcome = "expired"
	// BuyerCancelUnderReview: an operator holds the order (manual_review).
	BuyerCancelUnderReview BuyerCancelOutcome = "under_review"
	// BuyerCancelStale: the checkout no longer matches the reservation read
	// before locking. The caller reports the current public status.
	BuyerCancelStale BuyerCancelOutcome = "stale"
	// BuyerCancelPaymentOpen: a payment attempt the caller did not ask about,
	// or one that is being written now. Nothing was cancelled; ask again.
	BuyerCancelPaymentOpen BuyerCancelOutcome = "payment_open"
)

// BuyerCancelInput names the checkout and who asked.
type BuyerCancelInput struct {
	CheckoutSessionID uuid.UUID
	// ActorLabel goes to the audit metadata (never actor_id, which is a
	// uuid column): e.g. "buyer:checkout_token".
	ActorLabel string
	// Reason is the order_events.cancelled reason; empty means
	// BuyerCancelReason. The checkout start uses PaymentStartRefusedReason
	// when the provider refused to open the payment page.
	Reason string
	// Via is the client channel, for the audit trail.
	Via string
	IP  string
	Now time.Time
	// KeepHold keeps the places of a seat hold of the click (spec 67
	// section 4.5): the order is cancelled and the checkout abandoned, but
	// the reservation keeps its seats and its expires_at, back on the select
	// step. A reservation without a hold key (the old path, the gateway) is
	// released as before whatever this says.
	KeepHold bool
	// RefusedPaymentID, when set, is the payment attempt whose page the
	// provider definitively refused: nobody holds its address. It does not
	// keep the goods of this checkout reserved, as an open attempt otherwise
	// does (a payment may still be arriving on its page).
	RefusedPaymentID uuid.UUID
	// UnpaidAttempts, when not nil, are the payment attempts the provider said
	// nobody paid: the cancel goes on only when the checkout has no other
	// attempt that may be paid. nil skips the check (the callers that close a
	// checkout nobody can pay any more).
	UnpaidAttempts []uuid.UUID
	// DeferShopClose requires the caller to close this checkout's shop order
	// after it finishes the ticket writes of the replacement checkout.
	DeferShopClose bool
}

// ErrCheckoutNotFound: no checkout session with that id.
var ErrCheckoutNotFound = errors.New("hcheckout: checkout session not found")

// BuyerCancelResult is the outcome and the order it concerned.
type BuyerCancelResult struct {
	Outcome BuyerCancelOutcome
	OrderID *uuid.UUID
	// HoldKept: a KeepHold cancel left the seats in the open hold.
	HoldKept bool
}

// CancelUnpaidCheckout runs the buyer's cancel. auditW may be nil (tests);
// a configured writer's failure fails the cancel.
func CancelUnpaidCheckout(ctx context.Context, pool TxStarter, q *gen.Queries, auditW audit.Writer, in BuyerCancelInput) (BuyerCancelResult, error) {
	if pool == nil || q == nil {
		return BuyerCancelResult{}, errors.New("hcheckout: CancelUnpaidCheckout requires a pool and queries")
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	var out BuyerCancelResult
	err := retryOnSerializationFailure(ctx, holdMutationRetryAttempts, func() error {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return fmt.Errorf("hcheckout: begin buyer cancel tx: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		res, write, err := CancelUnpaidCheckoutTx(ctx, tx, q.WithTx(tx), auditW, in)
		if err != nil {
			return err
		}
		if write {
			if err := tx.Commit(ctx); err != nil {
				return fmt.Errorf("hcheckout: commit buyer cancel: %w", err)
			}
		}
		out = res
		return nil
	})
	return out, err
}

// releaseHoldIfNotKept gives the hold back through releaseHoldTx unless a
// KeepHold cancel kept it.
func releaseHoldIfNotKept(ctx context.Context, txq *gen.Queries, reservationID uuid.UUID, kept bool) (gen.ReservationRow, error) {
	if kept {
		return gen.ReservationRow{}, nil
	}
	return releaseHoldTx(ctx, txq, reservationID)
}

// paymentMayStillLand reports whether the locked checkout has a payment attempt
// that is not failed and either is not in unpaid, or is held by another
// transaction. The payment webhook locks the attempt first and the checkout
// second, so the attempts are only TRIED here (SKIP LOCKED): waiting for one
// under the checkout's lock would be a deadlock. A webhook that comes after
// this lock waits for the cancel and takes the late-payment path.
func paymentMayStillLand(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID, unpaid []uuid.UUID) (bool, error) {
	var open bool
	if err := tx.QueryRow(ctx, `
		WITH ours AS (
			SELECT id, state FROM payment_intents
			WHERE checkout_session_id = $1 AND id = ANY($2::uuid[])
			FOR NO KEY UPDATE SKIP LOCKED
		)
		SELECT EXISTS (
			SELECT 1 FROM payment_intents p
			WHERE p.checkout_session_id = $1 AND p.state <> 'failed'
			  AND NOT EXISTS (SELECT 1 FROM ours
				WHERE ours.id = p.id AND ours.state NOT IN ('succeeded', 'manual_review')))`,
		checkoutID, unpaid).Scan(&open); err != nil {
		return false, fmt.Errorf("hcheckout: check the payment attempts: %w", err)
	}
	return open, nil
}

// CancelUnpaidCheckoutTx is the transaction body, on the caller's
// transaction; write reports whether anything must be committed. Besides
// CancelUnpaidCheckout, hfeed runs it when a new checkout of the same buyer
// closes an older one that can no longer be paid (reason
// ordering.ReasonSupersededByNewCheckout).
func CancelUnpaidCheckoutTx(ctx context.Context, tx pgx.Tx, txq *gen.Queries, auditW audit.Writer, in BuyerCancelInput) (BuyerCancelResult, bool, error) {
	// Token holds use the same order as the token-based mutations. For a
	// direct checkout, take the checkout first, as the expiry sweep does.
	// In either case recheck the link under the checkout lock.
	var reservationID uuid.UUID
	var hasToken bool
	err := tx.QueryRow(ctx, `SELECT r.id, r.hold_token_hash IS NOT NULL
		FROM checkout_sessions cs JOIN reservations r ON r.id = cs.reservation_id
		WHERE cs.id = $1`, in.CheckoutSessionID).Scan(&reservationID, &hasToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return BuyerCancelResult{}, false, ErrCheckoutNotFound
	}
	if err != nil {
		return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: read hold of checkout: %w", err)
	}
	var hold gen.HoldCheckoutRow
	if hasToken {
		var lockErr error
		hold, lockErr = txq.LockHoldCheckout(ctx, reservationID)
		switch {
		case errors.Is(lockErr, pgx.ErrNoRows):
			return BuyerCancelResult{Outcome: BuyerCancelStale}, false, nil
		case lockErr != nil:
			return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: lock hold: %w", lockErr)
		}
	}
	var state string
	var linkedReservationID, orgID uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT state, reservation_id, org_id FROM checkout_sessions WHERE id = $1 FOR UPDATE`,
		in.CheckoutSessionID).Scan(&state, &linkedReservationID, &orgID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return BuyerCancelResult{}, false, ErrCheckoutNotFound
		}
		return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: lock checkout: %w", err)
	}
	if linkedReservationID != reservationID {
		return BuyerCancelResult{Outcome: BuyerCancelStale}, false, nil
	}
	if !hasToken {
		hold, err = txq.LockHoldCheckout(ctx, reservationID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return BuyerCancelResult{Outcome: BuyerCancelStale}, false, nil
		case err != nil:
			return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: lock hold: %w", err)
		}
	}

	var res BuyerCancelResult
	var ord *gen.OrderRow
	if o, err := txq.GetOrderByCheckoutSession(ctx, in.CheckoutSessionID); err == nil {
		locked, lerr := txq.LockOrderForUpdate(ctx, o.ID, o.OrgID)
		if lerr != nil {
			return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: lock order: %w", lerr)
		}
		ord = &locked
		id := locked.ID
		res.OrderID = &id
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: load order: %w", err)
	}

	switch {
	case state == "completed" || (ord != nil && ord.Status == ordering.StatusPaid):
		res.Outcome = BuyerCancelPaid
		return res, false, nil
	// An order cancelled while its checkout stayed open (superseded before the
	// 2026-11-25 fix) falls through: its hold is released and the checkout
	// abandoned; ordering.Cancel below is a no-op on it.
	case state == "abandoned" || (ord != nil && ord.Status == ordering.StatusCancelled &&
		state != "pricing_confirmed" && state != "created"):
		res.Outcome = BuyerCancelAlreadyCancelled
		return res, false, nil
	case state == "expired" || (ord != nil && ord.Status == ordering.StatusExpired):
		res.Outcome = BuyerCancelExpired
		return res, false, nil
	case state == "manual_review" || (ord != nil && ord.Status != ordering.StatusPendingPayment &&
		ord.Status != ordering.StatusCancelled):
		res.Outcome = BuyerCancelUnderReview
		return res, false, nil
	}

	if in.UnpaidAttempts != nil {
		open, err := paymentMayStillLand(ctx, tx, in.CheckoutSessionID, in.UnpaidAttempts)
		if err != nil {
			return BuyerCancelResult{}, false, err
		}
		if open {
			res.Outcome = BuyerCancelPaymentOpen
			return res, false, nil
		}
	}

	released := true
	kept := false
	if in.KeepHold {
		switch {
		case hold.State == "converted":
			res.Outcome = BuyerCancelPaid
			return res, false, nil
		case hold.HasHoldToken:
			// Open: the seats stay in the hold. Closed by a sweep: there
			// is nothing to give back. The records are closed below.
			released = false
			kept = true
			res.HoldKept = hold.State == "draft" || hold.State == "active"
		}
	}
	if _, err := releaseHoldIfNotKept(ctx, txq, reservationID, kept); err != nil {
		var nr *NotReleasableError
		switch {
		case errors.As(err, &nr) && nr.State == "converted":
			// Converted means sold: the payment won the race.
			res.Outcome = BuyerCancelPaid
			return res, false, nil
		case errors.As(err, &nr), errors.Is(err, ErrHoldNotFound):
			// Already expired or released by a sweep: there is nothing to
			// give back, the records are still closed below.
			released = false
		default:
			return BuyerCancelResult{}, false, err
		}
	}
	if _, err := txq.AbandonCheckoutSession(ctx, in.CheckoutSessionID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: abandon checkout: %w", err)
	}
	reason := in.Reason
	if reason == "" {
		reason = BuyerCancelReason
	}
	if ord != nil {
		if _, err := ordering.Cancel(ctx, txq, ordering.CancelInput{
			OrderID: ord.ID, OrgID: ord.OrgID, Actor: ordering.ActorSystem,
			Reason: reason, Now: in.Now,
		}); err != nil {
			return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: cancel order: %w", err)
		}
	}
	if auditW != nil {
		meta := map[string]any{
			"checkout_session_id": in.CheckoutSessionID.String(),
			"reservation_id":      reservationID.String(),
			"hold_released":       released,
			"hold_kept":           res.HoldKept,
			"actor_label":         in.ActorLabel,
			"reason":              reason,
			"via":                 in.Via,
			"org_id":              orgID.String(),
		}
		if ord != nil {
			meta["order_id"] = ord.ID.String()
			meta["order_number"] = ord.SystemID
		}
		if err := auditW.WriteTx(ctx, tx, audit.Event{
			OccurredAt: in.Now, ActorType: "anonymous",
			Action: "v1.checkout.buyer_cancel", ResourceType: "checkout_session",
			ResourceID: in.CheckoutSessionID.String(), IP: in.IP, Metadata: meta,
		}); err != nil {
			return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: audit buyer cancel: %w", err)
		}
	}
	if !in.DeferShopClose {
		if in.RefusedPaymentID != uuid.Nil {
			err = shop.CloseRefusedLinkedShopOrderTx(ctx, txq, in.CheckoutSessionID, in.RefusedPaymentID, shop.StatusCancelled)
		} else {
			err = shop.CloseLinkedShopOrderTx(ctx, txq, in.CheckoutSessionID, shop.StatusCancelled)
		}
		if err != nil {
			return BuyerCancelResult{}, false, fmt.Errorf("hcheckout: close linked shop order: %w", err)
		}
	}
	res.Outcome = BuyerCancelCancelled
	return res, true, nil
}
