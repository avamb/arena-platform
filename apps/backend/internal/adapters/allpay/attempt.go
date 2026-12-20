// attempt.go — what AllPay says about one attempt to pay: the decline reason,
// the method and the card (API reference, webhook and paymentstatus). The
// values only feed the sales funnel, so nothing here can fail: an unknown or
// oddly typed value is left empty.
package allpay

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

const (
	maxDeclineCodeDigits  = 10
	maxDeclineReasonRunes = 200
	maxCardBrandRunes     = 40
	maxInstallmentsStated = 99
)

// attemptMethods are the payment methods AllPay documents.
var attemptMethods = map[string]bool{"card": true, "bit": true, "applepay": true, "googlepay": true}

// attemptDetails is the attempt part of a webhook body or a paymentstatus
// answer, already validated. Its Outcome is not set. Only strings are taken
// as text: a nested value never ends up in a reason.
func attemptDetails(m map[string]any) payments.PaymentAttempt {
	text := func(k string) string { s, _ := m[k].(string); return s }
	scalar := func(k string) string { s, _ := scalarValue(m[k]); return s }
	at := payments.PaymentAttempt{
		DeclineCode:   cleanDeclineCode(scalar("decline_code")),
		DeclineReason: cleanText(text("decline_reason"), maxDeclineReasonRunes),
		CardBrand:     cleanCardBrand(text("card_brand")),
		CardLast4:     maskLast4(text("card_mask")),
	}
	if at.DeclineReason == "" {
		at.DeclineReason = cleanText(text("error"), maxDeclineReasonRunes)
	}
	if method := strings.ToLower(strings.TrimSpace(text("method"))); attemptMethods[method] {
		at.Method = method
	}
	if n, err := strconv.Atoi(scalar("inst")); err == nil && n >= 1 && n <= maxInstallmentsStated {
		at.Installments = n
	}
	switch scalar("foreign_card") {
	case "0":
		v := false
		at.ForeignCard = &v
	case "1":
		v := true
		at.ForeignCard = &v
	}
	return at
}

// callbackAttempt is the attempt a verified payment webhook reports: status 0
// is a declined one, status 1 a paid one. Any other status reports none.
func callbackAttempt(cb *Callback) *payments.PaymentAttempt {
	at := attemptDetails(cb.Raw)
	switch cb.Status {
	case StatusUnpaid:
		at.Outcome = payments.PaymentAttemptDeclined
	case StatusPaid:
		at.Outcome = payments.PaymentAttemptPaid
		at.DeclineCode, at.DeclineReason = "", ""
	default:
		return nil
	}
	return &at
}

// declinedAttempt is the last failed attempt of an unpaid order; nil when
// AllPay reports none (nobody has tried yet, or an attempt is in progress).
func (s *PaymentStatus) declinedAttempt() *payments.PaymentAttempt {
	if s.DeclineCode == "" && s.DeclineReason == "" {
		return nil
	}
	at := s.attempt()
	at.Outcome = payments.PaymentAttemptDeclined
	at.DeclineCode, at.DeclineReason = cleanDeclineCode(s.DeclineCode), s.DeclineReason
	return &at
}

// paidAttempt is the attempt that paid the order: AllPay's status answer,
// completed from the webhook (nil when there was none) where it is silent.
func (s *PaymentStatus) paidAttempt(webhook *payments.PaymentAttempt) *payments.PaymentAttempt {
	at := s.attempt()
	at.Outcome = payments.PaymentAttemptPaid
	if webhook == nil {
		return &at
	}
	if at.Method == "" {
		at.Method = webhook.Method
	}
	if at.CardBrand == "" {
		at.CardBrand = webhook.CardBrand
	}
	if at.Installments == 0 {
		at.Installments = webhook.Installments
	}
	if at.ForeignCard == nil {
		at.ForeignCard = webhook.ForeignCard
	}
	if at.CardLast4 == "" {
		at.CardLast4 = webhook.CardLast4
	}
	return &at
}

// attempt is the method and card of the order's last attempt.
func (s *PaymentStatus) attempt() payments.PaymentAttempt {
	return payments.PaymentAttempt{
		Method:       s.Method,
		CardBrand:    s.CardBrand,
		Installments: s.Installments,
		ForeignCard:  s.ForeignCard,
		CardLast4:    s.CardLast4,
	}
}

func cleanDeclineCode(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxDeclineCodeDigits || !digitsOnly(s) {
		return ""
	}
	return s
}

// cleanText drops control characters (PostgreSQL refuses a NUL in text) and
// bounds the length.
func cleanText(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return strings.TrimSpace(truncateRunes(strings.TrimSpace(s), maxRunes))
}

// cleanCardBrand accepts a brand name only: a value with digits in it is not
// one, and must not smuggle a card number in.
func cleanCardBrand(s string) string {
	if strings.ContainsFunc(s, unicode.IsDigit) {
		return ""
	}
	return cleanText(s, maxCardBrandRunes)
}

// maskLast4 is the last four digits of a card mask ("465901******7049"), or
// "" when the mask does not end in four digits.
func maskLast4(mask string) string {
	mask = strings.TrimSpace(mask)
	if len(mask) < 4 || !digitsOnly(mask[len(mask)-4:]) {
		return ""
	}
	return mask[len(mask)-4:]
}

func digitsOnly(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}
