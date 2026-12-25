// payment_amount_guard.go — a paid event must name the amount and currency
// arena asked for (PAY-14b, spec 08_architecture/39 §7).
//
// A provider whose module owns the whole normalization
// (Capabilities.WebhookConfigRouteOnly: Flitt, AllPay, PayPlus) reports what
// the buyer was charged in NormalizedEvent.AmountMinor and Currency. A Stripe
// event goes through the core envelope parser instead, which reads
// data.object.amount_total (checkout.session) or amount_received
// (payment_intent) and the currency into the same check (P0-1 defect D-01).
// A paid event that disagrees with the payment intent is not trusted with
// tickets: the intent goes to manual_review (the ops watchdog alerts on it)
// and the checkout is not completed.
package hcheckout

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// PayableTotal reads the two parts of the payment. Locks, when required, belong
// to the caller. A confirmed checkout keeps its ticket pricing snapshot.
func PayableTotal(ctx context.Context, db gen.DBTX, checkout gen.CheckoutSessionRow) (ticketPart, shopPart int64, err error) {
	if checkout.Total == nil {
		return 0, 0, nil
	}
	err = db.QueryRow(ctx, `
		SELECT COALESCE(sum(total), 0)::bigint FROM shop_orders
		WHERE checkout_session_id = $1 AND org_id = $2 AND origin = 'ticket_cart'
		  AND status NOT IN ('cancelled', 'expired')`, checkout.ID, checkout.OrgID).Scan(&shopPart)
	if err != nil {
		return 0, 0, fmt.Errorf("read linked product total: %w", err)
	}
	ticketPart = *checkout.Total
	if ticketPart < 0 || shopPart < 0 || shopPart > math.MaxInt64-ticketPart {
		return 0, 0, errors.New("invalid checkout payable total")
	}
	return ticketPart, shopPart, nil
}

// IntentAmountMismatch checks the stored total and its product portion.
func IntentAmountMismatch(pi gen.PaymentIntentRow, ticketPart, shopPart int64) string {
	if pi.Amount != ticketPart+shopPart || pi.ShopAmount != shopPart {
		return "the payment amount or its product portion disagrees with the checkout"
	}
	return ""
}

// failureCodeAmountMismatch marks an intent parked because the provider
// reported another amount or currency than arena asked for.
const failureCodeAmountMismatch = "paid_amount_mismatch"

// paidAmountMismatch explains how a paid event disagrees with the intent's
// amount and currency, or returns "" when it agrees. A paid event that names
// no amount (0) or no currency is a disagreement too (PAY-14b review L-C):
// these modules always report what was charged, and an event without it
// cannot show that the buyer paid what arena asked for.
func paidAmountMismatch(ev payments.NormalizedEvent, amount int64, currency string) string {
	switch {
	case strings.TrimSpace(ev.Currency) == "":
		return "the provider reports a payment without a currency"
	case ev.AmountMinor == 0:
		return "the provider reports a payment without an amount"
	case currency != "" && !strings.EqualFold(ev.Currency, currency):
		return fmt.Sprintf("the provider reports a payment in %s, arena asked for %s",
			strings.ToUpper(ev.Currency), strings.ToUpper(currency))
	case ev.AmountMinor != amount:
		return fmt.Sprintf(paidAmountText, ev.AmountMinor, amount)
	}
	return ""
}

// paidAmountText is payment_intents.failure_message of a payment charged with
// another amount in the right currency. paidAtLeast reads it back.
const paidAmountText = "the provider reports %d minor units paid, arena asked for %d"

// paidAtLeast reports whether a payment parked for its amount is known to have
// brought at least its own amount. Another currency, or a notice without an
// amount, is not known.
func paidAtLeast(pi gen.PaymentIntentRow) bool {
	var paid, asked int64
	_, err := fmt.Sscanf(derefStr(pi.FailureMessage), paidAmountText, &paid, &asked)
	return err == nil && paid >= pi.Amount
}
