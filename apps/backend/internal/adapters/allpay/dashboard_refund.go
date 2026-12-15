// dashboard_refund.go — refunds made in the AllPay dashboard (spec
// 08_architecture/39_allpay_payment_provider_ru.md §8, line 281).
//
// AllPay sends no refund callback and mints no refund id. The only trace of a
// refund the organizer made in the AllPay dashboard is the order's refunded
// total in paymentstatus. The refund-dashboard sweep (internal/platform/
// allpayrefundsweep) compares that total with what arena knows and names the
// unexplained difference with a deterministic id:
//
//	allpay-dash:<order_id>:<from>-<to>
//
// from is the refunded total arena could account for when the difference
// was found, to is AllPay's refunded total, both in minor units. The amount
// of the dashboard refund is to − from. The same state always yields the same
// id, so a repeated sweep finds the row it wrote and changes nothing.
//
// RefundStatus (payments.RefundLookup) serves such an id from the order's
// paymentstatus answer, so the generic dashboard-refund path of the refund
// engine reads the refund back from AllPay exactly as it reads a Stripe
// refund back.
package allpay

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// dashboardRefundPrefix starts every id DashboardRefundID mints.
const dashboardRefundPrefix = "allpay-dash:"

var _ payments.RefundLookup = (*Adapter)(nil)

// ErrRefundedTotalUnclear: AllPay's answer does not state a refunded total
// arena can compare (a partial refund without a part, an answer without an
// amount or a currency, a charge in another currency, a reservation). Never
// a reason to record anything; a human looks at the order.
var ErrRefundedTotalUnclear = errors.New("allpay: the order's refunded total is unclear")

// ErrOrderNotPaid: AllPay reports the order unpaid, so nothing can have been
// refunded on it.
var ErrOrderNotPaid = errors.New("allpay: the order is not paid")

// NotSentRefundCodes are the failure codes Refund raises BEFORE it sends
// anything to AllPay (every review() of refund.go happens before the refund
// call): an arena refund refused with one of them on its only attempt moved
// no money. RefundCodeAPIRefused and RefundCodeProcessorRefused come from
// AllPay's answer to a sent call and are not among them.
func NotSentRefundCodes() []string {
	return []string{RefundCodeNotPaid, RefundCodeCurrency, RefundCodeKnowsLess, RefundCodeUnexplained,
		RefundCodeOverRemaining, RefundCodePartialUnclear, RefundCodeOrderNotFound}
}

// DashboardRefundID names the refund that took AllPay's refunded total of
// orderID from fromMinor (what arena could account for) to toMinor.
func DashboardRefundID(orderID string, fromMinor, toMinor int64) string {
	return dashboardRefundPrefix + strings.TrimSpace(orderID) + ":" +
		strconv.FormatInt(fromMinor, 10) + "-" + strconv.FormatInt(toMinor, 10)
}

// ParseDashboardRefundID reads an id DashboardRefundID minted. ok is false for
// anything else (arena's own `<order_id>/<refund_id>` ids among them) and for
// an id whose range is not 0 <= from < to.
func ParseDashboardRefundID(id string) (orderID string, fromMinor, toMinor int64, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(id), dashboardRefundPrefix)
	if !found {
		return "", 0, 0, false
	}
	i := strings.LastIndex(rest, ":")
	if i <= 0 || i == len(rest)-1 {
		return "", 0, 0, false
	}
	orderID, span := rest[:i], rest[i+1:]
	fromText, toText, found := strings.Cut(span, "-")
	if !found {
		return "", 0, 0, false
	}
	from, err1 := strconv.ParseInt(fromText, 10, 64)
	to, err2 := strconv.ParseInt(toText, 10, 64)
	if err1 != nil || err2 != nil || from < 0 || to <= from || strings.TrimSpace(orderID) != orderID {
		return "", 0, 0, false
	}
	return orderID, from, to, true
}

// RefundedTotal is AllPay's account of the money returned on one order.
type RefundedTotal struct {
	OrderID string
	// RefundedMinor is what AllPay says was refunded so far: 0 for a paid
	// order, the charged amount for status 3, the `refunded` field for 4.
	RefundedMinor int64
	// ChargedMinor is what the buyer was charged (amount − discount).
	ChargedMinor int64
	// Currency is the display currency all amounts are in.
	Currency string
	// Status is AllPay's order status (1, 3 or 4).
	Status int
}

// RefundedTotal reads the order back (paymentstatus) and states its refunded
// total. It never sends anything. ErrOrderNotFound, ErrOrderNotPaid and
// ErrRefundedTotalUnclear are verdicts on the order; any other error is a
// failed read.
func (a *Adapter) RefundedTotal(ctx context.Context, orderID string) (RefundedTotal, error) {
	st, err := a.PaymentStatus(ctx, orderID)
	if err != nil {
		return RefundedTotal{}, err
	}
	return refundedTotalOf(st)
}

// refundedTotalOf states the refunded total of one paymentstatus answer.
func refundedTotalOf(st *PaymentStatus) (RefundedTotal, error) {
	out := RefundedTotal{OrderID: st.OrderID, ChargedMinor: st.ChargedMinor(), Currency: st.Currency, Status: st.Status}
	switch {
	case st.Preauth == "authorized":
		return RefundedTotal{}, fmt.Errorf("%w: order %s is reserved, not charged", ErrRefundedTotalUnclear, st.OrderID)
	case st.Status == StatusUnpaid:
		return RefundedTotal{}, fmt.Errorf("%w: %s", ErrOrderNotPaid, st.OrderID)
	case st.Status != StatusPaid && st.Status != StatusRefunded && st.Status != StatusPartiallyRefunded:
		return RefundedTotal{}, fmt.Errorf("%w: order %s has status %d", ErrRefundedTotalUnclear, st.OrderID, st.Status)
	case out.ChargedMinor <= 0 || st.Currency == "":
		return RefundedTotal{}, fmt.Errorf("%w: order %s is reported without an amount or currency", ErrRefundedTotalUnclear, st.OrderID)
	case chargeCurrencyDiffers(st.Currency, st.ChargeCurrency):
		return RefundedTotal{}, fmt.Errorf("%w: AllPay charged order %s in %s, the order is in %s",
			ErrRefundedTotalUnclear, st.OrderID, st.ChargeCurrency, st.Currency)
	}
	switch st.Status {
	case StatusRefunded:
		out.RefundedMinor = out.ChargedMinor
	case StatusPartiallyRefunded:
		// Status 4 must name a part: neither nothing nor everything.
		if st.RefundedMinor <= 0 || st.RefundedMinor >= out.ChargedMinor {
			return RefundedTotal{}, fmt.Errorf("%w: order %s is refunded in part, refunded %s of %s", ErrRefundedTotalUnclear,
				st.OrderID, MinorToMajor(st.RefundedMinor), MinorToMajor(out.ChargedMinor))
		}
		out.RefundedMinor = st.RefundedMinor
	}
	return out, nil
}

// RefundStatus implements payments.RefundLookup for the ids
// DashboardRefundID mints: the refund exists when AllPay's refunded total of
// the order has reached `to`, and its amount is `to − from`. Anything else
// AllPay cannot read back by id (it has no refund ids): arena's own refunds
// are recorded when AllPay accepts them, synchronously (refund.go).
func (a *Adapter) RefundStatus(ctx context.Context, providerRefundID string) (payments.RefundResult, error) {
	orderID, from, to, ok := ParseDashboardRefundID(providerRefundID)
	if !ok {
		if strings.Contains(providerRefundID, "/") {
			// An arena refund id: never looked up, AllPay answers refunds
			// synchronously. Not "no such refund": that would be a verdict.
			return payments.RefundResult{}, errors.New("allpay: RefundStatus: arena's own AllPay refunds cannot be read back by id")
		}
		return payments.RefundResult{}, fmt.Errorf("%w: %q is not an AllPay dashboard refund id", payments.ErrRefundNotFound, providerRefundID)
	}
	total, err := a.RefundedTotal(ctx, orderID)
	switch {
	case errors.Is(err, ErrOrderNotFound), errors.Is(err, ErrOrderNotPaid):
		return payments.RefundResult{}, fmt.Errorf("%w: %s", payments.ErrRefundNotFound, err.Error())
	case err != nil:
		return payments.RefundResult{}, fmt.Errorf("allpay: RefundStatus: %w", err)
	case total.RefundedMinor < to:
		// AllPay's books do not (or no longer) show the refund this id names.
		return payments.RefundResult{}, fmt.Errorf("%w: AllPay reports %s refunded on order %s, the id names %s",
			payments.ErrRefundNotFound, MinorToMajor(total.RefundedMinor), orderID, MinorToMajor(to))
	}
	return payments.RefundResult{
		ProviderRefundID:  providerRefundID,
		Status:            payments.RefundSucceeded,
		AmountMinor:       to - from,
		Currency:          total.Currency,
		ProviderChargeRef: orderID,
	}, nil
}
