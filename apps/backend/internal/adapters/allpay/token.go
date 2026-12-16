// token.go — AllPay card tokens for the shop subscription (spec
// 08_architecture/73_shop_subscription_execution_ru.md §4, stage S3):
// gettoken, a charge by allpay_token (getpayment), capturetoken, deletetoken,
// cancelpayment and paymentstatus, all on mode=api16. Every other method of
// the adapter stays on api15 (APIVersion); moving the whole adapter is a
// separate decision (spec 73 О-10).
//
// The API reference read is https://allpay.to/docs/api-reference.htm, v16.
// Gate G0 (the live sandbox, spec 73 §4.5) has NOT run yet: everything here is
// built from the documentation and proven against a stub (allpaytest). Each
// assumption the live run must confirm is marked "VERIFY-n" with the number
// of spec 73 §4.1, or "VERIFY-S3-n" for an assumption the spec does not list.
//
// Safety rules of this file:
//
//   - A charge is never retried here, and an answer that is not a clear
//     "charged" or a clear refusal is TokenChargeUnknown with action
//     reconcile — never "declined". A timeout, a reset, any HTTP status other
//     than 2xx (429 included), an unreadable body and an error code this file
//     does not know all land there.
//   - No token reaches an error, a log line or an event's Raw. Errors are
//     built from our own words and AllPay's error_msg with every secret this
//     call carried scrubbed out; a response body is never quoted.
//   - Nothing here is wired into a running path: no route, no worker job
//     calls it yet (S2/S4 will).
package allpay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// APIVersionToken is the `mode` of every token method and of the status read
// of a subscription attempt (spec 73 §4.3).
//
// VERIFY-8: a token from gettoken (api16) of a payment created on api15 can
// be charged, and paymentstatus on api16 reads orders created on api15.
const APIVersionToken = "api16"

// Token methods (the `show` query value).
const (
	methodGetToken      = "gettoken"
	methodCaptureToken  = "capturetoken"
	methodDeleteToken   = "deletetoken"
	methodCancelPayment = "cancelpayment"
)

// More AllPay error codes (API reference, "Errors").
const (
	ErrCodeIncorrectToken   = 9
	ErrCodeProcessorDecline = 12
	ErrCodeTokenCreation    = 13
	ErrCodeCannotCancel     = 27
	ErrCodeOrderCancelled   = 28
)

// tokenField is the request/response/webhook field that holds the token.
const tokenField = "allpay_token"

// maxOrderRefLen is AllPay's order_id limit ("Maximum 64 characters; a longer
// value is rejected with error 2").
const maxOrderRefLen = 64

// defaultRetryAfter is used for an HTTP 429 without a readable Retry-After.
const defaultRetryAfter = 10 * time.Second

// ─────────────────────────────────────────────────────────────────────────────
// The decline table (spec 73 §6.1)
// ─────────────────────────────────────────────────────────────────────────────

// declineActions maps an AllPay decline_code (API reference, "Decline codes")
// to the next step and whether the saved card is dead.
var declineActions = map[string]struct {
	action  string
	invalid bool
}{
	// "Temporary processing / connection error, no charge was made. Safe to
	// retry with a new order_id"; 21017 "Card verification failed, please try
	// again".
	"20001": {payments.TokenActionRetryToken, false},
	"20002": {payments.TokenActionRetryToken, false},
	"991":   {payments.TokenActionRetryToken, false},
	"21017": {payments.TokenActionRetryToken, false},
	// "Ask the customer for another card". VERIFY-10: whether a later retry
	// by token is allowed; until then a link at once.
	"20004": {payments.TokenActionSendLink, false},
	"420":   {payments.TokenActionSendLink, false},
	// The saved card is dead: expired, re-issued, or entered wrongly.
	"600":   {payments.TokenActionSendLink, true},
	"21004": {payments.TokenActionSendLink, true},
	"21005": {payments.TokenActionSendLink, true},
	"21008": {payments.TokenActionSendLink, true},
	// Another card.
	"21001": {payments.TokenActionSendLink, false},
	"21002": {payments.TokenActionSendLink, false},
	"21003": {payments.TokenActionSendLink, false},
	"610":   {payments.TokenActionSendLink, false},
	"20010": {payments.TokenActionSendLink, false},
	"20020": {payments.TokenActionSendLink, false},
	"21012": {payments.TokenActionSendLink, false},
	// The merchant's account or limits, not the buyer's card.
	"352": {payments.TokenActionMerchantConfig, false},
	"720": {payments.TokenActionMerchantConfig, false},
	"998": {payments.TokenActionMerchantConfig, false},
	"130": {payments.TokenActionMerchantConfig, false},
}

// DeclineAction is the next step after AllPay error 12 with decline code
// code. A missing or unknown code is a link without an automatic retry (spec
// 73 §6.1, "ошибка 12 без кода, неизвестный код").
func DeclineAction(code string) (action string, cardInvalid bool) {
	if d, ok := declineActions[strings.TrimSpace(code)]; ok {
		return d.action, d.invalid
	}
	return payments.TokenActionSendLink, false
}

// ─────────────────────────────────────────────────────────────────────────────
// HTTP on api16
// ─────────────────────────────────────────────────────────────────────────────

// v16Answer is one HTTP exchange as received. Nothing in it quotes the body.
type v16Answer struct {
	// httpStatus is the HTTP status; retryAfter the 429 back-off.
	httpStatus int
	retryAfter time.Duration
	// body is the decoded JSON object of a 2xx answer; nil when it was not
	// one or could not be read.
	body map[string]any
	// apiErr is AllPay's error_code/error_msg in a 2xx body.
	apiErr *APIError
}

func (a *Adapter) endpointV16(method string) string {
	return a.cfg.BaseURL + "/?show=" + method + "&mode=" + APIVersionToken
}

// callV16 signs params, posts them and reads the answer. The error is
// non-nil only when no HTTP answer arrived (transport, timeout, a body that
// could not be read off the wire): the request may or may not have reached
// AllPay. secrets are scrubbed from every text this returns.
func (a *Adapter) callV16(ctx context.Context, method string, params map[string]any, secrets ...string) (v16Answer, error) {
	params["login"] = a.cfg.Login
	params[signField] = Sign(a.cfg.APIKey, params)
	payload, err := json.Marshal(params)
	if err != nil {
		// Not sent: nothing about the payload is quoted (it holds the token).
		return v16Answer{}, errNotSent{reason: "the request could not be encoded"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpointV16(method), bytes.NewReader(payload))
	if err != nil {
		return v16Answer{}, errNotSent{reason: "the request could not be built"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// Redirects are never followed: a 3xx is an answer we do not understand
	// (unknown for a charge), and following it would send a second request
	// — for a charge, possibly a second charge — somewhere else.
	client := *a.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return v16Answer{}, fmt.Errorf("allpay: %s: no answer: %s", method, scrub(err.Error(), secrets, a.cfg.APIKey))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return v16Answer{}, fmt.Errorf("allpay: %s: the answer could not be read: %s", method, scrub(err.Error(), secrets, a.cfg.APIKey))
	}
	ans := v16Answer{httpStatus: resp.StatusCode}
	if resp.StatusCode == http.StatusTooManyRequests {
		ans.retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), a.now())
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ans, nil
	}
	out, err := decodeObject(raw)
	if err != nil {
		return ans, nil
	}
	ans.body = out
	if code, has := out["error_code"]; has {
		n, convErr := strconv.Atoi(fmt.Sprint(code))
		if convErr != nil {
			n = -1
		}
		msg, _ := scalarValue(out["error_msg"])
		ans.apiErr = &APIError{Code: n, Message: truncate(scrub(msg, secrets, a.cfg.APIKey), 200)}
	}
	return ans, nil
}

// errNotSent marks a request that never left the process.
type errNotSent struct{ reason string }

func (e errNotSent) Error() string { return "allpay: " + e.reason }

// scrub removes every secret (the token, the API key) from s.
func scrub(s string, secrets []string, apiKey string) string {
	for _, sec := range append(append([]string{}, secrets...), apiKey) {
		if strings.TrimSpace(sec) != "" {
			s = strings.ReplaceAll(s, sec, "[redacted]")
		}
	}
	return s
}

// parseRetryAfter reads a Retry-After header: seconds or an HTTP date.
func parseRetryAfter(h string, now time.Time) time.Duration {
	h = strings.TrimSpace(h)
	if h == "" {
		return defaultRetryAfter
	}
	if n, err := strconv.Atoi(h); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
		return 0
	}
	return defaultRetryAfter
}

// answerError turns a non-charge answer that is not a success into an error.
// notFound is returned for AllPay error 6.
func answerError(method string, ans v16Answer, err error) error {
	switch {
	case err != nil:
		return fmt.Errorf("%w: %s", payments.ErrProviderUnreachable, err.Error())
	case ans.httpStatus == http.StatusTooManyRequests:
		return &payments.RateLimitedError{RetryAfter: ans.retryAfter}
	case ans.httpStatus < 200 || ans.httpStatus > 299:
		return fmt.Errorf("%w: allpay: %s: HTTP %d", payments.ErrProviderUnreachable, method, ans.httpStatus)
	case ans.body == nil:
		return fmt.Errorf("%w: allpay: %s: unreadable answer", payments.ErrProviderUnreachable, method)
	case ans.apiErr != nil && ans.apiErr.Code == ErrCodeOrderNotFound:
		return fmt.Errorf("%w: %w: allpay: %s", payments.ErrPaymentOrderNotFound, ErrOrderNotFound, method)
	case ans.apiErr != nil:
		return fmt.Errorf("allpay: %s: %w", method, ans.apiErr)
	}
	return nil
}

func (a *Adapter) requireCredentials(method string) error {
	if a.cfg.Login == "" || a.cfg.APIKey == "" {
		return fmt.Errorf("allpay: %s: the config has no API login or API key", method)
	}
	return nil
}

func checkOrderRef(method, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("allpay: %s: order reference is required", method)
	}
	if len(ref) > maxOrderRefLen {
		return "", fmt.Errorf("allpay: %s: order reference is longer than %d characters", method, maxOrderRefLen)
	}
	return ref, nil
}

// testModeOf reads AllPay's test_mode (0/1, number or string). nil when the
// field is absent or not 0/1.
func testModeOf(m map[string]any) *bool {
	s, ok := scalarValue(m["test_mode"])
	if !ok {
		return nil
	}
	var v bool
	switch strings.TrimSpace(s) {
	case "1":
		v = true
	case "0":
		v = false
	default:
		return nil
	}
	return &v
}

func strOf(m map[string]any, k string) string { s, _ := scalarValue(m[k]); return s }

// ─────────────────────────────────────────────────────────────────────────────
// ChargeToken
// ─────────────────────────────────────────────────────────────────────────────

// ChargeToken charges a saved card once (getpayment with allpay_token,
// api16). "The payment is processed immediately and the result is returned
// synchronously ... On success: {"order_id","status":1}. On failure:
// {"error_code","error_msg"}" (API reference, Create Payment).
//
// The error is non-nil only when NOTHING was sent (it wraps
// payments.ErrTokenChargeNotSent). Every other case is a result:
//
//   - HTTP 2xx, no error_code, status 1, the same order_id: succeeded. The
//     caller still reads the order back (PaymentStatusV16) for the amount,
//     currency and test_mode before it settles (spec 73 §5.3 В).
//   - error 12: declined, action by decline code (DeclineAction).
//   - error 9: declined, the card is dead, link.
//   - errors 2, 3, 5 (and 20, 21): declined, merchant_config.
//   - errors 15, 26, any other code, HTTP 429, any non-2xx status, an
//     unreadable body, a 2xx body that does not say "status 1 for this
//     order", a transport failure or a timeout: UNKNOWN, reconcile.
//
// VERIFY-4: the api16 answer has exactly this shape (including decline_code /
// decline_reason beside error 12) and whether a webhook follows a declined
// token charge.
func (a *Adapter) ChargeToken(ctx context.Context, req payments.TokenChargeRequest) (payments.TokenChargeResult, error) {
	params, err := a.tokenChargeParams(req)
	if err != nil {
		return payments.TokenChargeResult{}, fmt.Errorf("%w: %w", payments.ErrTokenChargeNotSent, err)
	}
	if !req.NotAfter.IsZero() {
		if !a.now().Before(req.NotAfter) {
			return payments.TokenChargeResult{}, fmt.Errorf("%w: allpay: the dispatch deadline has passed", payments.ErrTokenChargeNotSent)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.NotAfter)
		defer cancel()
	}
	if ctx.Err() != nil {
		return payments.TokenChargeResult{}, fmt.Errorf("%w: allpay: the context ended before the call", payments.ErrTokenChargeNotSent)
	}

	ans, err := a.callV16(ctx, methodGetPayment, params, req.Token.Reveal())
	var notSent errNotSent
	if errors.As(err, &notSent) {
		return payments.TokenChargeResult{}, fmt.Errorf("%w: %s", payments.ErrTokenChargeNotSent, notSent.Error())
	}
	return classifyCharge(strings.TrimSpace(req.OrderRef), ans, err), nil
}

// tokenChargeParams validates the request and builds the getpayment body.
// Never sent: preauthorize (a reservation is not a charge), force_3ds (error 2
// with a token), inst (one payment), expire (no page).
func (a *Adapter) tokenChargeParams(req payments.TokenChargeRequest) (map[string]any, error) {
	if err := a.requireCredentials("ChargeToken"); err != nil {
		return nil, fmt.Errorf("%w: %w", payments.ErrTokenChargeMerchantConfig, err)
	}
	ref, err := checkOrderRef("ChargeToken", req.OrderRef)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Token.Reveal()) == "" {
		return nil, fmt.Errorf("%w: allpay: ChargeToken: the card token is empty", payments.ErrTokenChargeCardUnusable)
	}
	if req.Amount <= 0 {
		return nil, fmt.Errorf("allpay: ChargeToken: amount %d is not positive", req.Amount)
	}
	currency := strings.ToUpper(strings.TrimSpace(req.Currency))
	if !billingCurrencies[currency] {
		return nil, fmt.Errorf("%w: %w (asked for %q)", payments.ErrTokenChargeMerchantConfig, ErrUnsupportedCurrency, currency)
	}
	vat, err := a.vatCode()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", payments.ErrTokenChargeMerchantConfig, err)
	}
	name := strings.TrimSpace(req.ProductName)
	if name == "" {
		name = "Subscription"
	}
	params := map[string]any{
		"order_id": ref,
		"items":    checkoutItems(name, req.Amount, req.Lines, vat),
		// Same rule as CreateCheckoutSession: display = charge currency, no
		// conversion; a non-empty `currency` answers error 2 on api16.
		"currency_display": currency,
		"currency_payment": currency,
		tokenField:         req.Token.Reveal(),
	}
	if rt := strings.TrimSpace(req.ReceiptType); rt != "" {
		if _, err := strconv.Atoi(rt); err != nil {
			return nil, fmt.Errorf("allpay: ChargeToken: receipt type %q is not a number", rt)
		}
		params["receipt_type"] = json.Number(rt)
	}
	if req.CallbackURL != "" {
		params["webhook_url"] = req.CallbackURL
	}
	if req.CustomerEmail != "" {
		params["client_email"] = req.CustomerEmail
	}
	if n := strings.TrimSpace(req.CustomerName); n != "" {
		params["client_name"] = truncateRunes(n, maxItemNameRunes)
	}
	if phone := strings.TrimSpace(req.CustomerPhone); phone != "" {
		params["client_phone"] = phone
		if ForeignPhone(phone) {
			params["client_tehudat"] = hiddenTehudat
		}
	}
	if lang := pageLang(req.Locale); lang != "" {
		params["lang"] = lang
	}
	if a.cfg.TestMode {
		// api16: test_mode can only turn test on; 0 is "the integration's
		// setting", so a live config sends nothing and the status read-back
		// proves the mode (spec 73 §4.1 "Тестовый режим").
		params["test_mode"] = json.Number("1")
	}
	return params, nil
}

// classifyCharge reads one charge answer. It never returns "declined" for an
// answer it does not fully understand.
func classifyCharge(ref string, ans v16Answer, callErr error) payments.TokenChargeResult {
	unknown := func(detail string) payments.TokenChargeResult {
		r := payments.TokenChargeResult{
			Outcome:    payments.TokenChargeUnknown,
			Action:     payments.TokenActionReconcile,
			HTTPStatus: ans.httpStatus,
			RetryAfter: ans.retryAfter,
			Detail:     detail,
		}
		if ans.apiErr != nil {
			r.ErrorCode = ans.apiErr.Code
		}
		return r
	}
	switch {
	case callErr != nil:
		return unknown(callErr.Error())
	case ans.httpStatus == http.StatusTooManyRequests:
		// API reference, "Errors": 429 is the only error with an HTTP status
		// of its own. Not a refusal of the card (spec 73 §6.1).
		return unknown("AllPay rate limit (HTTP 429)")
	case ans.httpStatus < 200 || ans.httpStatus > 299:
		return unknown(fmt.Sprintf("AllPay answered HTTP %d", ans.httpStatus))
	case ans.body == nil:
		return unknown("AllPay's answer is not a JSON object")
	}

	if e := ans.apiErr; e != nil {
		declined := func(action string, invalid bool) payments.TokenChargeResult {
			return payments.TokenChargeResult{
				Outcome:       payments.TokenChargeDeclined,
				ErrorCode:     e.Code,
				HTTPStatus:    ans.httpStatus,
				DeclineCode:   strOf(ans.body, "decline_code"),
				DeclineReason: strOf(ans.body, "decline_reason"),
				Action:        action,
				CardInvalid:   invalid,
				TestMode:      testModeOf(ans.body),
				Detail:        e.Error(),
			}
		}
		switch e.Code {
		case ErrCodeProcessorDecline:
			r := declined(DeclineAction(strOf(ans.body, "decline_code")))
			if r.DeclineReason == "" {
				r.DeclineReason = e.Message
			}
			return r
		case ErrCodeIncorrectToken:
			// "The allpay_token does not exist, is invalid or was deleted".
			return declined(payments.TokenActionSendLink, true)
		case ErrCodeInvalidParam, ErrCodeBadSignature, ErrCodeUnknownLogin,
			// VERIFY-S3-1: 20 (unknown method) and 21 (below 5 ILS) are not in
			// spec 73 §6.1; both are refusals of the request itself, so they
			// are treated like 2/3/5 rather than reconciled forever.
			ErrCodeUnknownMethod, ErrCodeBelowMinimum:
			return declined(payments.TokenActionMerchantConfig, false)
		}
		// 15 (already paid), 26 (this order_id already had an attempt), 28,
		// and every code not listed above: the outcome is not known.
		return unknown(e.Error())
	}

	status, _ := scalarValue(ans.body["status"])
	got := strOf(ans.body, "order_id")
	if strings.TrimSpace(status) != "1" || got != ref {
		return unknown(fmt.Sprintf("AllPay's answer does not confirm a charge of this order (status %q)", status))
	}
	return payments.TokenChargeResult{
		Outcome:    payments.TokenChargeSucceeded,
		HTTPStatus: ans.httpStatus,
		TestMode:   testModeOf(ans.body),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// PaymentStatusV16
// ─────────────────────────────────────────────────────────────────────────────

// PaymentStatusV16 reads one order back on api16 (the answer carries
// test_mode). AllPay error 6 is NotFound with a nil error; everything else
// that is not an answer is an error (ErrProviderUnreachable or
// *payments.RateLimitedError) and the caller asks again later.
//
// API reference, Check Payment Status: "Error 6 — the request never reached
// Allpay, nothing was charged or reserved. status: 0 without error — still
// processing ... status: 0 with decline_code — declined. Keep checking for
// 10–15 minutes: a late answer from the card processor can still turn a
// timed-out request into a charge."
//
// VERIFY-5: whether error 6 is final, after how long, and whether status 1
// can follow it. This method only reports; spec 73 §5.3 Г decides.
func (a *Adapter) PaymentStatusV16(ctx context.Context, orderRef string) (payments.TokenPaymentStatus, error) {
	if err := a.requireCredentials("PaymentStatusV16"); err != nil {
		return payments.TokenPaymentStatus{}, err
	}
	ref, err := checkOrderRef("PaymentStatusV16", orderRef)
	if err != nil {
		return payments.TokenPaymentStatus{}, err
	}
	ans, callErr := a.callV16(ctx, methodPaymentStatus, map[string]any{"order_id": ref})
	if err := answerError(methodPaymentStatus, ans, callErr); err != nil {
		if errors.Is(err, payments.ErrPaymentOrderNotFound) {
			return payments.TokenPaymentStatus{NotFound: true}, nil
		}
		return payments.TokenPaymentStatus{}, err
	}
	m := ans.body
	status, convErr := strconv.Atoi(strings.TrimSpace(strOf(m, "status")))
	if convErr != nil {
		return payments.TokenPaymentStatus{}, fmt.Errorf("%w: allpay: paymentstatus: unreadable status", payments.ErrProviderUnreachable)
	}
	if got := strOf(m, "order_id"); got != ref {
		return payments.TokenPaymentStatus{}, fmt.Errorf("%w: allpay: paymentstatus: the answer names another order", payments.ErrProviderUnreachable)
	}
	st := payments.TokenPaymentStatus{
		Status:        status,
		Cancelled:     strOf(m, "cancelled") == "1",
		DeclineCode:   strOf(m, "decline_code"),
		DeclineReason: strOf(m, "decline_reason"),
		TestMode:      testModeOf(m),
		Preauth:       strOf(m, "preauth"),
		ReceiptURL:    strOf(m, "receipt"),
	}
	// A J5 reservation (any preauth value) is never a plain charge: arena
	// never asks for one, so it is flagged and Settleable() refuses it.
	st.Reservation = st.Preauth != ""
	if st.DeclineReason == "" && status != StatusPaid {
		st.DeclineReason = strOf(m, "error")
	}
	st.Currency, st.ChargeCurrency = displayAndChargeCurrency(func(k string) string { return strOf(m, k) })

	// Money fields: a missing or unreadable value is never read as 0. For an
	// order that took money (1, 3, 4) the amount and the currency must be
	// stated, and status 4 must state what was refunded; otherwise the
	// answer is unclear and the caller asks again later.
	tookMoney := status == StatusPaid || status == StatusRefunded || status == StatusPartiallyRefunded
	amount, amountOK := MajorToMinor(strOf(m, "amount"))
	unclear := func(what string) (payments.TokenPaymentStatus, error) {
		return payments.TokenPaymentStatus{}, fmt.Errorf("%w: allpay: paymentstatus: status %d with %s", payments.ErrProviderUnreachable, status, what)
	}
	if tookMoney && (!amountOK || amount <= 0) {
		return unclear("no readable amount")
	}
	if tookMoney && st.Currency == "" {
		return unclear("no currency")
	}
	st.AmountMinor = amount
	if raw := strOf(m, "discount"); raw != "" {
		d, ok := MajorToMinor(raw)
		if !ok || d < 0 {
			return unclear("an unreadable discount")
		}
		st.DiscountMinor = d
	}
	if raw := strOf(m, "refunded"); raw != "" || status == StatusPartiallyRefunded {
		r, ok := MajorToMinor(raw)
		if !ok || r < 0 {
			return unclear("an unreadable refunded amount")
		}
		st.RefundedMinor = r
	}
	st.AmountKnown = amountOK
	return st, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// GetToken
// ─────────────────────────────────────────────────────────────────────────────

// GetToken reads the token of a paid order (gettoken, api16). Error 13 is
// payments.ErrTokenNotIssued, error 6 payments.ErrPaymentOrderNotFound.
//
// VERIFY-2: whether the token module must be switched on in the AllPay
// dashboard for gettoken to answer.
func (a *Adapter) GetToken(ctx context.Context, orderRef string) (payments.SavedCard, error) {
	if err := a.requireCredentials("GetToken"); err != nil {
		return payments.SavedCard{}, err
	}
	ref, err := checkOrderRef("GetToken", orderRef)
	if err != nil {
		return payments.SavedCard{}, err
	}
	ans, callErr := a.callV16(ctx, methodGetToken, map[string]any{"order_id": ref})
	if ans.apiErr != nil {
		// The token is not known before this answer, so it cannot be
		// scrubbed out of AllPay's text: a gettoken error keeps its code only.
		ans.apiErr.Message = ""
	}
	if ans.apiErr != nil && ans.apiErr.Code == ErrCodeTokenCreation {
		return payments.SavedCard{}, fmt.Errorf("%w: allpay: gettoken: %w", payments.ErrTokenNotIssued, ans.apiErr)
	}
	if err := answerError(methodGetToken, ans, callErr); err != nil {
		return payments.SavedCard{}, err
	}
	card, ok := savedCardFrom(ans.body)
	if !ok {
		return payments.SavedCard{}, fmt.Errorf("%w: allpay: gettoken: the answer has no token", payments.ErrTokenNotIssued)
	}
	if got := strOf(ans.body, "order_id"); got != ref {
		// An answer that does not name THIS order is not a token of it.
		return payments.SavedCard{}, fmt.Errorf("%w: allpay: gettoken: the answer does not name this order", payments.ErrProviderUnreachable)
	}
	if err := a.cardModeMatches(card); err != nil {
		return payments.SavedCard{}, err
	}
	return card, nil
}

// cardModeMatches refuses a card whose test mode does not fit the config
// (spec 73 §4.1: "Токен с test_mode = 1 в конфигурации live получает
// invalid"): a live config takes only a token stated live, a test config
// only one stated test. A config of unknown mode decides nothing here.
func (a *Adapter) cardModeMatches(card payments.SavedCard) error {
	switch {
	case a.cfg.LiveMode && (!card.TestModeKnown || card.TestMode):
		return fmt.Errorf("%w: allpay: a live configuration got a card whose test mode is %s", payments.ErrCardModeMismatch, cardModeText(card))
	case a.cfg.TestMode && (!card.TestModeKnown || !card.TestMode):
		return fmt.Errorf("%w: allpay: a test configuration got a card whose test mode is %s", payments.ErrCardModeMismatch, cardModeText(card))
	}
	return nil
}

func cardModeText(card payments.SavedCard) string {
	switch {
	case !card.TestModeKnown:
		return "not stated"
	case card.TestMode:
		return "test"
	}
	return "live"
}

// refuseCardOfOtherMode turns an EventCardSaved whose card does not fit the
// config into an acknowledged event without a card (nothing is saved).
func (a *Adapter) refuseCardOfOtherMode(ev payments.NormalizedEvent) payments.NormalizedEvent {
	if ev.Kind != payments.EventCardSaved || ev.Card == nil {
		return ev
	}
	if err := a.cardModeMatches(*ev.Card); err != nil {
		ev.Kind = payments.EventUnknown
		ev.Type = EventTypeCardModeMismatch
		ev.Card = nil
		ev.FailureCode = "allpay_card_test_mode_mismatch"
		ev.FailureMessage = err.Error()
	}
	return ev
}

// savedCardFrom reads a card out of a gettoken answer or a capture webhook.
func savedCardFrom(m map[string]any) (payments.SavedCard, bool) {
	token, _ := m[tokenField].(string)
	if strings.TrimSpace(token) == "" {
		return payments.SavedCard{}, false
	}
	card := payments.SavedCard{
		Token:   payments.CardToken(token),
		Mask:    strOf(m, "card_mask"),
		Brand:   strOf(m, "card_brand"),
		ExpMMYY: strOf(m, "card_exp"),
		Foreign: strOf(m, "foreign_card") == "1",
	}
	if tm := testModeOf(m); tm != nil {
		card.TestMode, card.TestModeKnown = *tm, true
	}
	return card, true
}

// ─────────────────────────────────────────────────────────────────────────────
// CaptureToken
// ─────────────────────────────────────────────────────────────────────────────

// CaptureToken opens a page where the buyer saves a card without a charge
// (capturetoken, api16). The token arrives later by webhook (EventCardSaved).
// "this endpoint cannot verify that the card is valid" — the card is
// `pending` until its first charge (spec 73 §3.3).
//
// VERIFY-6: the capture webhook's signature and fields (status 1, amount 0,
// subscription_create 0, allpay_token) and that it goes to webhook_url.
//
// VERIFY-S3-2: the capturetoken parameters in the API reference list no
// test_mode, so none is sent, even for a test config (an undocumented field
// could be refused with error 2 or change the signature check). The mode is
// enforced on the way back instead: the capture webhook states the token's
// test_mode, and a card whose mode does not fit the config is never turned
// into EventCardSaved (refuseCardOfOtherMode); GetToken refuses it too.
func (a *Adapter) CaptureToken(ctx context.Context, req payments.CaptureTokenRequest) (*payments.CreateHostedCheckoutResponse, error) {
	if err := a.requireCredentials("CaptureToken"); err != nil {
		return nil, err
	}
	ref, err := checkOrderRef("CaptureToken", req.OrderRef)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Save payment method"
	}
	params := map[string]any{
		"order_id":     ref,
		"items":        []any{map[string]any{"name": truncateRunes(title, maxItemNameRunes)}},
		"button_title": "save",
	}
	if req.CallbackURL != "" {
		params["webhook_url"] = req.CallbackURL
	}
	if req.SuccessURL != "" {
		params["success_url"] = req.SuccessURL
	}
	if req.CancelURL != "" {
		params["backlink_url"] = req.CancelURL
	}
	if req.CustomerEmail != "" {
		params["client_email"] = req.CustomerEmail
	}
	if n := strings.TrimSpace(req.CustomerName); n != "" {
		params["client_name"] = truncateRunes(n, maxItemNameRunes)
	}
	if phone := strings.TrimSpace(req.CustomerPhone); phone != "" {
		params["client_phone"] = phone
		if ForeignPhone(phone) {
			params["client_tehudat"] = hiddenTehudat
		}
	}
	if lang := pageLang(req.Locale); lang != "" {
		params["lang"] = lang
	}
	if req.ExpiresAtUnix > 0 {
		exp := req.ExpiresAtUnix
		if floor := a.now().Unix() + minLifetimeSeconds; exp < floor {
			exp = floor
		}
		params["expire"] = json.Number(strconv.FormatInt(exp, 10))
	}
	ans, callErr := a.callV16(ctx, methodCaptureToken, params)
	if err := answerError(methodCaptureToken, ans, callErr); err != nil {
		return nil, err
	}
	pageURL := strOf(ans.body, "payment_url")
	if pageURL == "" {
		return nil, errors.New("allpay: capturetoken: the answer has no payment_url")
	}
	resp := &payments.CreateHostedCheckoutResponse{SessionID: ref, URL: pageURL}
	if exp, ok := params["expire"].(json.Number); ok {
		resp.ExpiresAtUnix, _ = exp.Int64()
	}
	return resp, nil
}

// capturedCard recognises a Capture Token webhook (API reference, Capture
// Token, webhook "Success"): no type, status 1, amount 0,
// subscription_create 0 and a non-empty allpay_token. The token is removed
// from cb.Raw on the way out.
func capturedCard(cb *Callback) (payments.SavedCard, bool) {
	if cb == nil || cb.Type != "" || cb.Status != StatusPaid || cb.AmountMinor != 0 || cb.Raw == nil {
		return payments.SavedCard{}, false
	}
	if sc, ok := scalarValue(cb.Raw["subscription_create"]); !ok || sc != "0" {
		return payments.SavedCard{}, false
	}
	card, ok := savedCardFrom(cb.Raw)
	if !ok {
		return payments.SavedCard{}, false
	}
	delete(cb.Raw, tokenField)
	return card, true
}

// stripCardToken returns body without any card token. The body is DECODED
// (never searched as bytes, which a JSON escape such as token would
// defeat): every key whose name, folded to lower-case letters and digits,
// contains "token" is removed at any depth (objects inside objects and
// arrays), and every string value equal to a token so removed is replaced
// with a placeholder wherever it appears. A body that carries no such key is
// returned unchanged, byte for byte. A body that does not decode as an
// object yields {} rather than risk keeping a token.
func stripCardToken(body []byte) json.RawMessage {
	m, err := decodeObject(body)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	tokens := map[string]bool{}
	if !dropTokenKeys(m, tokens) {
		return json.RawMessage(body)
	}
	cleaned := redactTokenValues(m, tokens)
	out, err := json.Marshal(cleaned)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(out)
}

// isTokenKey folds a key to lower-case letters and digits and looks for
// "token" in it (allpay_token, AllPayToken, card-token, …).
func isTokenKey(k string) bool {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return strings.Contains(b.String(), "token")
}

// dropTokenKeys deletes token keys at every depth, collecting their string
// values. It reports whether anything was removed.
func dropTokenKeys(v any, tokens map[string]bool) bool {
	removed := false
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if isTokenKey(k) {
				if s, ok := val.(string); ok && s != "" {
					tokens[s] = true
				}
				delete(t, k)
				removed = true
				continue
			}
			if dropTokenKeys(val, tokens) {
				removed = true
			}
		}
	case []any:
		for _, item := range t {
			if dropTokenKeys(item, tokens) {
				removed = true
			}
		}
	}
	return removed
}

// redactTokenValues replaces any string equal to a removed token.
func redactTokenValues(v any, tokens map[string]bool) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			t[k] = redactTokenValues(val, tokens)
		}
		return t
	case []any:
		for i, item := range t {
			t[i] = redactTokenValues(item, tokens)
		}
		return t
	case string:
		if tokens[t] {
			return "[redacted]"
		}
	}
	return v
}

// ─────────────────────────────────────────────────────────────────────────────
// DeleteToken
// ─────────────────────────────────────────────────────────────────────────────

// DeleteToken deletes a token at AllPay (deletetoken, api16). Error 9 ("A
// token that does not exist or was already deleted") counts as deleted.
// Whether to call it at all (another card with the same fingerprint) is the
// caller's rule (spec 73 §3.3).
func (a *Adapter) DeleteToken(ctx context.Context, token payments.CardToken) error {
	if err := a.requireCredentials("DeleteToken"); err != nil {
		return err
	}
	if strings.TrimSpace(token.Reveal()) == "" {
		return errors.New("allpay: DeleteToken: the card token is empty")
	}
	ans, callErr := a.callV16(ctx, methodDeleteToken, map[string]any{tokenField: token.Reveal()}, token.Reveal())
	if ans.apiErr != nil && ans.apiErr.Code == ErrCodeIncorrectToken {
		return nil
	}
	if err := answerError(methodDeleteToken, ans, callErr); err != nil {
		return err
	}
	if strOf(ans.body, "status") != "1" {
		return fmt.Errorf("%w: allpay: deletetoken: the answer does not confirm the deletion", payments.ErrProviderUnreachable)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// CancelPayment
// ─────────────────────────────────────────────────────────────────────────────

// CancelPayment closes an unpaid payment link (cancelpayment, api16):
// cancelled 1 → closed (a repeat call answers the same), error 15 →
// already_paid, 27 → in_progress (ask again in a while), 28 → already_closed.
// Error 6 is an error wrapping payments.ErrPaymentOrderNotFound.
//
// VERIFY-11: what the buyer sees on a page that was open, and whether a late
// webhook still arrives after the cancellation.
func (a *Adapter) CancelPayment(ctx context.Context, orderRef string) (payments.CancelOutcome, error) {
	if err := a.requireCredentials("CancelPayment"); err != nil {
		return "", err
	}
	ref, err := checkOrderRef("CancelPayment", orderRef)
	if err != nil {
		return "", err
	}
	ans, callErr := a.callV16(ctx, methodCancelPayment, map[string]any{"order_id": ref})
	if ans.apiErr != nil {
		switch ans.apiErr.Code {
		case ErrCodeAlreadyPaid:
			return payments.CancelAlreadyPaid, nil
		case ErrCodeCannotCancel:
			return payments.CancelInProgress, nil
		case ErrCodeOrderCancelled:
			return payments.CancelAlreadyClosed, nil
		}
	}
	if err := answerError(methodCancelPayment, ans, callErr); err != nil {
		return "", err
	}
	if strOf(ans.body, "cancelled") != "1" {
		return "", fmt.Errorf("%w: allpay: cancelpayment: the answer does not confirm the cancellation", payments.ErrProviderUnreachable)
	}
	if got := strOf(ans.body, "order_id"); got != "" && got != ref {
		return "", fmt.Errorf("%w: allpay: cancelpayment: the answer names another order", payments.ErrProviderUnreachable)
	}
	return payments.CancelClosed, nil
}
