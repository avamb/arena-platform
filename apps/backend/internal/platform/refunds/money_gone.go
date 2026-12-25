// money_gone.go: is the whole payment of an order back with the buyer, partly
// through refunds and partly through finally lost disputes?
//
// Either of the two may come last, so both ask for the same check
// (JobTicketsAfterLoss): a dispute that becomes finally lost, and a refund
// whose money went back (QueueLossCheckTx). Refunds alone never ask: they keep
// their own rules for the tickets.
package refunds

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// JobTicketsAfterLoss cancels the tickets of an order whose whole payment went
// back and lost at least one dispute (handler: disputes package).
const JobTicketsAfterLoss = "dispute.tickets_after_loss"

// FinalLossMark is the provider_event_id of the journal event written when a
// dispute is seen becoming finally lost. A dispute lost before this rule
// existed has no mark, and a refund that settles later on its order starts
// nothing: nobody promised the organizer that those tickets would go.
const FinalLossMark = "arena.final_loss"

// TicketLostReason is payload.reason of the order event of a ticket that a lost
// dispute cancelled.
const TicketLostReason = "lost_dispute"

// lossJobAttempts is max_attempts of the job.
const lossJobAttempts = 5

// MoneyGone is what went back to the buyer of one payment.
type MoneyGone struct {
	// Lost: the finally lost disputes. Provider disputes add up; the rows
	// entered by hand may be the same chargebacks, so the larger of the two
	// sums counts. Another currency than the payment's counts as nothing.
	Lost int64
	// Refunded: the refunds whose money went back (state succeeded), made in
	// the provider's dashboard and outside arena included. Records that may be
	// the same money are not added up (moneyGoneSQL). A referral cashback
	// counts once it succeeded: it is a reward, but it left this payment.
	Refunded int64
	// Paid is the amount of the payment, goods included.
	Paid int64
}

// Total is what went back, never more than was paid: a dispute may be about
// money that a refund returned before.
func (m MoneyGone) Total() int64 { return min(m.Lost+m.Refunded, m.Paid) }

// Whole reports that nothing of the payment is left and a final loss is a part
// of that.
func (m MoneyGone) Whole() bool { return m.Lost > 0 && m.AllBack() }

// AllBack reports that nothing of the payment is left, whatever returned it.
func (m MoneyGone) AllBack() bool { return m.Paid > 0 && m.Total() >= m.Paid }

// FinalLossSQL is finalLossSQL for the disputes package.
const FinalLossSQL = finalLossSQL

// moneyGoneSQL answers (lost, refunded, paid) for the payment $1. The same
// return may be recorded twice: by the provider and by the seller, who often
// returns the money in the provider's dashboard and then tells arena. In doubt
// the smaller sum counts, because a cancelled ticket is not given back.
//
//   - proven (p): the provider named the refund; each one is money of its own.
//     So is a referral cashback (c), which nobody records twice.
//   - noid (n): a refund closed without the provider's id, and outside (x):
//     one recorded as made outside arena. Either may be the same money as
//     another row.
//
// Per ticket or goods order the largest of the three counts (x up to the
// ticket's price). What n and x add there is compared with the proven refunds
// that name nothing (made in the dashboard), not added to them; n and x that
// name nothing are compared with everything.
var moneyGoneSQL = `SELECT
	(SELECT GREATEST(
	   COALESCE(SUM(d.amount_minor) FILTER (WHERE d.channel <> 'manual' AND d.same_currency AND ` + finalLossSQL + `), 0),
	   COALESCE(SUM(d.amount_minor) FILTER (WHERE d.channel = 'manual' AND d.same_currency AND ` + finalLossSQL + `), 0))::bigint
	   FROM (` + disputesOfPaymentSQL("$1") + `) d),
	(SELECT COALESCE((SELECT SUM(c.amount) FROM refunds c WHERE c.payment_intent_id = pi.id AND c.settlement = 'provider'
	   AND c.state = 'succeeded' AND c.origin = '` + OriginReferralCashback + `' AND COALESCE(c.provider_refund_id, '') <> ''
	   AND upper(btrim(c.currency)) = upper(btrim(pi.currency))), 0) + GREATEST(
	   COALESCE(SUM(k.p) FILTER (WHERE k.named), 0) + GREATEST(
	     COALESCE(SUM(k.p) FILTER (WHERE NOT k.named), 0),
	     COALESCE(SUM(GREATEST(k.p, k.n, LEAST(k.x, COALESCE(k.price, k.x))) - k.p) FILTER (WHERE k.named), 0)),
	   COALESCE(MAX(k.n) FILTER (WHERE NOT k.named), 0),
	   COALESCE(MAX(k.x) FILTER (WHERE NOT k.named), 0))::bigint
	 FROM (
	   SELECT b.ticket IS NOT NULL OR b.goods IS NOT NULL AS named,
	          COALESCE(SUM(b.amount) FILTER (WHERE b.kind = 'p'), 0) AS p,
	          COALESCE(SUM(b.amount) FILTER (WHERE b.kind = 'n'), 0) AS n,
	          COALESCE(SUM(b.amount) FILTER (WHERE b.kind = 'x'), 0) AS x,
	          CASE WHEN b.ticket IS NOT NULL THEN
	            (SELECT oi.total FROM order_items oi WHERE oi.ticket_id = b.ticket ORDER BY oi.id DESC LIMIT 1) END AS price
	   FROM (SELECT r.amount, COALESCE(r.ticket_id, r.cancelled_ticket_id) AS ticket, r.shop_order_id AS goods,
	                CASE WHEN r.settlement = 'external' THEN 'x'
	                     WHEN COALESCE(r.provider_refund_id, '') = '' THEN 'n' ELSE 'p' END AS kind
	         FROM refunds r
	         WHERE r.state = 'succeeded' AND r.origin <> '` + OriginReferralCashback + `'
	           AND upper(btrim(r.currency)) = upper(btrim(pi.currency))
	           AND (r.payment_intent_id = pi.id OR (r.settlement = 'external' AND r.order_id IN (
	                 SELECT o.id FROM orders o WHERE o.checkout_session_id = pi.checkout_session_id AND o.org_id = pi.org_id)))) b
	   GROUP BY b.ticket, b.goods) k),
	pi.amount
	FROM payment_intents pi WHERE pi.id = $1`

// MoneyGoneTx reads what went back of the payment. The caller holds
// LockPayment.
func MoneyGoneTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID) (MoneyGone, error) {
	var m MoneyGone
	err := tx.QueryRow(ctx, moneyGoneSQL, paymentID).Scan(&m.Lost, &m.Refunded, &m.Paid)
	return m, err
}

// queueLossCheckSQL queues the job when the payment has a finally lost
// dispute whose loss was seen by this rule.
var queueLossCheckSQL = `INSERT INTO worker_jobs (job_type, payload, max_attempts, status, scheduled_at)
	SELECT '` + JobTicketsAfterLoss + `', jsonb_build_object('dispute_id', d.id::text), $2::int, 'pending', now()
	FROM (` + disputesOfPaymentSQL("$1") + `) d
	WHERE ` + finalLossSQL + ` AND EXISTS (SELECT 1 FROM payment_dispute_events m
	      WHERE m.dispute_id = d.id AND m.provider_event_id = '` + FinalLossMark + `')
	ORDER BY d.id DESC LIMIT 1`

// QueueLossCheckTx is called when money of a refund of the payment went back:
// if a dispute of the payment was finally lost before, the two together may
// cover the payment. The success of the refund is either committed already, or
// it is in this transaction under LockPayment, which the job takes too: so of
// a loss and a refund at the same moment, one always sees the other.
func QueueLossCheckTx(ctx context.Context, tx pgx.Tx, paymentID uuid.UUID) error {
	_, err := tx.Exec(ctx, queueLossCheckSQL, paymentID, lossJobAttempts)
	return err
}

// QueueCheckoutLossCheckTx is QueueLossCheckTx for money returned outside
// arena, which names an order and no payment.
func QueueCheckoutLossCheckTx(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID) error {
	ids, err := PaidCheckoutPaymentsTx(ctx, tx, checkoutID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := QueueLossCheckTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}
