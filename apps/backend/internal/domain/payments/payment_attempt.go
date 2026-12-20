package payments

// PaymentAttemptOutcome is how one attempt to pay ended.
type PaymentAttemptOutcome string

const (
	// PaymentAttemptDeclined: this attempt failed; the payment stays open and
	// the buyer may try again.
	PaymentAttemptDeclined PaymentAttemptOutcome = "declined"
	// PaymentAttemptPaid: the provider confirmed the payment.
	PaymentAttemptPaid PaymentAttemptOutcome = "paid"
)

// PaymentAttempt describes one attempt to pay, for the sales funnel. It is
// informational: no payment state is ever decided from it. The provider's
// adapter validates every value; an empty or nil field is an unknown one.
// It carries no buyer data: never add a name, a contact, a card mask or an
// expiry date to it.
type PaymentAttempt struct {
	Outcome PaymentAttemptOutcome
	// DeclineCode / DeclineReason explain a declined attempt: the provider's
	// own code and its text (at most 200 characters).
	DeclineCode   string
	DeclineReason string
	// Method is how the buyer tried to pay ("card", "bit", "applepay",
	// "googlepay").
	Method    string
	CardBrand string
	// Installments is the number of installments; 0 when unknown.
	Installments int
	// ForeignCard: the provider calls the card foreign; nil when unknown.
	ForeignCard *bool
	// CardLast4 is the last four digits of the card.
	CardLast4 string
}
