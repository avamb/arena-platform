package refunds

import (
	"context"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// AdmissionPending runs after the scanner locks the ticket. Whole-payment
// claims lock all tickets first, then recheck the other payment in a fresh
// statement. A concurrent claim therefore sees the earlier provider attempt.
func AdmissionPending(ctx context.Context, db gen.DBTX, ticketID uuid.UUID) (bool, error) {
	var checkout *uuid.UUID
	var pending, checkMoney bool
	err := db.QueryRow(ctx, `SELECT t.checkout_session_id, EXISTS (
 SELECT 1 FROM payment_intents pi JOIN refunds r ON r.payment_intent_id = pi.id
 WHERE pi.checkout_session_id=t.checkout_session_id AND r.shop_order_id IS NULL
 AND ((r.state IN ('provider_pending','manual_review') AND (r.provider_attempts > 0 OR r.provider_refund_id IS NOT NULL))
      OR (r.state='succeeded' AND r.cancel_ticket))
 AND `+refundIgnoresScanSQL+` IS NOT TRUE
 AND (COALESCE(r.ticket_id,r.cancelled_ticket_id) = t.id
      OR (COALESCE(r.ticket_id,r.cancelled_ticket_id) IS NULL AND NOT `+otherPaymentAtGateSQL("pi")+`))
 ), EXISTS (
 SELECT 1 FROM payment_intents pi JOIN refunds r ON r.payment_intent_id=pi.id
 WHERE pi.checkout_session_id=t.checkout_session_id AND r.ticket_id IS NULL
 AND r.cancelled_ticket_id IS NULL AND r.shop_order_id IS NULL AND r.settlement='provider'
 AND r.state='succeeded' AND r.origin<>'referral_cashback'
 ) FROM tickets t WHERE t.id=$1`, ticketID).Scan(&checkout, &pending, &checkMoney)
	if err != nil || pending || !checkMoney || checkout == nil {
		return pending, err
	}
	// Settlement can commit before the worker cancels the last ticket. Use the
	// same allocation rules for mixed carts, named owners and partial refunds.
	ids, err := PaidCheckoutPaymentsTx(ctx, db, *checkout)
	if err != nil {
		return false, err
	}
	money, err := CheckoutTicketMoneyTx(ctx, db, ids)
	return money.AllReturned && money.ByUnnamed, err
}
