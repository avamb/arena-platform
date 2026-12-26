// payment_page.go — asking a provider, by the id arena stored as
// provider_payment_id, whether money was taken on a payment page. The job
// payment.unconfirmed_check uses it to notice a paid page whose notification
// never arrived, and the buyer's cancel asks it about a page that has ended.
// Read-only.
package payments

import (
	"context"
	"errors"
)

// PaymentPageState is what a provider says about the money of one page.
type PaymentPageState string

const (
	// PaymentPagePaid: the money was taken.
	PaymentPagePaid PaymentPageState = "paid"
	// PaymentPageOpen: not paid now, but it may still be.
	PaymentPageOpen PaymentPageState = "open"
	// PaymentPageClosedUnpaid: not paid, and it never will be.
	PaymentPageClosedUnpaid PaymentPageState = "closed_unpaid"
	// PaymentPageNoPayment: this provider account knows no payment on the
	// page. Either nobody paid yet or the page belongs to another account:
	// the caller asks the organization's other configurations before it takes
	// this for PaymentPageOpen.
	PaymentPageNoPayment PaymentPageState = "no_payment"
)

// PaymentPage is one answer about a payment page.
type PaymentPage struct {
	State PaymentPageState
	// ChargeRef is the provider's id of the payment on a paid page (what
	// payment_intents.provider_charge_ref holds): refund events name it.
	ChargeRef string
	// AmountMinor and Currency are what a paid page took, when the provider
	// says so: zero and empty mean that the answer cannot be compared with the
	// payment arena recorded.
	AmountMinor int64
	Currency    string
}

// ErrNotAPaymentPage: the id is not one of this provider's payment pages, so
// there is nothing to ask about, now or later.
var ErrNotAPaymentPage = errors.New("payments: not a payment page id of this provider")

// PaymentPageReader is implemented by a module that can read the state of a
// payment page by payment_intents.provider_payment_id. AllPay does not
// implement it: payment.allpay_reconcile and checkout.payment_recover read
// its payments.
type PaymentPageReader interface {
	// ReadPaymentPage reads the page. An error other than ErrNotAPaymentPage
	// is an unknown outcome: no answer, refused keys, or an account that does
	// not have a page arena created.
	ReadPaymentPage(ctx context.Context, providerPaymentID string) (PaymentPage, error)
}
