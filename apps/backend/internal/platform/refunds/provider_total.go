// provider_total.go — arena's side of a provider's refunded total, for a
// provider that sends no refund events (AllPay, spec 39 §8 line 281). Its
// sweep compares the provider's refunded total of an order with what arena
// knows went back THROUGH THE PROVIDER; an unexplained difference is a refund
// made in the provider's dashboard and goes through
// RecordDashboardRefundGuarded with a guard that re-reads the same number
// under the payment lock.
//
// Two different sums are involved and must not be mixed:
//
//   - provider-known (providerKnownTx): refunds that reached the provider and
//     earlier dashboard refunds. Compared with the provider's total, used as
//     the `from` of the dashboard refund id and by the guard. Without external
//     refunds (the selling site returned that money, not the provider) and
//     without rows that never touched the provider.
//   - the budget (dashboardTakenTx): everything that counts against the
//     payment, external refunds included. Only for capping a dashboard refund
//     to what is left of the payment and the full-vs-partial decision.
package refunds

import (
	"context"
	"log/slog"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// notSentSQL is true for an arena refund the provider's module refused with a
// code that proves nothing was sent ($2: the codes), after its ONLY attempt:
// a second attempt means an earlier call may have sent it. Such a refund
// moved no money.
const notSentSQL = `(state = 'manual_review' AND provider_refund_id IS NULL AND provider_status = 'declined'
	AND provider_attempts = 1 AND COALESCE(failure_code, '') = ANY($2::text[]))`

// DashboardBehindNote starts the note written onto such a parked refund when
// a dashboard refund of the same payment is recorded behind it.
const DashboardBehindNote = "A refund made in the provider's dashboard was recorded meanwhile as refund "

func codes(c []string) []string {
	if c == nil {
		return []string{}
	}
	return c
}

// dashboardTakenTx is what already counts against a payment's budget when a
// dashboard refund is recorded (RecordDashboardRefund): every refund that
// reached the provider, earlier dashboard refunds among them, plus the
// external refunds of the payment's order. Refunds refused with notSent codes
// are left out (they moved no money). legacy lists the refunds parked before
// the refund engine existed, which are left out of the sum. The caller holds
// the payment's lock.
func dashboardTakenTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, notSent []string) (taken int64, legacy []uuid.UUID, err error) {
	err = tx.QueryRow(ctx, `SELECT (COALESCE(SUM(amount) FILTER (WHERE NOT (`+legacyParkedSQL+`) AND `+reachedProviderSQL+`
	                                AND NOT `+notSentSQL+`), 0)
	       + `+externalOnPaymentSQL("$1")+`)::bigint,
	       COALESCE(array_agg(id) FILTER (WHERE `+legacyParkedSQL+`), '{}')
		FROM refunds WHERE payment_intent_id = $1 AND state NOT IN ('failed', 'rejected') AND `+countsAgainstBudgetSQL,
		paymentID, codes(notSent)).Scan(&taken, &legacy)
	return taken, legacy, err
}

// providerKnownTx is the provider-known sum and the unsettled sum of a
// payment (see the file comment). unsettled: refunds whose call is in flight
// or ended without a clear answer (the uncertain sum of otherProviderRefunds,
// minus the not-sent ones) — while it is not zero the provider's total cannot
// be compared. The caller holds the payment's lock.
func providerKnownTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, notSent []string) (known, unsettled int64, err error) {
	err = tx.QueryRow(ctx, `SELECT
		COALESCE(SUM(amount) FILTER (WHERE (provider_refund_id IS NOT NULL OR provider_attempts > 0 OR origin = 'provider_dashboard')), 0)::bigint,
		COALESCE(SUM(amount) FILTER (WHERE
		         (provider_refund_id IS NULL AND provider_attempts > 0 AND state IN ('provider_pending', 'manual_review'))
		      OR (provider_refund_id IS NOT NULL AND state = 'manual_review' AND provider_status IS DISTINCT FROM 'succeeded')), 0)::bigint
		FROM refunds
		WHERE payment_intent_id = $1 AND settlement = 'provider' AND provider IS NOT NULL
		  AND state NOT IN ('failed', 'rejected') AND `+countsAgainstBudgetSQL+` AND NOT `+notSentSQL,
		paymentID, codes(notSent)).Scan(&known, &unsettled)
	return known, unsettled, err
}

// KnownProviderRefunds is arena's account of one payment's refunds, read under
// the payment's lock.
type KnownProviderRefunds struct {
	Payment Payment
	// ProviderKnown is what arena knows went back through the provider (see
	// the file comment): a provider's refunded total above it is money arena
	// cannot account for.
	ProviderKnown int64
	// Budget is what counts against the payment, external refunds included
	// (dashboardTakenTx). Informational for the sweep; the engine caps with it.
	Budget int64
	// Unsettled is the amount of refunds whose provider call is in flight or
	// ended without a clear answer.
	Unsettled int64
}

// KnownProviderRefunds reads KnownProviderRefunds for paymentID under the
// payment's lock. notSent: see DashboardRecordOptions.NotSentCodes. It writes
// nothing.
func (e *Engine) KnownProviderRefunds(ctx context.Context, paymentID uuid.UUID, notSent []string) (KnownProviderRefunds, error) {
	var out KnownProviderRefunds
	err := e.inTx(ctx, func(tx pgx.Tx) error {
		if err := LockPayment(ctx, tx, paymentID); err != nil {
			return err
		}
		pay, err := getPayment(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		known, unsettled, err := providerKnownTx(ctx, tx, paymentID, notSent)
		if err != nil {
			return err
		}
		budget, _, err := dashboardTakenTx(ctx, tx, paymentID, notSent)
		if err != nil {
			return err
		}
		out = KnownProviderRefunds{Payment: pay, ProviderKnown: known, Budget: budget, Unsettled: unsettled}
		return nil
	})
	return out, err
}

// ExpectKnownRefunds is the guard of a dashboard refund computed from
// KnownProviderRefunds: the event is recorded only for the same payment, when
// arena still knows exactly `known` went back through the provider and
// nothing is unsettled. A refund that arena recorded, started or settled in
// between makes the event stale; it is skipped and the next sweep computes it
// again.
func ExpectKnownRefunds(paymentID uuid.UUID, known int64, notSent []string) DashboardGuard {
	return func(ctx context.Context, tx pgx.Tx, pay Payment) (bool, error) {
		if pay.ID != paymentID {
			return false, nil
		}
		now, unsettled, err := providerKnownTx(ctx, tx, pay.ID, notSent)
		if err != nil {
			return false, err
		}
		return now == known && unsettled == 0, nil
	}
}

// noteDashboardBehindNotSent tells the operator, on every arena refund of the
// payment that the module refused unsent, that a dashboard refund was recorded
// behind it, and owes a fresh alert for it. Best effort, behind a SAVEPOINT:
// a failure is logged and never takes the dashboard refund down with it.
func (e *Engine) noteDashboardBehindNotSent(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID, dash Refund, notSent []string) {
	sp, err := tx.Begin(ctx)
	if err == nil {
		note := DashboardBehindNote + dash.ID.String() + " (" + strconv.FormatInt(dash.Amount, 10) + " " + dash.Currency +
			"): AllPay's unexplained difference is that refund. This refund was not sent; decide whether the buyer is still owed it."
		_, err = sp.Exec(ctx, `UPDATE refunds SET failure_reason = left(COALESCE(failure_reason, '') || ' | ' || $3, 1000),
			`+reviewAlertSQL+`, updated_at = now()
			WHERE payment_intent_id = $1 AND `+notSentSQL+` AND position($4 in COALESCE(failure_reason, '')) = 0`,
			paymentID, codes(notSent), note, dash.ID.String())
		if err == nil {
			err = sp.Commit(ctx)
		}
		if err != nil {
			_ = sp.Rollback(ctx)
		}
	}
	if err != nil {
		e.logger.Warn("refunds: noting a dashboard refund on the parked refunds of its payment failed",
			slog.String("payment_intent_id", paymentID.String()), slog.String("refund_id", dash.ID.String()), slog.String("error", err.Error()))
	}
}
