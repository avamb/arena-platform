package allpay

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

func pageRequest() payments.CreateHostedCheckoutRequest {
	return payments.CreateHostedCheckoutRequest{Amount: 5000, Currency: "ILS", ClientReferenceID: "o-1"}
}

// Every method goes to mode=api16.
func TestAPIVersion_EveryMethod(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	a := newTestAdapter(stub, Config{})
	ctx := t.Context()
	_, _ = a.CreateCheckoutSession(ctx, pageRequest())
	_ = a.VerifyCredentials(ctx)
	_, _ = a.PaymentStatus(ctx, "o-1")
	_, _ = a.PaymentStatusV16(ctx, "o-1")
	_, _ = a.CancelPayment(ctx, "o-1")
	stub.addOrder("o-paid", stubOrder{Status: StatusPaid, Amount: 5000})
	if _, err := a.Refund(ctx, refundReq("o-paid", 5000, 5000, "r-1")); err != nil {
		t.Fatal(err)
	}
	if len(stub.requests) < 7 {
		t.Fatalf("%d requests; want every method called", len(stub.requests))
	}
	for _, r := range stub.requests {
		if r.Mode != "api16" {
			t.Errorf("%s went to mode=%s", r.Show, r.Mode)
		}
	}
}

// A live config never hands out a page AllPay made for test cards; a test
// config and an answer without test_mode are not judged.
func TestCreateCheckoutSession_TestPageOnALiveConfig(t *testing.T) {
	const page = "https://allpay.to/~pp100/pay/?payment_id=1"
	cases := []struct {
		name     string
		cfg      Config
		testMode string
		refused  bool
	}{
		{"live config, test page", Config{LiveMode: true}, `,"test_mode":1`, true},
		{"live config, test page as text", Config{LiveMode: true}, `,"test_mode":"1"`, true},
		{"live config, live page", Config{LiveMode: true}, `,"test_mode":0`, false},
		{"live config, mode not stated", Config{LiveMode: true}, ``, false},
		{"test config", Config{TestMode: true}, `,"test_mode":1`, false},
		{"mode unknown", Config{}, `,"test_mode":1`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := newStubAllPay(t, "pp100", "KEY")
			stub.answer[methodGetPayment] = `{"payment_url":"` + page + `"` + c.testMode + `}`
			resp, err := newTestAdapter(stub, c.cfg).CreateCheckoutSession(t.Context(), pageRequest())
			if !c.refused {
				if err != nil || resp.URL != page {
					t.Fatalf("= %+v, %v; want the page", resp, err)
				}
				return
			}
			var refused *payments.HostedCheckoutRefusedError
			if resp != nil || !errors.As(err, &refused) {
				t.Fatalf("= %+v, %v; want a definitive refusal and no page", resp, err)
			}
			if strings.Contains(err.Error(), page) || !strings.Contains(err.Error(), "switch Test mode off") {
				t.Errorf("error = %v; want what to do and never the page URL", err)
			}
		})
	}
}

// A cancelled order_id is refused for good: repeating the call cannot help.
func TestCreateCheckoutSession_CancelledOrderIsADefinitiveRefusal(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	stub.answer[methodGetPayment] = `{"error_code":28,"error_msg":"Order ID o-1 was cancelled, use a new order_id"}`
	_, err := newTestAdapter(stub, Config{}).CreateCheckoutSession(t.Context(), pageRequest())
	var refused *payments.HostedCheckoutRefusedError
	var apiErr *APIError
	if !errors.As(err, &refused) || refused.Reason != "" || !errors.As(err, &apiErr) || apiErr.Code != ErrCodeOrderCancelled {
		t.Fatalf("error 28 = %v; want HostedCheckoutRefusedError wrapping the API error", err)
	}
	if n := stub.count(methodGetPayment); n != 1 {
		t.Errorf("getpayment calls = %d; want 1", n)
	}
}

func TestVerifyCredentials_TestModeOfALiveConfig(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "KEY")
	verify := func(cfg Config, answer string) error {
		stub.answer[methodCheckKeys] = answer
		return newTestAdapter(stub, cfg).VerifyCredentials(t.Context())
	}
	const test, live, silent = `{"last_paid_order_id":"-1","test_mode":1}`, `{"last_paid_order_id":"-1","test_mode":0}`, `{"last_paid_order_id":"-1"}`
	err := verify(Config{LiveMode: true}, test)
	if !errors.Is(err, payments.ErrCredentialRefused) || !strings.Contains(err.Error(), "switch Test mode off") {
		t.Errorf("live config on a test integration = %v; want a refusal that says what to switch", err)
	}
	// The admin console stores at most 500 bytes of the reason.
	if err != nil && len(err.Error()) > 500 {
		t.Errorf("the refusal is %d bytes long", len(err.Error()))
	}
	for name, err := range map[string]error{
		"live on live": verify(Config{LiveMode: true}, live), "live, not stated": verify(Config{LiveMode: true}, silent),
		"test on test": verify(Config{TestMode: true}, test), "test on live": verify(Config{TestMode: true}, live),
	} {
		if err != nil {
			t.Errorf("%s = %v; want accepted", name, err)
		}
	}
}

// A live config never issues tickets for a payment taken in test mode,
// whether the webhook or the status read-back brings it.
func TestPaidInTestModeOnALiveConfigIsReviewed(t *testing.T) {
	status := func(test string) string {
		return `{"order_id":"o-1","status":1,"amount":123.5,"currency_display":"ILS","currency_payment":"ILS"` + test + `}`
	}
	cases := []struct {
		name, mode, statusTest string
		webhookTest            any
		review                 bool
	}{
		{"status says test", "live", `,"test_mode":1`, json.Number("0"), true},
		{"only the webhook says test", "live", ``, json.Number("1"), true},
		{"the status answer wins over the webhook", "live", `,"test_mode":0`, json.Number("1"), false},
		{"live", "live", `,"test_mode":0`, json.Number("0"), false},
		{"nobody says", "live", ``, nil, false},
		{"test config", "test", `,"test_mode":1`, json.Number("1"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := newStubAllPay(t, "pp100", "secret")
			stub.answer[methodPaymentStatus] = status(c.statusTest)
			m := allpayModule(t, "secret", payments.Options{Mode: c.mode, AllPayAPIBaseURL: stub.server.URL}).(*Adapter)
			fields := paidWebhookFields("o-1")
			if c.webhookTest != nil {
				fields["test_mode"] = c.webhookTest
			}
			ev, err := m.VerifyAndParse(t.Context(), payments.WebhookInput{Body: signedWebhook(t, "secret", fields)})
			if err != nil {
				t.Fatal(err)
			}
			check := func(how string, ev payments.NormalizedEvent, review bool) {
				t.Helper()
				want, code := payments.EventPaymentSucceeded, ""
				if review {
					want, code = payments.EventPaymentManualReview, FailureTestPayment
				}
				if ev.Kind != want || ev.FailureCode != code {
					t.Errorf("%s: event = %s %q; want %s %q", how, ev.Kind, ev.FailureCode, want, code)
				}
			}
			check("webhook", ev, c.review)
			lk, err := m.LookupHostedPayment(t.Context(), "o-1")
			if err != nil || lk.State != payments.HostedPaymentSettled {
				t.Fatalf("lookup = %+v, %v", lk, err)
			}
			// The lookup has no webhook to go by.
			check("lookup", lk.Event, c.review && c.statusTest != "")
		})
	}
}

// api16 refuses a refund without an amount: arena always sends one, for a
// full refund too.
func TestRefund_AlwaysSendsTheAmount(t *testing.T) {
	for _, amount := range []int64{12000, 3050} {
		stub := newStubAllPay(t, "pp100", "KEY")
		stub.addOrder("o-1", stubOrder{Status: StatusPaid, Amount: 12000})
		if _, err := newTestAdapter(stub, Config{}).Refund(t.Context(), refundReq("o-1", amount, 12000, "r-1")); err != nil {
			t.Fatal(err)
		}
		req := stub.last(t)
		if got := fmt.Sprint(req.Body["amount"]); req.Show != methodRefund || got != MinorToMajor(amount) {
			t.Errorf("%s amount = %s; want %s", req.Show, got, MinorToMajor(amount))
		}
		if _, sent := req.Body["refund_all"]; sent {
			t.Error("refund_all was sent")
		}
	}
}

// The card's expiry date is signed, and never stored with the event.
func TestWebhook_CardExpiryIsNotInRaw(t *testing.T) {
	stub := newStubAllPay(t, "pp100", "secret")
	m := allpayModule(t, "secret", payments.Options{AllPayAPIBaseURL: stub.server.URL}).(*Adapter)
	fields := paidWebhookFields("o-1")
	fields["status"] = json.Number("0")
	fields["card_exp"] = "0829"
	fields["test_mode"] = json.Number("0")
	body := signedWebhook(t, "secret", fields)
	ev, err := m.VerifyAndParse(t.Context(), payments.WebhookInput{Body: body})
	if err != nil {
		t.Fatalf("the signature covers card_exp: %v", err)
	}
	if raw := string(ev.Raw); strings.Contains(raw, "card_exp") || strings.Contains(raw, "0829") || !strings.Contains(raw, `"o-1"`) {
		t.Errorf("raw = %s", raw)
	}
	if got := string(stripCardData([]byte(`{"a":[{"Card-Exp":"0829","b":1}]}`))); got != `{"a":[{"b":1}]}` {
		t.Errorf("nested expiry = %s", got)
	}
	plain := `{"order_id" : "x", "status":1}`
	if got := string(stripCardData([]byte(plain))); got != plain {
		t.Errorf("a body without card data changed: %s", got)
	}
}
