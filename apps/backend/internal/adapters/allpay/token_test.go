// token_test.go — the token methods of spec 73 §4 (stage S3) against the
// allpaytest stub: the decline table of §6.1, signatures on api16, "unknown,
// never declined" for anything unclear, HTTP 429, test_mode on the status
// read, and no card token in any error, Raw or printed value.
package allpay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/allpay/allpaytest"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

const (
	tokLogin = "pp100"
	tokKey   = "tok-secret-key"
	// tokCard is the token the tests must never find in an error or a dump.
	tokCard = "6A0874314DCA42-79412113"
	tokRef  = "7d0d3a52-1111-4000-8000-00000000c0de"
)

func tokenStub(t *testing.T) (*allpaytest.Server, *Adapter) {
	t.Helper()
	s := allpaytest.New(t, tokLogin, tokKey, docSign)
	return s, New(Config{Login: tokLogin, APIKey: tokKey, BaseURL: s.URL})
}

func chargeReq() payments.TokenChargeRequest {
	return payments.TokenChargeRequest{
		OrderRef:    tokRef,
		Token:       payments.CardToken(tokCard),
		Amount:      18990,
		Currency:    "ILS",
		ProductName: "Monthly box",
		CallbackURL: "https://api.example/v1/payment-intents/webhook/cfg",
	}
}

func charge(t *testing.T, a *Adapter) payments.TokenChargeResult {
	t.Helper()
	res, err := a.ChargeToken(t.Context(), chargeReq())
	if err != nil {
		t.Fatalf("ChargeToken: %v", err)
	}
	return res
}

// TestToken_DeclineTable drives every row of spec 73 §6.1 through a real
// HTTP exchange with the stub.
func TestToken_DeclineTable(t *testing.T) {
	type want struct {
		outcome, action string
		invalid         bool
	}
	declined := func(action string, invalid bool) want { return want{payments.TokenChargeDeclined, action, invalid} }
	unknown := want{payments.TokenChargeUnknown, payments.TokenActionReconcile, false}
	cases := []struct {
		name string
		resp allpaytest.Response
		want want
	}{
		// Technical, "safe to retry with a new order_id".
		{"20001", allpaytest.Decline(20001, "Temporary processing error"), declined(payments.TokenActionRetryToken, false)},
		{"20002", allpaytest.Decline(20002, "Temporary connection error"), declined(payments.TokenActionRetryToken, false)},
		{"991", allpaytest.Decline(991, "Temporary connection error"), declined(payments.TokenActionRetryToken, false)},
		{"21017", allpaytest.Decline(21017, "Card verification failed"), declined(payments.TokenActionRetryToken, false)},
		// "Ask the customer for another card" (VERIFY-10 before any token retry).
		{"20004", allpaytest.Decline(20004, "Declined by the card issuer"), declined(payments.TokenActionSendLink, false)},
		{"420", allpaytest.Decline(420, "Declined, please try another payment method"), declined(payments.TokenActionSendLink, false)},
		// The card is dead.
		{"600", allpaytest.Decline(600, "Saved card is no longer valid"), declined(payments.TokenActionSendLink, true)},
		{"21004", allpaytest.Decline(21004, "Card is expired"), declined(payments.TokenActionSendLink, true)},
		{"21005", allpaytest.Decline(21005, "Incorrect card number"), declined(payments.TokenActionSendLink, true)},
		{"21008", allpaytest.Decline(21008, "Incorrect CVV or ID number"), declined(payments.TokenActionSendLink, true)},
		{"error 9", allpaytest.APIError(9, "Incorrect token"), declined(payments.TokenActionSendLink, true)},
		// Another card.
		{"21001", allpaytest.Decline(21001, "Card is blocked"), declined(payments.TokenActionSendLink, false)},
		{"21002", allpaytest.Decline(21002, "Card is reported stolen"), declined(payments.TokenActionSendLink, false)},
		{"21003", allpaytest.Decline(21003, "Card is reported counterfeit"), declined(payments.TokenActionSendLink, false)},
		{"610", allpaytest.Decline(610, "Card is restricted"), declined(payments.TokenActionSendLink, false)},
		{"20010", allpaytest.Decline(20010, "Debit cards are not accepted"), declined(payments.TokenActionSendLink, false)},
		{"20020", allpaytest.Decline(20020, "Card brand is not supported"), declined(payments.TokenActionSendLink, false)},
		{"21012", allpaytest.Decline(21012, "Card is not permitted"), declined(payments.TokenActionSendLink, false)},
		// The merchant's account.
		{"352", allpaytest.Decline(352, "Amount is out of the allowed limits"), declined(payments.TokenActionMerchantConfig, false)},
		{"720", allpaytest.Decline(720, "Service is not activated"), declined(payments.TokenActionMerchantConfig, false)},
		{"998", allpaytest.Decline(998, "Operation is not permitted"), declined(payments.TokenActionMerchantConfig, false)},
		{"130", allpaytest.Decline(130, "Merchant has reached the sales limit"), declined(payments.TokenActionMerchantConfig, false)},
		{"error 2", allpaytest.APIError(2, "Wrong param value: items"), declined(payments.TokenActionMerchantConfig, false)},
		{"error 5", allpaytest.APIError(5, "Login incorrect"), declined(payments.TokenActionMerchantConfig, false)},
		// Error 12 without a code, and an unknown code: a link, no retry.
		{"12 without code", allpaytest.DeclineNoCode("Payment declined"), declined(payments.TokenActionSendLink, false)},
		{"12 unknown code", allpaytest.Decline(31337, "Payment declined"), declined(payments.TokenActionSendLink, false)},
		// Never "declined": the outcome is not known.
		{"error 15", allpaytest.APIError(15, "Order ID has already been paid"), unknown},
		{"error 26", allpaytest.APIError(26, "Order ID already has a payment attempt"), unknown},
		{"error 28", allpaytest.APIError(28, "Order ID was cancelled"), unknown},
		{"unknown error code", allpaytest.APIError(77, "Something new"), unknown},
		{"HTTP 429", allpaytest.TooManyRequests(3), unknown},
		{"HTTP 502", allpaytest.HTTPFailure(http.StatusBadGateway, "<html>bad gateway</html>"), unknown},
		{"HTTP 500 with a JSON decline", allpaytest.Response{HTTPStatus: 500, Body: map[string]any{"error_code": json.Number("12")}}, unknown},
		{"unreadable 200", allpaytest.HTTPFailure(http.StatusOK, "not json"), unknown},
		{"200 without status", allpaytest.JSON(map[string]any{"order_id": tokRef}), unknown},
		{"status 1 for another order", allpaytest.ChargeOK("someone-else", 0), unknown},
		{"status 0 without an error", allpaytest.JSON(map[string]any{"order_id": tokRef, "status": json.Number("0")}), unknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, a := tokenStub(t)
			s.Enqueue("getpayment", c.resp)
			res := charge(t, a)
			if res.Outcome != c.want.outcome || res.Action != c.want.action || res.CardInvalid != c.want.invalid {
				t.Fatalf("result = %+v; want outcome %s action %s invalid %v", res, c.want.outcome, c.want.action, c.want.invalid)
			}
			if s.Count("getpayment") != 1 {
				t.Fatalf("getpayment called %d times; a charge is never retried by the adapter", s.Count("getpayment"))
			}
		})
	}

	t.Run("decline code and reason are kept", func(t *testing.T) {
		s, a := tokenStub(t)
		s.Enqueue("getpayment", allpaytest.Decline(20004, "Declined by the card issuer"))
		res := charge(t, a)
		if res.ErrorCode != 12 || res.DeclineCode != "20004" || res.DeclineReason != "Declined by the card issuer" {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("success", func(t *testing.T) {
		s, a := tokenStub(t)
		s.Enqueue("getpayment", allpaytest.ChargeOK(tokRef, 0))
		res := charge(t, a)
		if res.Outcome != payments.TokenChargeSucceeded || res.Action != "" || res.TestMode == nil || *res.TestMode {
			t.Fatalf("result = %+v", res)
		}
	})
}

// TestToken_UnknownOnTimeoutNeverDeclined: a lost answer is unknown, and a
// passed dispatch deadline sends nothing at all.
func TestToken_UnknownOnTimeoutNeverDeclined(t *testing.T) {
	s, a := tokenStub(t)
	a.client = &http.Client{Timeout: 150 * time.Millisecond}
	s.Enqueue("getpayment", allpaytest.Hang(5*time.Second, allpaytest.ChargeOK(tokRef, 0)))
	res := charge(t, a)
	if res.Outcome != payments.TokenChargeUnknown || res.Action != payments.TokenActionReconcile {
		t.Fatalf("timeout = %+v; want unknown/reconcile", res)
	}

	// The dispatch deadline bounds the call too.
	s2, a2 := tokenStub(t)
	s2.Enqueue("getpayment", allpaytest.Hang(5*time.Second, allpaytest.ChargeOK(tokRef, 0)))
	req := chargeReq()
	req.NotAfter = time.Now().Add(150 * time.Millisecond)
	res, err := a2.ChargeToken(t.Context(), req)
	if err != nil || res.Outcome != payments.TokenChargeUnknown {
		t.Fatalf("call cut by the deadline = %+v, %v; want unknown", res, err)
	}

	// Past the deadline: nothing is sent.
	s3, a3 := tokenStub(t)
	req.NotAfter = time.Now().Add(-time.Second)
	if _, err := a3.ChargeToken(t.Context(), req); !errors.Is(err, payments.ErrTokenChargeNotSent) {
		t.Fatalf("past deadline: err = %v; want ErrTokenChargeNotSent", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a3.ChargeToken(ctx, chargeReq()); !errors.Is(err, payments.ErrTokenChargeNotSent) {
		t.Fatalf("cancelled context: err = %v; want ErrTokenChargeNotSent", err)
	}
	if n := s3.Count(""); n != 0 {
		t.Fatalf("%d requests reached AllPay after the deadline", n)
	}
}

func TestToken_RefusesBeforeAnyCall(t *testing.T) {
	s, a := tokenStub(t)
	long := strings.Repeat("x", 65)
	for name, mutate := range map[string]func(*payments.TokenChargeRequest){
		"no reference":   func(r *payments.TokenChargeRequest) { r.OrderRef = " " },
		"long reference": func(r *payments.TokenChargeRequest) { r.OrderRef = long },
		"no token":       func(r *payments.TokenChargeRequest) { r.Token = "" },
		"zero amount":    func(r *payments.TokenChargeRequest) { r.Amount = 0 },
		"currency":       func(r *payments.TokenChargeRequest) { r.Currency = "CZK" },
		"receipt type":   func(r *payments.TokenChargeRequest) { r.ReceiptType = "x" },
	} {
		req := chargeReq()
		mutate(&req)
		if _, err := a.ChargeToken(t.Context(), req); !errors.Is(err, payments.ErrTokenChargeNotSent) {
			t.Errorf("%s: err = %v; want ErrTokenChargeNotSent", name, err)
		}
	}
	if _, err := New(Config{BaseURL: s.URL}).ChargeToken(t.Context(), chargeReq()); !errors.Is(err, payments.ErrTokenChargeNotSent) {
		t.Errorf("no credentials: err = %v", err)
	}
	if n := s.Count(""); n != 0 {
		t.Fatalf("%d requests were sent for refused charges", n)
	}
}

// TestToken_Sign: every token request is signed so that the stub's
// independent signer accepts it, goes to mode=api16, and the old methods stay
// on api15. The stub's signer reproduces the documentation's worked example.
func TestToken_Sign(t *testing.T) {
	doc := map[string]any{
		"items": []any{map[string]any{
			"name": "Test payment", "price": json.Number("1000"), "qty": json.Number("1"),
			"discount_val": json.Number("0"), "discount_type": "fixed", "vat": json.Number("1"),
		}},
		"order_id": "1589758an", "client_name": "Jason Statham", "client_email": "jason@company.io",
		"client_tehudat": "000000000", "currency_display": "ILS", "currency_payment": "ILS", "lang": "AUTO",
		"preauthorize": json.Number("0"), "allpay_token": "", "inst": "", "receipt_type": "",
		"button_title": "pay", "success_url": "https://example.com/success",
		"webhook_url": "https://example.com/hook/allpay", "backlink_url": "", "login": "pp1008795",
	}
	const docKey, docWant = "CB545B50989469F7258C8E043462B30C", "c3c5458724d88837bd60879b5130c860589e42248360b4ca42c2539ebf8a7803"
	if got := docSign(docKey, doc); got != docWant {
		t.Fatalf("independent (stub) signer = %s; the documentation says %s", got, docWant)
	}
	if got := Sign(docKey, doc); got != docWant {
		t.Fatalf("adapter signer = %s; the documentation says %s", got, docWant)
	}

	s, a := tokenStub(t)
	s.Enqueue("paymentstatus", allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{TestMode: "0"}))
	s.Enqueue("gettoken", allpaytest.Token(tokRef, tokCard, "465901******7049", "Visa", "0829", 0, 0))
	req := chargeReq()
	req.Lines = []payments.HostedCheckoutLine{{Name: "Goods", Amount: 17990, Quantity: 6}, {Name: "Delivery", Amount: 1000}}
	req.ReceiptType = "320"
	req.CustomerPhone = "+420601000000"
	req.Locale = "ru"
	_ = charge(t, a)
	if _, err := a.PaymentStatusV16(t.Context(), tokRef); err != nil {
		t.Fatalf("PaymentStatusV16: %v", err)
	}
	if _, err := a.GetToken(t.Context(), tokRef); err != nil {
		t.Fatalf("GetToken: %v", err)
	}
	if _, err := a.CaptureToken(t.Context(), payments.CaptureTokenRequest{OrderRef: "cap-1", CallbackURL: "https://h/x", ExpiresAtUnix: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatalf("CaptureToken: %v", err)
	}
	if err := a.DeleteToken(t.Context(), payments.CardToken(tokCard)); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	if out, err := a.CancelPayment(t.Context(), "link-1"); err != nil || out != payments.CancelClosed {
		t.Fatalf("CancelPayment = %q, %v", out, err)
	}
	if _, err := a.ChargeToken(t.Context(), req); err != nil {
		t.Fatalf("ChargeToken with lines: %v", err)
	}
	for _, r := range s.Requests("") {
		if !r.SignOK {
			t.Errorf("%s: the stub rejected the signature", r.Method)
		}
		if r.Mode != APIVersionToken {
			t.Errorf("%s went to mode=%s; token methods use %s", r.Method, r.Mode, APIVersionToken)
		}
	}

	last, _ := s.Last("getpayment")
	if last.Str("allpay_token") != tokCard || last.Str("order_id") != tokRef {
		t.Fatalf("charge body: token/order not sent as documented")
	}
	for _, never := range []string{"preauthorize", "force_3ds", "inst", "expire", "currency", "test_mode", "show_bit"} {
		if _, has := last.Body[never]; has {
			t.Errorf("a token charge must not send %q", never)
		}
	}
	if last.Str("receipt_type") != "320" || last.Str("currency_display") != "ILS" || last.Str("currency_payment") != "ILS" ||
		last.Str("client_tehudat") != hiddenTehudat || last.Str("lang") != "RU" {
		t.Errorf("charge body = %v", last.Body)
	}
	if items, _ := last.Body["items"].([]any); len(items) != 2 {
		t.Errorf("items = %v; want the two lines", last.Body["items"])
	}

	// A test config marks the charge as a test payment.
	s2 := allpaytest.New(t, tokLogin, tokKey, docSign)
	ta := New(Config{Login: tokLogin, APIKey: tokKey, BaseURL: s2.URL, TestMode: true})
	if _, err := ta.ChargeToken(t.Context(), chargeReq()); err != nil {
		t.Fatal(err)
	}
	if r, _ := s2.Last("getpayment"); r.Str("test_mode") != "1" {
		t.Errorf("test config: test_mode = %q; want 1", r.Str("test_mode"))
	}

	// The existing hosted page stays on api15; HideWallets hides the three
	// buttons there.
	s3 := allpaytest.New(t, tokLogin, tokKey, docSign)
	pa := New(Config{Login: tokLogin, APIKey: tokKey, BaseURL: s3.URL})
	page := payments.CreateHostedCheckoutRequest{Amount: 18990, Currency: "ILS", ClientReferenceID: "first-1", ProductName: "Box"}
	if _, err := pa.CreateCheckoutSession(t.Context(), page); err != nil {
		t.Fatal(err)
	}
	page.ClientReferenceID, page.HideWallets = "first-2", true
	if _, err := pa.CreateCheckoutSession(t.Context(), page); err != nil {
		t.Fatal(err)
	}
	reqs := s3.Requests("getpayment")
	if len(reqs) != 2 || reqs[0].Mode != APIVersion || reqs[1].Mode != APIVersion || !reqs[1].SignOK {
		t.Fatalf("hosted pages = %+v", reqs)
	}
	for _, k := range []string{"show_bit", "show_applepay", "show_googlepay"} {
		if _, has := reqs[0].Body[k]; has {
			t.Errorf("without HideWallets %s must not be sent", k)
		}
		if reqs[1].Str(k) != "0" {
			t.Errorf("HideWallets: %s = %q; want 0", k, reqs[1].Str(k))
		}
	}
}

// TestToken_NoTokenInErrorsOrRaw: the token never shows in an error, a
// result, an event's Raw, a printed value or JSON.
func TestToken_NoTokenInErrorsOrRaw(t *testing.T) {
	check := func(what, text string) {
		t.Helper()
		if strings.Contains(text, tokCard) {
			t.Errorf("%s carries the card token: %s", what, text)
		}
		if strings.Contains(text, tokKey) {
			t.Errorf("%s carries the API key: %s", what, text)
		}
	}

	// Answers that echo the token back.
	s, a := tokenStub(t)
	s.Enqueue("getpayment",
		allpaytest.APIError(9, "Incorrect token "+tokCard),
		allpaytest.HTTPFailure(500, "boom "+tokCard),
		allpaytest.APIError(77, "odd "+tokCard+" "+tokKey),
	)
	for i := 0; i < 3; i++ {
		res := charge(t, a)
		check(fmt.Sprintf("charge result %d", i), fmt.Sprintf("%v %+v %#v", res, res, res))
	}
	s.Enqueue("deletetoken", allpaytest.APIError(2, "Wrong param value: allpay_token "+tokCard), allpaytest.HTTPFailure(503, tokCard))
	for i := 0; i < 2; i++ {
		err := a.DeleteToken(t.Context(), payments.CardToken(tokCard))
		if err == nil {
			t.Fatal("DeleteToken: want an error")
		}
		check("DeleteToken error", err.Error())
	}
	s.Enqueue("gettoken", allpaytest.APIError(2, "bad "+tokCard), allpaytest.JSON(map[string]any{"order_id": "other", "allpay_token": tokCard}))
	for i := 0; i < 2; i++ {
		_, err := a.GetToken(t.Context(), tokRef)
		if err == nil {
			t.Fatal("GetToken: want an error")
		}
		check("GetToken error", err.Error())
	}
	// A transport failure names the URL, never the body.
	dead := New(Config{Login: tokLogin, APIKey: tokKey, BaseURL: "http://127.0.0.1:1"})
	res, err := dead.ChargeToken(t.Context(), chargeReq())
	if err != nil || res.Outcome != payments.TokenChargeUnknown {
		t.Fatalf("dead endpoint = %+v, %v", res, err)
	}
	check("transport failure", res.Detail)

	// The request and the card print redacted.
	req := chargeReq()
	b, _ := json.Marshal(req)
	check("request", fmt.Sprintf("%v %+v %#v %s %q %x", req, req, req, req.Token, req.Token, req.Token)+string(b))

	// A Capture Token webhook: the card goes to ev.Card, Raw loses the token.
	body := allpaytest.SignedWebhook(docSign, tokKey, allpaytest.CaptureWebhookFields("cardreq-1", tokCard, 0))
	ev, err := a.VerifyAndParse(t.Context(), payments.WebhookInput{Body: body})
	if err != nil {
		t.Fatalf("VerifyAndParse(capture): %v", err)
	}
	if ev.Kind != payments.EventCardSaved || ev.Type != EventTypeCardSaved || ev.ProviderPaymentID != "cardreq-1" || ev.Card == nil {
		t.Fatalf("capture event = %+v", ev)
	}
	if ev.Card.Token.Reveal() != tokCard || ev.Card.Mask != "465901******7049" || ev.Card.ExpMMYY != "0829" ||
		!ev.Card.TestModeKnown || ev.Card.TestMode {
		t.Fatalf("card = %+v", *ev.Card)
	}
	evJSON, _ := json.Marshal(ev)
	check("event", fmt.Sprintf("%v %+v %#v %+v", ev, ev, ev, *ev.Card)+string(ev.Raw)+string(evJSON))
	if !strings.Contains(string(ev.Raw), "cardreq-1") {
		t.Errorf("Raw lost the rest of the body: %s", ev.Raw)
	}

	// A token charge's own payment webhook is an ordinary payment webhook;
	// should it ever carry the token, Raw drops it.
	f := allpaytest.ChargeWebhookFields(tokRef, "189.9", "ILS", 0, 0)
	f["allpay_token"] = tokCard
	ev2, err := a.VerifyAndParse(t.Context(), payments.WebhookInput{Body: allpaytest.SignedWebhook(docSign, tokKey, f)})
	if err != nil {
		t.Fatalf("VerifyAndParse(declined charge): %v", err)
	}
	if ev2.Kind != payments.EventPaymentDeclined || ev2.Card != nil {
		t.Fatalf("declined charge webhook = %+v", ev2)
	}
	check("declined charge webhook Raw", string(ev2.Raw))

	// A capture that failed (status 0) or a saved card without a token is
	// not a card.
	failed := allpaytest.CaptureWebhookFields("cardreq-2", "", 0)
	failed["status"] = json.Number("0")
	ev3, err := a.VerifyAndParse(t.Context(), payments.WebhookInput{Body: allpaytest.SignedWebhook(docSign, tokKey, failed)})
	if err != nil || ev3.Kind == payments.EventCardSaved {
		t.Fatalf("failed capture = %+v, %v", ev3, err)
	}
}

// TestToken_429NotDecline: HTTP 429 is a back-off, never a refusal.
func TestToken_429NotDecline(t *testing.T) {
	s, a := tokenStub(t)
	s.Enqueue("getpayment", allpaytest.TooManyRequests(7))
	res := charge(t, a)
	if res.Outcome != payments.TokenChargeUnknown || res.Action != payments.TokenActionReconcile ||
		res.RetryAfter != 7*time.Second || res.HTTPStatus != http.StatusTooManyRequests || res.CardInvalid {
		t.Fatalf("429 charge = %+v; want unknown/reconcile after 7s", res)
	}

	s.Enqueue("paymentstatus", allpaytest.TooManyRequests(4))
	_, err := a.PaymentStatusV16(t.Context(), tokRef)
	var rl *payments.RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter != 4*time.Second || !errors.Is(err, payments.ErrProviderUnreachable) {
		t.Fatalf("429 status read = %v; want RateLimitedError(4s) wrapping ErrProviderUnreachable", err)
	}
	if errors.Is(err, payments.ErrPaymentOrderNotFound) {
		t.Fatal("429 must never read as 'order not found'")
	}

	s.Enqueue("getpayment", allpaytest.Response{HTTPStatus: http.StatusTooManyRequests})
	if res := charge(t, a); res.Outcome != payments.TokenChargeUnknown || res.RetryAfter != defaultRetryAfter {
		t.Fatalf("429 without Retry-After = %+v", res)
	}
}

// TestToken_StatusV16TestMode: the status read reports test_mode as AllPay
// states it (absent is nil, never "live"), and the other §5.3 Г answers.
func TestToken_StatusV16TestMode(t *testing.T) {
	s, a := tokenStub(t)
	s.Enqueue("paymentstatus",
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{TestMode: "0", Receipt: "https://r/1"}),
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{TestMode: "1"}),
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{}),
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{TestMode: "2"}),
	)
	for i, want := range []*bool{ptr(false), ptr(true), nil, nil} {
		st, err := a.PaymentStatusV16(t.Context(), tokRef)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if (want == nil) != (st.TestMode == nil) || (want != nil && *want != *st.TestMode) {
			t.Errorf("read %d: TestMode = %v; want %v", i, st.TestMode, want)
		}
		if st.Status != StatusPaid || st.ChargedMinor() != 18990 || st.Currency != "ILS" {
			t.Errorf("read %d = %+v", i, st)
		}
		if i == 0 && st.ReceiptURL != "https://r/1" {
			t.Errorf("receipt = %q", st.ReceiptURL)
		}
	}
	if r, _ := s.Last("paymentstatus"); r.Mode != APIVersionToken {
		t.Errorf("paymentstatus mode = %s; want %s", r.Mode, APIVersionToken)
	}

	s.Enqueue("paymentstatus",
		allpaytest.Status(tokRef, 3, "189.9", allpaytest.StatusOptions{TestMode: "0"}),
		allpaytest.Status(tokRef, 4, "189.9", allpaytest.StatusOptions{TestMode: "0", Refunded: "50"}),
		allpaytest.Status(tokRef, 0, "189.9", allpaytest.StatusOptions{TestMode: "0", DeclineCode: 20004, Reason: "Declined by the card issuer"}),
		allpaytest.Status(tokRef, 0, "189.9", allpaytest.StatusOptions{TestMode: "0", Cancelled: true}),
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{ChargeCurrency: "USD"}),
		allpaytest.APIError(6, "Order not found"),
		allpaytest.Status("other", 1, "189.9", allpaytest.StatusOptions{}),
		allpaytest.APIError(3, "Signature is incorrect"),
	)
	st, _ := a.PaymentStatusV16(t.Context(), tokRef)
	if st.Status != StatusRefunded {
		t.Errorf("status 3 = %+v", st)
	}
	st, _ = a.PaymentStatusV16(t.Context(), tokRef)
	if st.Status != StatusPartiallyRefunded || st.RefundedMinor != 5000 {
		t.Errorf("status 4 = %+v", st)
	}
	st, _ = a.PaymentStatusV16(t.Context(), tokRef)
	if st.Status != StatusUnpaid || st.DeclineCode != "20004" || st.DeclineReason == "" {
		t.Errorf("declined = %+v", st)
	}
	st, _ = a.PaymentStatusV16(t.Context(), tokRef)
	if !st.Cancelled {
		t.Errorf("cancelled = %+v", st)
	}
	st, _ = a.PaymentStatusV16(t.Context(), tokRef)
	if st.ChargeCurrency != "USD" || st.Currency != "ILS" {
		t.Errorf("charge currency = %+v", st)
	}
	st, err := a.PaymentStatusV16(t.Context(), tokRef)
	if err != nil || !st.NotFound || st.Status != 0 {
		t.Errorf("error 6 = %+v, %v; want NotFound", st, err)
	}
	if _, err := a.PaymentStatusV16(t.Context(), tokRef); err == nil {
		t.Error("an answer about another order must be an error")
	}
	if _, err := a.PaymentStatusV16(t.Context(), tokRef); err == nil || errors.Is(err, payments.ErrPaymentOrderNotFound) {
		t.Errorf("error 3 = %v; want an error that is not 'not found'", err)
	}
}

func TestToken_GetCaptureDeleteCancel(t *testing.T) {
	s, a := tokenStub(t)

	s.Enqueue("gettoken", allpaytest.Token(tokRef, tokCard, "465901******7049", "Visa", "0829", 1, 1))
	card, err := a.GetToken(t.Context(), tokRef)
	if err != nil || card.Token.Reveal() != tokCard || card.Brand != "Visa" || !card.TestMode || !card.TestModeKnown || !card.Foreign {
		t.Fatalf("GetToken = %+v, %v", card, err)
	}
	s.Enqueue("gettoken", allpaytest.APIError(13, "Token creation error"), allpaytest.APIError(6, "Order not found"))
	if _, err := a.GetToken(t.Context(), tokRef); !errors.Is(err, payments.ErrTokenNotIssued) {
		t.Errorf("error 13 = %v; want ErrTokenNotIssued", err)
	}
	if _, err := a.GetToken(t.Context(), tokRef); !errors.Is(err, payments.ErrPaymentOrderNotFound) || !errors.Is(err, ErrOrderNotFound) {
		t.Errorf("error 6 = %v; want ErrPaymentOrderNotFound", err)
	}

	exp := time.Now().Add(2 * time.Hour).Unix()
	page, err := a.CaptureToken(t.Context(), payments.CaptureTokenRequest{
		OrderRef: "cardreq-9", Title: "Save the card for your box", CallbackURL: "https://api/x", SuccessURL: "https://s/ok",
		CancelURL: "https://s/back", CustomerEmail: "b@example.com", Locale: "he", ExpiresAtUnix: exp,
	})
	if err != nil || page.SessionID != "cardreq-9" || page.URL == "" || page.ExpiresAtUnix != exp {
		t.Fatalf("CaptureToken = %+v, %v", page, err)
	}
	r, _ := s.Last("capturetoken")
	if r.Str("webhook_url") != "https://api/x" || r.Str("backlink_url") != "https://s/back" || r.Str("lang") != "HE" || r.Str("button_title") != "save" {
		t.Errorf("capturetoken body = %v", r.Body)
	}
	s.Enqueue("capturetoken", allpaytest.APIError(28, "Order ID was cancelled"))
	if _, err := a.CaptureToken(t.Context(), payments.CaptureTokenRequest{OrderRef: "cardreq-9"}); err == nil {
		t.Error("error 28 on capture must be an error")
	}

	s.Enqueue("deletetoken", allpaytest.APIError(9, "Incorrect token"), allpaytest.JSON(map[string]any{"status": json.Number("0")}))
	if err := a.DeleteToken(t.Context(), payments.CardToken(tokCard)); err != nil {
		t.Errorf("an already deleted token is deleted: %v", err)
	}
	if err := a.DeleteToken(t.Context(), payments.CardToken(tokCard)); err == nil {
		t.Error("an answer without status 1 does not confirm the deletion")
	}

	s.Enqueue("cancelpayment",
		allpaytest.Cancelled("link-1"),
		allpaytest.APIError(15, "already paid"),
		allpaytest.APIError(27, "Payment cannot be cancelled"),
		allpaytest.APIError(28, "was cancelled"),
		allpaytest.APIError(6, "Order not found"),
		allpaytest.TooManyRequests(2),
		allpaytest.JSON(map[string]any{"order_id": "link-1", "status": json.Number("0")}),
	)
	for _, want := range []payments.CancelOutcome{payments.CancelClosed, payments.CancelAlreadyPaid, payments.CancelInProgress, payments.CancelAlreadyClosed} {
		if got, err := a.CancelPayment(t.Context(), "link-1"); err != nil || got != want {
			t.Errorf("CancelPayment = %q, %v; want %q", got, err, want)
		}
	}
	if _, err := a.CancelPayment(t.Context(), "link-1"); !errors.Is(err, payments.ErrPaymentOrderNotFound) {
		t.Errorf("error 6 = %v", err)
	}
	if _, err := a.CancelPayment(t.Context(), "link-1"); !errors.Is(err, payments.ErrProviderUnreachable) {
		t.Errorf("429 = %v", err)
	}
	if _, err := a.CancelPayment(t.Context(), "link-1"); err == nil {
		t.Error("an answer without cancelled 1 does not confirm the cancellation")
	}
}

func ptr(b bool) *bool { return &b }

// A 3xx is never followed: exactly one request, and a charge answered with a
// redirect is unknown, never declined.
func TestToken_RedirectNotFollowed(t *testing.T) {
	redirect := allpaytest.Response{HTTPStatus: http.StatusTemporaryRedirect, Header: map[string]string{"Location": "/?show=getpayment&mode=api16"}}
	s, a := tokenStub(t)
	s.Enqueue("getpayment", redirect)
	res := charge(t, a)
	if res.Outcome != payments.TokenChargeUnknown || res.Action != payments.TokenActionReconcile || res.HTTPStatus != http.StatusTemporaryRedirect {
		t.Fatalf("307 charge = %+v; want unknown/reconcile", res)
	}
	if n := s.Count(""); n != 1 {
		t.Fatalf("%d requests; a redirect must not be followed", n)
	}

	s2, a2 := tokenStub(t)
	s2.Enqueue("paymentstatus", allpaytest.Response{HTTPStatus: http.StatusTemporaryRedirect, Header: map[string]string{"Location": "/?show=paymentstatus&mode=api16"}})
	if _, err := a2.PaymentStatusV16(t.Context(), tokRef); !errors.Is(err, payments.ErrProviderUnreachable) {
		t.Fatalf("307 status read = %v; want ErrProviderUnreachable", err)
	}
	if n := s2.Count(""); n != 1 {
		t.Fatalf("%d requests; a redirect must not be followed", n)
	}
}

// A paid answer without a readable amount or currency is unclear, never 0;
// a reservation is flagged and not settleable.
func TestToken_StatusV16UnclearMoneyAndReservation(t *testing.T) {
	s, a := tokenStub(t)
	base := func(extra map[string]any) allpaytest.Response {
		b := map[string]any{"order_id": tokRef, "status": json.Number("1"), "test_mode": json.Number("0")}
		for k, v := range extra {
			b[k] = v
		}
		return allpaytest.JSON(b)
	}
	s.Enqueue("paymentstatus",
		base(map[string]any{"currency_display": "ILS"}),                                                                                            // no amount
		base(map[string]any{"amount": "abc", "currency_display": "ILS"}),                                                                           // unreadable amount
		base(map[string]any{"amount": json.Number("189.9")}),                                                                                       // no currency
		base(map[string]any{"amount": json.Number("189.9"), "currency_display": "ILS", "discount": "x"}),                                           // unreadable discount
		allpaytest.JSON(map[string]any{"order_id": tokRef, "status": json.Number("4"), "amount": json.Number("189.9"), "currency_display": "ILS"}), // 4 without refunded
	)
	for i := 0; i < 5; i++ {
		st, err := a.PaymentStatusV16(t.Context(), tokRef)
		if !errors.Is(err, payments.ErrProviderUnreachable) {
			t.Errorf("unclear answer %d = %+v, %v; want an error", i, st, err)
		}
	}

	s.Enqueue("paymentstatus",
		base(map[string]any{"amount": json.Number("189.9"), "currency_display": "ILS", "preauth": "authorized"}),
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{TestMode: "0"}),
		allpaytest.Status(tokRef, 1, "189.9", allpaytest.StatusOptions{TestMode: "0", ChargeCurrency: "USD"}),
		allpaytest.JSON(map[string]any{"order_id": tokRef, "status": json.Number("0")}),
	)
	st, err := a.PaymentStatusV16(t.Context(), tokRef)
	if err != nil || !st.Reservation || st.Preauth != "authorized" || st.Settleable() {
		t.Errorf("reservation = %+v, %v; want Reservation and not settleable", st, err)
	}
	st, err = a.PaymentStatusV16(t.Context(), tokRef)
	if err != nil || !st.Settleable() || !st.AmountKnown {
		t.Errorf("plain charge = %+v, %v; want settleable", st, err)
	}
	st, err = a.PaymentStatusV16(t.Context(), tokRef)
	if err != nil || st.Settleable() {
		t.Errorf("other charge currency = %+v, %v; want not settleable", st, err)
	}
	st, err = a.PaymentStatusV16(t.Context(), tokRef)
	if err != nil || st.Status != 0 || st.AmountKnown || st.Settleable() {
		t.Errorf("unpaid without amount = %+v, %v; want status 0, amount unknown", st, err)
	}
}

// A card whose test mode does not fit the config is never saved: neither
// from the capture webhook nor from gettoken.
func TestToken_CardModeMustMatchConfig(t *testing.T) {
	s := allpaytest.New(t, tokLogin, tokKey, docSign)
	live := New(Config{Login: tokLogin, APIKey: tokKey, BaseURL: s.URL, LiveMode: true})
	test := New(Config{Login: tokLogin, APIKey: tokKey, BaseURL: s.URL, TestMode: true})

	capture := func(a *Adapter, testMode string) payments.NormalizedEvent {
		t.Helper()
		f := allpaytest.CaptureWebhookFields("cardreq-m", tokCard, 0)
		if testMode == "" {
			delete(f, "test_mode")
		} else {
			f["test_mode"] = json.Number(testMode)
		}
		ev, err := a.VerifyAndParse(t.Context(), payments.WebhookInput{Body: allpaytest.SignedWebhook(docSign, tokKey, f)})
		if err != nil {
			t.Fatalf("VerifyAndParse: %v", err)
		}
		return ev
	}
	for _, c := range []struct {
		name string
		a    *Adapter
		mode string
		ok   bool
	}{
		{"live config, live card", live, "0", true},
		{"live config, test card", live, "1", false},
		{"live config, mode not stated", live, "", false},
		{"test config, test card", test, "1", true},
		{"test config, live card", test, "0", false},
	} {
		ev := capture(c.a, c.mode)
		if saved := ev.Kind == payments.EventCardSaved && ev.Card != nil; saved != c.ok {
			t.Errorf("%s: event = %s card=%v; want saved=%v", c.name, ev.Kind, ev.Card != nil, c.ok)
		}
		if !c.ok && (ev.Type != EventTypeCardModeMismatch || strings.Contains(ev.FailureMessage, tokCard) || strings.Contains(string(ev.Raw), tokCard)) {
			t.Errorf("%s: refused event = %+v", c.name, ev)
		}
	}

	s.Enqueue("gettoken", allpaytest.Token(tokRef, tokCard, "465901******7049", "Visa", "0829", 1, 0))
	if _, err := live.GetToken(t.Context(), tokRef); !errors.Is(err, payments.ErrCardModeMismatch) {
		t.Errorf("live config, test token from gettoken: err = %v; want ErrCardModeMismatch", err)
	}
	s.Enqueue("gettoken", allpaytest.Token(tokRef, tokCard, "465901******7049", "Visa", "0829", 1, 0))
	if _, err := test.GetToken(t.Context(), tokRef); err != nil {
		t.Errorf("test config, test token: %v", err)
	}
	// capturetoken documents no test_mode: none is sent, even for a test config.
	if _, err := test.CaptureToken(t.Context(), payments.CaptureTokenRequest{OrderRef: "cardreq-t"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Last("capturetoken"); r.Str("test_mode") != "" {
		t.Errorf("capturetoken sent test_mode=%q", r.Str("test_mode"))
	}
}

// GetToken refuses an answer that does not name the order.
func TestToken_GetTokenNeedsOrderID(t *testing.T) {
	s, a := tokenStub(t)
	s.Enqueue("gettoken", allpaytest.JSON(map[string]any{"allpay_token": tokCard, "card_mask": "465901******7049"}))
	if _, err := a.GetToken(t.Context(), tokRef); err == nil || strings.Contains(err.Error(), tokCard) {
		t.Fatalf("an answer without order_id = %v; want a refusal without the token", err)
	}
}

// The token is removed from Raw by decoding: any key spelling, any depth,
// escaped key names, and every copy of its value.
func TestToken_StripCardTokenDecodes(t *testing.T) {
	body := []byte(`{"order_id":"o1","status":1,"AllPay-Token":"` + tokCard + `","card":{"inner_TOKEN":"` + tokCard + `x"},` +
		`"items":[{"name":"n","token":"` + tokCard + `y"}],"note":"` + tokCard + `"}`)
	raw := string(stripCardToken(body))
	for _, leak := range []string{tokCard, "oken"} {
		if strings.Contains(raw, leak) {
			t.Errorf("Raw still carries %q: %s", leak, raw)
		}
	}
	if !strings.Contains(raw, `"order_id":"o1"`) || !strings.Contains(raw, `"name":"n"`) {
		t.Errorf("Raw lost the rest of the body: %s", raw)
	}
	plain := []byte(`{"order_id":"o1",  "status":1}`)
	if got := stripCardToken(plain); string(got) != string(plain) {
		t.Errorf("a body without a token changed: %s", got)
	}
	if got := string(stripCardToken([]byte(`not json ` + tokCard))); got != `{}` {
		t.Errorf("undecodable body = %s; want {}", got)
	}
}

// The refusals name their cause, so the caller can block the right thing:
// a card that cannot be charged, or a configuration that cannot take the
// charge; a malformed request of the caller names neither.
func TestToken_RefusalCauses(t *testing.T) {
	s, a := tokenStub(t)
	cases := map[string]struct {
		mutate     func(*payments.TokenChargeRequest)
		card, conf bool
	}{
		"no token":     {func(r *payments.TokenChargeRequest) { r.Token = "" }, true, false},
		"currency":     {func(r *payments.TokenChargeRequest) { r.Currency = "CZK" }, false, true},
		"no reference": {func(r *payments.TokenChargeRequest) { r.OrderRef = " " }, false, false},
		"zero amount":  {func(r *payments.TokenChargeRequest) { r.Amount = 0 }, false, false},
	}
	for name, c := range cases {
		req := chargeReq()
		c.mutate(&req)
		_, err := a.ChargeToken(t.Context(), req)
		if errors.Is(err, payments.ErrTokenChargeCardUnusable) != c.card || errors.Is(err, payments.ErrTokenChargeMerchantConfig) != c.conf {
			t.Errorf("%s: err = %v; want card %v config %v", name, err, c.card, c.conf)
		}
	}
	if _, err := New(Config{BaseURL: s.URL}).ChargeToken(t.Context(), chargeReq()); !errors.Is(err, payments.ErrTokenChargeMerchantConfig) {
		t.Errorf("no credentials: err = %v", err)
	}
}
