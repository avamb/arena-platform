// token_charge.go — charging a SAVED CARD without the buyer present (spec
// 08_architecture/73_shop_subscription_execution_ru.md §4, stage S3).
//
// This is money moving while nobody is at the keyboard, so the contract is
// shaped around three rules:
//
//  1. A charge answer is never "failed" by guess. TokenChargeResult.Outcome is
//     succeeded or declined ONLY when the provider answered that, in a form the
//     module understands; everything else — a timeout, a dropped connection, a
//     5xx, HTTP 429, an unreadable body, an error code the module does not know
//     — is TokenChargeUnknown with Action reconcile, and the caller must read
//     the same order back (PaymentStatusV16) before it does anything else. A
//     second charge for the same cycle is never the answer to "unknown".
//  2. The module never retries a charge itself. Whether to try again, with a
//     NEW order reference, is the caller's decision (spec 73 §5.3, §6.1).
//  3. The card token is a secret. It travels as CardToken, whose String,
//     GoString and MarshalJSON print a placeholder, so a token can reach a log
//     line, an error, a JSON column or a %+v dump only through an explicit
//     Reveal(). Only the provider adapter and the subscription card store may
//     call Reveal (spec 73 §3.3; a static test of a later stage enforces it).
//
// The interface is OPTIONAL like every other module capability: a module
// advertises Capabilities.TokenCharge AND implements TokenCharger.
package payments

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// The card token
// ─────────────────────────────────────────────────────────────────────────────

// cardTokenPlaceholder is what every printable form of a CardToken shows.
const cardTokenPlaceholder = "[redacted]"

// CardToken is a provider's reusable card token (AllPay allpay_token). Its
// printable forms are redacted; Reveal returns the value for the one request
// that has to carry it.
type CardToken string

// String implements fmt.Stringer: never the token.
func (CardToken) String() string { return cardTokenPlaceholder }

// GoString implements fmt.GoStringer (%#v): never the token.
func (CardToken) GoString() string { return cardTokenPlaceholder }

// MarshalJSON writes the placeholder, so a struct holding a token can never
// put it into a JSON column, an outbox payload or a job payload by accident.
func (CardToken) MarshalJSON() ([]byte, error) { return []byte(`"` + cardTokenPlaceholder + `"`), nil }

// Reveal returns the token itself. Call it only to put the token into the
// provider request or into the sealed (secretbox) column.
func (t CardToken) Reveal() string { return string(t) }

// IsZero reports an empty token.
func (t CardToken) IsZero() bool { return t == "" }

// ─────────────────────────────────────────────────────────────────────────────
// Values
// ─────────────────────────────────────────────────────────────────────────────

// SavedCard is a card the provider saved for later charges.
type SavedCard struct {
	// Token is the provider's token. Never logged (see CardToken).
	Token CardToken
	// Mask is the masked number (465901******7049), Brand the card brand,
	// ExpMMYY the expiry as the provider writes it (0829); empty when unknown.
	Mask, Brand, ExpMMYY string
	// TestMode: the token is a TEST token (it can be charged only in test
	// mode). TestModeKnown is false when the provider did not say, which a
	// live configuration must treat like a test token (spec 73 §4.1).
	TestMode, TestModeKnown bool
	// Foreign: the card was issued outside the provider's home country.
	Foreign bool
}

// TokenChargeRequest asks for one charge of a saved card.
type TokenChargeRequest struct {
	// OrderRef is a NEW reference for every attempt (the attempt row id),
	// at most 64 characters. The provider refuses a reference it has already
	// seen; arena never re-sends one.
	OrderRef string
	// Token is the saved card.
	Token CardToken
	// Amount is the total in arena minor units, Currency its ISO 4217 code.
	Amount   int64
	Currency string
	// ProductName labels the single receipt line when Lines do not add up to
	// Amount (see HostedCheckoutLine / LinesMatch).
	ProductName string
	Lines       []HostedCheckoutLine
	// CallbackURL receives the provider's webhook of this charge.
	CallbackURL string
	// ReceiptType is the provider's document type (AllPay receipt_type:
	// 320, 400, 405); empty leaves the accounting service's default.
	ReceiptType string
	// Buyer details for the provider's receipt.
	CustomerEmail, CustomerName, CustomerPhone, Locale string
	// NotAfter, when set, is the attempt's dispatch deadline (spec 73 §5.3 Б):
	// at or after it the module sends NOTHING and returns
	// ErrTokenChargeNotSent, and the call itself is bounded by it.
	NotAfter time.Time
}

// Token charge outcomes.
const (
	// TokenChargeSucceeded: the provider answered "charged" for THIS order
	// reference. The caller still reads the order back (amount, currency,
	// test mode) before it settles anything.
	TokenChargeSucceeded = "succeeded"
	// TokenChargeDeclined: the provider answered with a refusal that means no
	// money moved for this reference.
	TokenChargeDeclined = "declined"
	// TokenChargeUnknown: the outcome is not known. Money may or may not have
	// moved. Reconcile by reading the same reference back; never charge again
	// on the strength of this answer.
	TokenChargeUnknown = "unknown"
)

// What the caller should do next (spec 73 §6.1).
const (
	// TokenActionRetryToken: a temporary refusal; a later attempt with a NEW
	// reference and the same card may succeed.
	TokenActionRetryToken = "retry_token"
	// TokenActionSendLink: the card will not do; ask the buyer to pay through
	// a payment link (and save a new card).
	TokenActionSendLink = "send_link"
	// TokenActionMerchantConfig: the refusal is about the merchant's account
	// or request, not the buyer's card; a human must fix it, no link is sent.
	TokenActionMerchantConfig = "merchant_config"
	// TokenActionReconcile: read the same reference back before anything else.
	TokenActionReconcile = "reconcile"
)

// TokenChargeResult is the module's reading of one charge answer.
type TokenChargeResult struct {
	// Outcome is TokenChargeSucceeded, TokenChargeDeclined or TokenChargeUnknown.
	Outcome string
	// ErrorCode is the provider's error code (0 when it answered without one),
	// HTTPStatus the HTTP status of the answer (0 when none arrived).
	ErrorCode  int
	HTTPStatus int
	// DeclineCode / DeclineReason are the processor's decline, when given.
	DeclineCode   string
	DeclineReason string
	// Action is the next step (TokenAction*); empty on success.
	Action string
	// CardInvalid: the saved card can never be charged again.
	CardInvalid bool
	// TestMode is the mode the provider reported for the payment; nil when it
	// did not say.
	TestMode *bool
	// RetryAfter is the provider's back-off on HTTP 429; zero otherwise.
	RetryAfter time.Duration
	// Detail is a short operator text (never a token, never a response body).
	Detail string
}

// CaptureTokenRequest opens a page where the buyer saves a card without being
// charged (AllPay capturetoken).
type CaptureTokenRequest struct {
	// OrderRef is a new reference for every capture page (the card-request id).
	OrderRef string
	// Title is the line shown on the page ("Save payment method").
	Title string
	// CallbackURL receives the webhook that carries the token.
	CallbackURL string
	// SuccessURL / CancelURL: where the buyer goes after saving, and the
	// "Return to site" button.
	SuccessURL, CancelURL string
	// Buyer details pre-filled on the page.
	CustomerEmail, CustomerName, CustomerPhone, Locale string
	// ExpiresAtUnix closes the page; zero leaves the provider default.
	ExpiresAtUnix int64
}

// CancelOutcome is the provider's answer to closing an unpaid payment link.
type CancelOutcome string

const (
	// CancelClosed: the link is closed now; it can no longer be paid.
	CancelClosed CancelOutcome = "closed"
	// CancelAlreadyPaid: the link was paid before it could be closed.
	CancelAlreadyPaid CancelOutcome = "already_paid"
	// CancelInProgress: the buyer is paying right now; ask again later.
	CancelInProgress CancelOutcome = "in_progress"
	// CancelAlreadyClosed: the provider reports the reference as cancelled.
	CancelAlreadyClosed CancelOutcome = "already_closed"
)

// TokenPaymentStatus is one order read back for reconciliation.
type TokenPaymentStatus struct {
	// Status is the provider's status (AllPay: 0 unpaid or still processing,
	// 1 paid, 3 refunded, 4 partially refunded). NotFound is set (and Status
	// is 0) when the provider has no such order.
	Status   int
	NotFound bool
	// Cancelled: the link was closed with CancelPayment.
	Cancelled bool
	// DeclineCode / DeclineReason describe the last failed attempt.
	DeclineCode, DeclineReason string
	// AmountMinor is the order amount before discount, DiscountMinor the
	// discount, RefundedMinor the refunded part (status 4 only); all in
	// arena minor units of Currency (the display currency).
	AmountMinor, DiscountMinor, RefundedMinor int64
	// AmountKnown: the provider stated a readable amount. A module never
	// turns a missing amount into 0; for an order that took money it
	// returns an error instead of a status.
	AmountKnown bool
	// Currency is the display currency, ChargeCurrency the currency the card
	// was charged in (empty when not named).
	Currency, ChargeCurrency string
	// TestMode is the payment's mode; nil when the provider did not say.
	TestMode *bool
	// Preauth is the provider's reservation state; Reservation is set for
	// any reservation (arena never asks for one, so it is never settled as
	// a charge).
	Preauth     string
	Reservation bool
	// ReceiptURL is the provider's receipt, when one was issued.
	ReceiptURL string
}

// ChargedMinor is what the card was charged: amount minus discount.
func (s TokenPaymentStatus) ChargedMinor() int64 { return s.AmountMinor - s.DiscountMinor }

// Settleable reports a plain, complete "charged" answer: status 1, not a
// reservation, a positive charged amount in a named currency, charged in that
// same currency. Anything else must not settle an attempt on its own (the
// test mode is the caller's separate check, spec 73 §4.1).
func (s TokenPaymentStatus) Settleable() bool {
	return s.Status == 1 && !s.NotFound && !s.Reservation && s.AmountKnown && s.ChargedMinor() > 0 &&
		s.Currency != "" && (s.ChargeCurrency == "" || s.ChargeCurrency == s.Currency)
}

// ─────────────────────────────────────────────────────────────────────────────
// Errors
// ─────────────────────────────────────────────────────────────────────────────

// ErrTokenChargeNotSent: the module refused the charge BEFORE anything left
// the process (a missing field, an unsupported currency, a passed deadline).
// No money moved; the caller may decide afresh.
var ErrTokenChargeNotSent = errors.New("payments: the token charge was not sent")

// Causes a module may wrap beside ErrTokenChargeNotSent, so the caller can
// tell why nothing was sent. Without either, the cause is arena's own (a
// passed deadline, an ended context, a malformed request) and the charge
// may be tried again.
var (
	// ErrTokenChargeCardUnusable: the saved card itself cannot be charged
	// (an empty or malformed token).
	ErrTokenChargeCardUnusable = errors.New("payments: the saved card cannot be charged")
	// ErrTokenChargeMerchantConfig: the merchant's configuration cannot take
	// this charge (missing credentials, an unsupported currency, a VAT
	// setting the module refuses).
	ErrTokenChargeMerchantConfig = errors.New("payments: the merchant configuration cannot take this charge")
)

// ErrTokenNotIssued: the provider answered that it could not issue a token
// for the order (AllPay error 13).
var ErrTokenNotIssued = errors.New("payments: the provider issued no token for this order")

// ErrCardModeMismatch: the provider reports a card token whose test mode does
// not match the configuration (a test token for a live config, a live token
// for a test config, or an unstated mode for a live config). Such a card is
// never saved.
var ErrCardModeMismatch = errors.New("payments: the card's test mode does not match the configuration")

// ErrPaymentOrderNotFound: the provider has no order with that reference.
var ErrPaymentOrderNotFound = errors.New("payments: the provider has no such order")

// RateLimitedError is an HTTP 429 from the provider. It unwraps to
// ErrProviderUnreachable: nothing is known, ask again after RetryAfter.
type RateLimitedError struct {
	RetryAfter time.Duration
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("payments: the provider is rate limiting (retry after %s)", e.RetryAfter)
}

// Unwrap lets errors.Is(err, ErrProviderUnreachable) hold.
func (e *RateLimitedError) Unwrap() error { return ErrProviderUnreachable }

// ─────────────────────────────────────────────────────────────────────────────
// Interface
// ─────────────────────────────────────────────────────────────────────────────

// TokenCharger charges a saved card without the buyer (spec 73 §4). A module
// implements it together with Capabilities.TokenCharge.
type TokenCharger interface {
	// GetToken reads the token of a PAID order (the first payment, or a link
	// payment with "save card").
	GetToken(ctx context.Context, orderRef string) (SavedCard, error)
	// ChargeToken charges the card once. The error is non-nil ONLY when
	// nothing was sent (ErrTokenChargeNotSent); every answer — and every
	// missing answer — is a TokenChargeResult.
	ChargeToken(ctx context.Context, req TokenChargeRequest) (TokenChargeResult, error)
	// CaptureToken opens a page where the buyer saves a new card.
	CaptureToken(ctx context.Context, req CaptureTokenRequest) (*CreateHostedCheckoutResponse, error)
	// DeleteToken deletes the token at the provider. A token the provider no
	// longer knows counts as deleted.
	DeleteToken(ctx context.Context, token CardToken) error
	// CancelPayment closes an unpaid payment link.
	CancelPayment(ctx context.Context, orderRef string) (CancelOutcome, error)
	// PaymentStatusV16 reads one order back, with its test mode.
	PaymentStatusV16(ctx context.Context, orderRef string) (TokenPaymentStatus, error)
}
