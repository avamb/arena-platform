// disputed.go — the one rule for refunds of a payment with a dispute
// (chargeback) at the buyer's bank. While a dispute is open, the bank may
// return the money to the buyer on its own; a refund on top of it would pay
// the buyer twice. A lost dispute already returned its amount through the
// bank, so it counts like a refund that was made.
//
// The disputes of payment P are the payment_disputes rows of P, plus the
// manual rows (entered from a provider's letter) whose order was paid with
// P's checkout.
//
//   - OPEN: state needs_response, draft_ready, submitted or under_review,
//     except an inquiry the provider still lets the merchant refund. Every
//     refund is refused with refund.payment_disputed, details.reason "open".
//   - LOST: the amount of every dispute that is not an inquiry and ended
//     against the merchant (state accepted or expired, or outcome lost,
//     accepted or expired) counts as money already returned. A refund that
//     would take the live refunds plus the lost amount past the payment is
//     refused, details.reason "lost" with details.remaining.
//   - won and withdrawn never block.
//   - FINALLY LOST is narrower (finalLossSQL): the bank, or the merchant by
//     accepting, ended it. It decides about tickets (disputes package), never
//     about money: a deadline arena saw pass is counted as lost money above,
//     but the bank has not decided yet and the dispute may be reopened.
//
// A cart with tickets and goods is one charge, and a dispute is about the
// whole charge: nobody says which part the bank took. The lost amount is
// therefore subtracted from what is left of the WHOLE payment, for tickets and
// for goods alike; each part keeps its own ceiling on top. Whichever is
// refunded first may use the rest, and refunds plus losses never exceed the
// payment.
//
// The check runs on every path that SENDS money or books a refund to be
// sent: the engine's batch (and its retry), the claim before the provider
// call, the flat create and approve routes, the shop refund, the ticket
// cancellation with a refund and the referral cashback. Records of money
// that is already gone (external refunds, provider dashboard webhooks,
// Resolve) are never refused.
package refunds

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
)

// CodePaymentDisputed refuses a refund of a payment with a dispute.
const CodePaymentDisputed = "refund.payment_disputed"

// FailurePaymentDisputed is the failure_code of a refund the claim stopped
// because of a dispute, and Options' not_refundable_reason.
const FailurePaymentDisputed = "payment_disputed"

// Values of details.reason of a CodePaymentDisputed refusal.
const (
	DisputeReasonOpen = "open"
	DisputeReasonLost = "lost"
)

// openDisputeStatesSQL lists the states of a dispute still in progress.
const openDisputeStatesSQL = `('needs_response', 'draft_ready', 'submitted', 'under_review')`

// disputesOfPaymentSQL selects the disputes of the payment named by the SQL
// expression pay ("$1", "r.payment_intent_id"). A dispute stated in another
// currency than the payment counts as the whole payment.
func disputesOfPaymentSQL(pay string) string {
	return `SELECT pd.channel, pd.state, pd.outcome, pd.provider_status, pd.is_charge_refundable, pd.is_inquiry,
	       upper(btrim(pd.currency)) = upper(btrim(pp.currency)) AS same_currency,
	       CASE WHEN upper(btrim(pd.currency)) = upper(btrim(pp.currency)) THEN pd.amount_minor ELSE pp.amount END AS amount_minor
	FROM payment_disputes pd
	JOIN payment_intents pp ON pp.id = ` + pay + `
	WHERE pd.payment_intent_id = ` + pay + `
	   OR (pd.channel = 'manual' AND pd.order_id IN (
	         SELECT dso.id FROM orders dso
	         JOIN payment_intents dsp ON dsp.checkout_session_id = dso.checkout_session_id AND dsp.org_id = dso.org_id
	         WHERE dsp.id = ` + pay + `))`
}

// openDisputeSQL is true for an open dispute row aliased d.
const openDisputeSQL = `(d.state IN ` + openDisputeStatesSQL + ` AND NOT (d.is_inquiry AND d.is_charge_refundable))`

// lostDisputeSQL is true for a lost dispute row aliased d.
const lostDisputeSQL = `(NOT d.is_inquiry AND (d.state IN ('accepted', 'expired') OR d.outcome IN ('lost', 'accepted', 'expired')))`

// finalLossSQL is true for a dispute row aliased d that is FINALLY lost: the
// provider said so, or the merchant accepted it. "Submitted" waits for the
// bank, and a passed deadline is final only once the provider confirms it.
const finalLossSQL = `(NOT d.is_inquiry AND (COALESCE(d.outcome, '') = 'lost' OR d.state = 'accepted'
	OR (d.state = 'expired' AND lower(d.provider_status) = 'lost')))`

// disputeOpenListSQL / disputeLostListSQL are the rule for the payment of a
// refunds row aliased r (the queue's retry verdict, list.go).
var (
	disputeOpenListSQL = `EXISTS (SELECT 1 FROM (` + disputesOfPaymentSQL("r.payment_intent_id") + `) d WHERE ` + openDisputeSQL + `)`
	disputeLostListSQL = `COALESCE((SELECT SUM(d.amount_minor) FROM (` + disputesOfPaymentSQL("r.payment_intent_id") + `) d WHERE ` + lostDisputeSQL + `), 0)`
)

// disputeHoldSQL answers one row (open, lost) for the payment $1.
var disputeHoldSQL = `SELECT COALESCE(bool_or(` + openDisputeSQL + `), false),
	COALESCE(SUM(d.amount_minor) FILTER (WHERE ` + lostDisputeSQL + `), 0)::bigint
	FROM (` + disputesOfPaymentSQL("$1") + `) d`

// DisputeHold is what the disputes of one payment mean for its refunds.
type DisputeHold struct {
	// Open: a dispute is in progress and the charge is not refundable.
	Open bool
	// Lost is the amount the bank already returned through lost disputes.
	Lost int64
}

// rowQuerier is a pgx.Tx, a pool or a connection.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// DisputeHoldOf reads the disputes of a payment.
func DisputeHoldOf(ctx context.Context, q rowQuerier, paymentID uuid.UUID) (DisputeHold, error) {
	var h DisputeHold
	err := q.QueryRow(ctx, disputeHoldSQL, paymentID).Scan(&h.Open, &h.Lost)
	return h, err
}

// DisputeFinallyLostTx reports whether the dispute is finally lost.
func DisputeFinallyLostTx(ctx context.Context, q rowQuerier, disputeID uuid.UUID) (bool, error) {
	var lost bool
	err := q.QueryRow(ctx, `SELECT `+finalLossSQL+` FROM payment_disputes d WHERE d.id = $1`, disputeID).Scan(&lost)
	return lost, err
}

// FinalLossOfPayment sums the finally lost disputes of the payment that are
// stated in its own currency, and returns the amount of the payment. The same
// chargeback may be there twice, from the provider and entered by hand, so the
// two sources are not added up: the larger one counts.
func FinalLossOfPayment(ctx context.Context, q rowQuerier, paymentID uuid.UUID) (lost, paid int64, err error) {
	err = q.QueryRow(ctx, `SELECT
		(SELECT GREATEST(
		   COALESCE(SUM(d.amount_minor) FILTER (WHERE d.channel <> 'manual' AND d.same_currency AND `+finalLossSQL+`), 0),
		   COALESCE(SUM(d.amount_minor) FILTER (WHERE d.channel = 'manual' AND d.same_currency AND `+finalLossSQL+`), 0))::bigint
		   FROM (`+disputesOfPaymentSQL("$1")+`) d),
		(SELECT amount FROM payment_intents WHERE id = $1)`, paymentID).Scan(&lost, &paid)
	return lost, paid, err
}

// liveRefundedSQL is the sum of the live refunds of payment $1 that count
// against its budget (the same sum planBatch checks), external ones included.
const liveRefundedSQL = `SELECT (COALESCE(SUM(amount), 0) + ` + externalOnPaymentHead + `$1` + externalOnPaymentTail + `)::bigint
	FROM refunds WHERE payment_intent_id = $1 AND state NOT IN ('failed', 'rejected') AND ` + countsAgainstBudgetSQL

// DisputeRefusal is the refusal for a refund of extra more minor units on a
// payment of payAmount whose live refunds are live, or nil.
func DisputeRefusal(h DisputeHold, live, extra, payAmount int64) *Error {
	if h.Open {
		return refusal(http.StatusConflict, CodePaymentDisputed,
			"the payment has an open dispute at the buyer's bank; a refund now could pay the buyer twice",
			map[string]any{"reason": DisputeReasonOpen})
	}
	if h.Lost > 0 && live+extra+h.Lost > payAmount {
		return refusal(http.StatusConflict, CodePaymentDisputed,
			"the buyer's bank already returned this money through a lost dispute",
			map[string]any{"reason": DisputeReasonLost, "remaining": max(payAmount-live-h.Lost, 0), "lost": h.Lost})
	}
	return nil
}

// CheckDisputesTx refuses a refund of extra more minor units of payment
// paymentID because of its disputes. extra is money not yet written as a
// refunds row (0 when the row being approved is already counted). It
// returns a *Error refusal, a database error, or nil.
func CheckDisputesTx(ctx context.Context, q rowQuerier, paymentID uuid.UUID, extra int64) error {
	h, err := DisputeHoldOf(ctx, q, paymentID)
	if err != nil {
		return err
	}
	if !h.Open && h.Lost == 0 {
		return nil
	}
	var payAmount, live int64
	if err := q.QueryRow(ctx, `SELECT amount FROM payment_intents WHERE id = $1`, paymentID).Scan(&payAmount); err != nil {
		return err
	}
	if err := q.QueryRow(ctx, liveRefundedSQL, paymentID).Scan(&live); err != nil {
		return err
	}
	if ref := DisputeRefusal(h, live, extra, payAmount); ref != nil {
		return ref
	}
	return nil
}

// CheckTicketDisputesTx is CheckDisputesTx for the succeeded payment of a
// ticket's order (the ticket cancellation with refund_mode manual, where the
// organizer returns the money outside arena). extra <= 0 takes what is left
// of the ticket's price, at least one minor unit. A ticket without a
// succeeded payment is never refused here.
func CheckTicketDisputesTx(ctx context.Context, tx pgx.Tx, ticketID uuid.UUID, extra int64) error {
	var pay uuid.UUID
	err := tx.QueryRow(ctx, `SELECT p.id FROM tickets t
		JOIN payment_intents p ON p.checkout_session_id = t.checkout_session_id AND p.state = 'succeeded'
		WHERE t.id = $1 ORDER BY `+paidByAnotherSQL("p")+`, p.succeeded_at DESC NULLS LAST, p.created_at DESC LIMIT 1`, ticketID).Scan(&pay)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if extra <= 0 {
		left, priced, err := TicketPriceLeftTx(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		extra = 1
		if priced && left > 1 {
			extra = left
		}
	}
	return CheckDisputesTx(ctx, tx, pay, extra)
}

// blockDisputedAtClaim is the claim's dispute check (hold was read under the
// payment's lock; without a dispute nothing more is queried): a refund approved before
// the dispute opened (or waiting for refund.sweep) must not reach the
// provider. Under the payment's lock, a waiting refund that the rule refuses
// is stopped. One never sent is failed with payment_disputed (nothing moved;
// its scan exception is handled as blockScannedAtClaim does), except one that
// cannot be retried under an OPEN dispute: it goes to manual_review with an
// alert and cancel_ticket false, and it stops counting against the budget
// (never attempted). One whose
// earlier call ended without an answer may already have returned money: it
// goes to manual_review with an alert and keeps counting against the
// budget. It returns the stopped row, or nil.
func (e *Engine) blockDisputedAtClaim(ctx context.Context, tx pgx.Tx, id uuid.UUID, pay Payment, hold DisputeHold) (*Refund, error) {
	if !hold.Open && hold.Lost == 0 {
		return nil, nil
	}
	cur, err := getRefund(ctx, tx, id, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if cur.State != StateProviderPending || cur.ProviderRefundID != nil || cur.Provider == nil {
		return nil, nil
	}
	var live int64
	if err := tx.QueryRow(ctx, liveRefundedSQL, cur.PaymentIntentID).Scan(&live); err != nil {
		return nil, err
	}
	// The refund itself is a live provider_pending row: already in live.
	ref := DisputeRefusal(hold, live, 0, pay.Amount)
	if ref == nil {
		return nil, nil
	}
	reason := "not sent to the provider: " + ref.Message
	// A never-sent refund that cannot be retried (no ticket of its own: the
	// flat routes, the automatic cancel, the shop, a late payment; or a
	// referral cashback) must not die as failed under an OPEN dispute: if the
	// bank decides for the merchant, the money is still owed to the buyer and
	// nothing would offer it again. It waits for a person instead.
	asFailed := cur
	asFailed.State, asFailed.FailureCode = StateFailed, nil
	parkForPerson := cur.ProviderAttempts == 0 && hold.Open && !Retryable(asFailed)
	var stopped Refund
	if parkForPerson {
		stopped, err = scanRefund(tx.QueryRow(ctx, `UPDATE refunds SET state = 'manual_review',
			failure_code = $2, failure_reason = $3, cancel_ticket = false, `+reviewAlertSQL+`, updated_at = now()
			WHERE id = $1 AND state = 'provider_pending' AND provider_attempts = 0 AND provider_refund_id IS NULL
			RETURNING `+refundColumns, id, FailurePaymentDisputed,
			"nothing was sent to the provider: the payment has an open dispute at the buyer's bank. "+
				"If the dispute ends in the merchant's favour, make this refund again or pay it by hand, then close this row through resolve."))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	} else if cur.ProviderAttempts == 0 {
		stopped, err = scanRefund(tx.QueryRow(ctx, `UPDATE refunds SET state = 'failed', failed_at = now(),
			failure_code = $2, failure_reason = $3, updated_at = now()
			WHERE id = $1 AND state = 'provider_pending' AND provider_attempts = 0 AND provider_refund_id IS NULL
			RETURNING `+refundColumns, id, FailurePaymentDisputed, reason))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err := ReleaseScanExceptionsTx(ctx, tx, stopped.ID, false); err != nil {
			return nil, err
		}
	} else {
		stopped, err = scanRefund(tx.QueryRow(ctx, `UPDATE refunds SET state = 'manual_review',
			failure_code = $2, failure_reason = $3, `+reviewAlertSQL+`, updated_at = now()
			WHERE id = $1 AND state = 'provider_pending' AND provider_refund_id IS NULL
			  AND (provider_attempted_at IS NULL OR provider_attempted_at <= now() - $4::interval)
			RETURNING `+refundColumns, id, FailurePaymentDisputed,
			"an earlier call ended without an answer and the payment now has a dispute; check the provider before anything else: "+ref.Message,
			intervalText(CallStaleAfter)))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // a call is in flight; the claim refuses it too
		}
		if err != nil {
			return nil, err
		}
	}
	if err := e.writeAudit(ctx, tx, audit.Event{ActorType: "system", Action: "v1.refund.payment_disputed",
		ResourceType: "refund", ResourceID: stopped.ID.String(),
		Metadata: map[string]any{"state": stopped.State, "reason": ref.Details["reason"], "order_id": uuidString(stopped.OrderID),
			"amount": stopped.Amount, "currency": stopped.Currency, "provider_attempts": stopped.ProviderAttempts}}); err != nil {
		return nil, err
	}
	return &stopped, nil
}

// AsDisputeRefusal reports whether err is a CodePaymentDisputed refusal.
func AsDisputeRefusal(err error) (*Error, bool) {
	var ref *Error
	if errors.As(err, &ref) && ref.Code == CodePaymentDisputed {
		return ref, true
	}
	return nil, false
}
