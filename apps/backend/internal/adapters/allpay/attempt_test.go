package allpay

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func declinedWebhookFields(over map[string]any) map[string]any {
	f := paidWebhookFields(testOrderID)
	delete(f, "items")
	f["status"] = json.Number("0")
	f["error"] = "Declined"
	f["decline_code"] = json.Number("20004")
	f["decline_reason"] = "Declined by the card issuer"
	f["method"] = "card"
	f["card_mask"] = "465901******7049"
	f["card_brand"] = "Visa"
	f["inst"] = json.Number("3")
	f["foreign_card"] = json.Number("1")
	for k, v := range over {
		if v == nil {
			delete(f, k)
			continue
		}
		f[k] = v
	}
	return f
}

func TestAttempt_DeclinedWebhook(t *testing.T) {
	at := normalized(t, declinedWebhookFields(nil)).Attempt
	if at == nil {
		t.Fatal("a declined webhook reports no attempt")
	}
	if at.ForeignCard == nil || !*at.ForeignCard {
		t.Errorf("ForeignCard = %v; want true", at.ForeignCard)
	}
	got := *at
	got.ForeignCard = nil
	want := payments.PaymentAttempt{Outcome: payments.PaymentAttemptDeclined, DeclineCode: "20004",
		DeclineReason: "Declined by the card issuer", Method: "card", CardBrand: "Visa", Installments: 3, CardLast4: "7049"}
	if got != want {
		t.Errorf("attempt = %+v; want %+v", got, want)
	}
}

// Odd values are left empty; the webhook itself is still understood.
func TestAttempt_OddValuesNeverFailTheWebhook(t *testing.T) {
	cases := []struct {
		name string
		over map[string]any
		ok   func(payments.PaymentAttempt) bool
	}{
		{"unknown method", map[string]any{"method": "paypal"}, func(a payments.PaymentAttempt) bool { return a.Method == "" }},
		{"method in capitals", map[string]any{"method": " ApplePay "}, func(a payments.PaymentAttempt) bool { return a.Method == "applepay" }},
		{"method of another type", map[string]any{"method": json.Number("7")}, func(a payments.PaymentAttempt) bool { return a.Method == "" }},
		{"code in words", map[string]any{"decline_code": "nope"}, func(a payments.PaymentAttempt) bool { return a.DeclineCode == "" }},
		{"code too long", map[string]any{"decline_code": strings.Repeat("9", 40)}, func(a payments.PaymentAttempt) bool { return a.DeclineCode == "" }},
		{"code as a string", map[string]any{"decline_code": "352"}, func(a payments.PaymentAttempt) bool { return a.DeclineCode == "352" }},
		{"long reason", map[string]any{"decline_reason": strings.Repeat("я", 500)}, func(a payments.PaymentAttempt) bool { return a.DeclineReason == strings.Repeat("я", 200) }},
		{"NUL in the reason", map[string]any{"decline_reason": "a\x00b"}, func(a payments.PaymentAttempt) bool { return a.DeclineReason == "a b" }},
		{"no decline_reason", map[string]any{"decline_reason": nil}, func(a payments.PaymentAttempt) bool { return a.DeclineReason == "Declined" }},
		{"reason is an object", map[string]any{"decline_reason": map[string]any{"client_email": "x@example.com"}, "error": nil}, func(a payments.PaymentAttempt) bool { return a.DeclineReason == "" }},
		{"brand with a number", map[string]any{"card_brand": "Visa 4659010000007049"}, func(a payments.PaymentAttempt) bool { return a.CardBrand == "" }},
		{"mask without digits", map[string]any{"card_mask": "****"}, func(a payments.PaymentAttempt) bool { return a.CardLast4 == "" }},
		{"installments out of range", map[string]any{"inst": json.Number("100000")}, func(a payments.PaymentAttempt) bool { return a.Installments == 0 }},
		{"foreign_card unknown", map[string]any{"foreign_card": "maybe"}, func(a payments.PaymentAttempt) bool { return a.ForeignCard == nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := normalized(t, declinedWebhookFields(tc.over))
			if ev.Kind != payments.EventPaymentDeclined || ev.Attempt == nil {
				t.Fatalf("event = %+v; want a declined attempt", ev)
			}
			if !tc.ok(*ev.Attempt) {
				t.Errorf("attempt = %+v", *ev.Attempt)
			}
		})
	}
}

func TestAttempt_NoneForOtherWebhooks(t *testing.T) {
	for name, over := range map[string]map[string]any{
		"chargeback":     {"type": "chargeback", "status": json.Number("3")},
		"revert":         {"type": "chargeback_revert", "status": json.Number("1")},
		"saved card":     {"status": json.Number("1"), "subscription_create": json.Number("0"), "allpay_token": "T-1", "amount": json.Number("0")},
		"J5 reservation": {"status": json.Number("1"), "preauth": "authorized"},
	} {
		if ev := normalized(t, declinedWebhookFields(over)); ev.Attempt != nil {
			t.Errorf("%s: attempt = %+v; want none", name, *ev.Attempt)
		}
	}
}

// A paid attempt takes AllPay's status answer first and the webhook where the
// answer is silent.
func TestAttempt_PaidPrefersTheStatusAnswer(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "secret")
	m := allpayModule(t, "secret", payments.Options{AllPayAPIBaseURL: stub.server.URL})
	body := signedWebhook(t, "secret", declinedWebhookFields(map[string]any{"status": json.Number("1")}))
	parse := func() payments.NormalizedEvent {
		ev, err := m.(payments.WebhookParser).VerifyAndParse(t.Context(), payments.WebhookInput{Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	stub.answer[methodPaymentStatus] = `{"order_id":"` + testOrderID + `","status":1,"amount":123.5,"currency_display":"ILS","method":"bit","inst":1,"foreign_card":0}`
	at := parse().Attempt
	if at == nil || at.Outcome != payments.PaymentAttemptPaid || at.DeclineCode != "" || at.DeclineReason != "" {
		t.Fatalf("attempt = %+v; want paid, without a decline", at)
	}
	if at.Method != "bit" || at.Installments != 1 || at.ForeignCard == nil || *at.ForeignCard {
		t.Errorf("attempt = %+v; want method, installments and foreign_card of the status answer", at)
	}
	if at.CardBrand != "Visa" || at.CardLast4 != "7049" {
		t.Errorf("attempt = %+v; want brand and last four of the webhook", at)
	}

	stub.answer[methodPaymentStatus] = `{"error_code":6,"error_msg":"Order not found"}`
	if at := parse().Attempt; at != nil {
		t.Errorf("AllPay holds no such order, but a paid attempt is reported: %+v", at)
	}
}

func TestAttempt_LookupReturnsTheLastDecline(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	a := newTestAdapter(stub, Config{})
	lookup := func(answer string) payments.HostedPaymentLookupResult {
		stub.answer[methodPaymentStatus] = answer
		res, err := a.LookupHostedPayment(t.Context(), "o-1")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := lookup(`{"order_id":"o-1","status":0,"amount":10,"currency_display":"ILS","method":"card","error":"Card is expired","decline_code":21004,"decline_reason":"Card is expired","card_mask":"465901******7049"}`)
	if at := res.Attempt; res.State != payments.HostedPaymentUnpaid || at == nil || at.Outcome != payments.PaymentAttemptDeclined ||
		at.DeclineCode != "21004" || at.DeclineReason != "Card is expired" || at.Method != "card" || at.CardLast4 != "7049" {
		t.Errorf("lookup = %v %+v; want unpaid with the last decline", res.State, at)
	}
	// No code available: the reason alone is still a recorded decline.
	if at := lookup(`{"order_id":"o-1","status":0,"amount":10,"currency_display":"ILS","error":"Payment declined"}`).Attempt; at == nil || at.DeclineReason != "Payment declined" {
		t.Errorf("attempt = %+v; want the reason without a code", at)
	}
	if at := lookup(`{"order_id":"o-1","status":0,"amount":10,"currency_display":"ILS","method":"card"}`).Attempt; at != nil {
		t.Errorf("nobody tried to pay, but an attempt is reported: %+v", at)
	}
	if at := lookup(`{"order_id":"o-1","status":1,"amount":10,"currency_display":"ILS","method":"googlepay"}`).Event.Attempt; at == nil ||
		at.Outcome != payments.PaymentAttemptPaid || at.Method != "googlepay" {
		t.Errorf("paid order read back: attempt = %+v", at)
	}
}
