// Package allpaytest is a stub of AllPay's API (https://allpay.to/app) for
// tests of the token flow of the shop subscription (spec
// 08_architecture/73_shop_subscription_execution_ru.md, stage S3) and of the
// stages built on it (S2, S4, S5, S9). It is an ordinary package, not a
// _test file, so every later stage can import it.
//
// The stub answers POST /?show=<method>&mode=<version> with a JSON body,
// checks the request's `sign` with its OWN implementation of AllPay's
// signature algorithm (written from the API reference, independent of the
// adapter's sign.go, so the two check each other) and answers a bad
// signature with error 3, as AllPay does.
//
// Scenarios are queued per method with Enqueue; an empty queue falls back to
// a default answer (a successful charge, a page URL, a deleted token, a
// closed link; paymentstatus answers error 6 and gettoken error 13 until a
// test says otherwise). Builders for the answers the spec cares about —
// declines, errors 15/26/27/28, HTTP 429, statuses 3/4, test_mode, a hung
// request — and for signed webhooks (a token charge, a Capture Token) are
// below.
//
// Nothing here talks to the real AllPay.
package allpaytest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Response is one scripted answer.
type Response struct {
	// HTTPStatus is the HTTP status; 0 means 200 (AllPay answers its errors
	// with 200 too, except 429).
	HTTPStatus int
	// Header is added to the answer (Retry-After).
	Header map[string]string
	// Body is marshalled as the JSON answer. Ignored when RawBody is set.
	Body map[string]any
	// RawBody is written verbatim (an unreadable answer, an HTML error page).
	RawBody string
	// Delay holds the answer back; the request's own cancellation (a client
	// timeout) ends the wait without an answer, like a lost response.
	Delay time.Duration
}

// Request is one request the stub received.
type Request struct {
	// Method is the `show` query value, Mode the `mode`.
	Method, Mode string
	// Body is the decoded JSON body (numbers as json.Number).
	Body map[string]any
	// SignOK reports whether `sign` matched the stub's own signature.
	SignOK bool
}

// Str returns a body field as text ("" when absent).
func (r Request) Str(key string) string {
	v, ok := valueText(r.Body[key])
	if !ok {
		return ""
	}
	return v
}

// Server is the stub.
type Server struct {
	// URL is the value for the adapter's BaseURL (allpay.Config.BaseURL or
	// payments.Options.AllPayAPIBaseURL).
	URL string
	// Login and APIKey are the integration the stub accepts.
	Login, APIKey string

	srv      *httptest.Server
	mu       sync.Mutex
	queued   map[string][]Response
	requests []Request
}

// New starts a stub for one integration; it is closed when the test ends.
func New(tb testing.TB, login, apiKey string) *Server {
	tb.Helper()
	s := &Server{Login: login, APIKey: apiKey, queued: map[string][]Response{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	tb.Cleanup(s.srv.Close)
	return s
}

// Enqueue scripts the next answers of method, in order.
func (s *Server) Enqueue(method string, rs ...Response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued[method] = append(s.queued[method], rs...)
}

// Requests lists what the stub received for method ("" = every method).
func (s *Server) Requests(method string) []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Request
	for _, r := range s.requests {
		if method == "" || r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// Count is len(Requests(method)).
func (s *Server) Count(method string) int { return len(s.Requests(method)) }

// Last is the last request of method; ok false when there was none.
func (s *Server) Last(method string) (Request, bool) {
	rs := s.Requests(method)
	if len(rs) == 0 {
		return Request{}, false
	}
	return rs[len(rs)-1], true
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body, err := decode(raw)
	req := Request{Method: r.URL.Query().Get("show"), Mode: r.URL.Query().Get("mode"), Body: body}
	if err == nil {
		got, _ := body["sign"].(string)
		req.SignOK = got != "" && got == Sign(s.APIKey, body)
	}
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var resp Response
	if q := s.queued[req.Method]; len(q) > 0 {
		resp, s.queued[req.Method] = q[0], q[1:]
	} else {
		resp = s.defaultAnswer(req)
	}
	s.mu.Unlock()

	switch {
	case err != nil:
		resp = APIError(2, "Wrong param value: body")
	case !req.SignOK:
		resp = APIError(3, "Signature is incorrect")
	case req.Str("login") != s.Login:
		resp = APIError(5, "Login incorrect")
	}
	if resp.Delay > 0 {
		select {
		case <-time.After(resp.Delay):
		case <-r.Context().Done():
			return
		}
	}
	for k, v := range resp.Header {
		w.Header().Set(k, v)
	}
	status := resp.HTTPStatus
	if status == 0 {
		status = http.StatusOK
	}
	if resp.RawBody != "" {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp.RawBody)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b := resp.Body
	if b == nil {
		b = map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(b)
}

func (s *Server) defaultAnswer(req Request) Response {
	order := req.Str("order_id")
	switch req.Method {
	case "getpayment":
		if req.Str("allpay_token") != "" {
			return ChargeOK(order, 0)
		}
		return JSON(map[string]any{"payment_url": s.URL + "/pay/" + order, "test_mode": json.Number("0")})
	case "capturetoken":
		return JSON(map[string]any{"payment_url": s.URL + "/capture/" + order})
	case "deletetoken":
		return JSON(map[string]any{"allpay_token": req.Str("allpay_token"), "status": json.Number("1")})
	case "cancelpayment":
		return Cancelled(order)
	case "paymentstatus":
		return APIError(6, "Order not found")
	case "gettoken":
		return APIError(13, "Token creation error")
	}
	return APIError(20, "Incorrect method")
}

// ─────────────────────────────────────────────────────────────────────────────
// Answers
// ─────────────────────────────────────────────────────────────────────────────

// JSON is a 200 answer with body.
func JSON(body map[string]any) Response { return Response{Body: body} }

// APIError is AllPay's {"error_code","error_msg"} with HTTP 200.
func APIError(code int, msg string) Response {
	return JSON(map[string]any{"error_code": json.Number(strconv.Itoa(code)), "error_msg": msg})
}

// ChargeOK is a successful token charge: {"order_id","status":1,"test_mode"}.
func ChargeOK(orderID string, testMode int) Response {
	return JSON(map[string]any{"order_id": orderID, "status": json.Number("1"), "test_mode": json.Number(strconv.Itoa(testMode))})
}

// Decline is error 12 with a decline code (API reference: "The response also
// includes decline_code and decline_reason when a decline code is available").
func Decline(declineCode int, reason string) Response {
	return JSON(map[string]any{
		"error_code":     json.Number("12"),
		"error_msg":      reason,
		"decline_code":   json.Number(strconv.Itoa(declineCode)),
		"decline_reason": reason,
	})
}

// DeclineNoCode is error 12 without a decline code.
func DeclineNoCode(msg string) Response { return APIError(12, msg) }

// TooManyRequests is HTTP 429 with Retry-After (API reference, Request limits).
func TooManyRequests(retryAfterSeconds int) Response {
	return Response{
		HTTPStatus: http.StatusTooManyRequests,
		Header:     map[string]string{"Retry-After": strconv.Itoa(retryAfterSeconds)},
		Body:       map[string]any{"error_code": json.Number("429"), "error_msg": "Too many requests"},
	}
}

// HTTPFailure is a non-JSON answer with the given status (a proxy's 502).
func HTTPFailure(status int, body string) Response {
	return Response{HTTPStatus: status, RawBody: body}
}

// Hang holds the answer back for d (longer than the client's timeout makes a
// lost answer).
func Hang(d time.Duration, then Response) Response {
	then.Delay = d
	return then
}

// StatusOptions are the optional fields of a paymentstatus answer.
type StatusOptions struct {
	// TestMode is "0", "1" or "" (absent).
	TestMode string
	// Currency is both currency_display and currency_payment unless
	// ChargeCurrency is set.
	Currency, ChargeCurrency string
	// DeclineCode / Reason of the last failed attempt (status 0).
	DeclineCode int
	Reason      string
	// Refunded (major units) for status 4.
	Refunded string
	// Cancelled marks a link closed with cancelpayment.
	Cancelled bool
	// Receipt is the receipt URL.
	Receipt string
}

// Status is a paymentstatus answer: status (0, 1, 3, 4) and amount in major
// units ("100", "18.9").
func Status(orderID string, status int, amountMajor string, o StatusOptions) Response {
	b := map[string]any{
		"order_id": orderID,
		"status":   json.Number(strconv.Itoa(status)),
		"amount":   json.Number(amountMajor),
		"inst":     json.Number("1"),
		"method":   "card",
	}
	cur := o.Currency
	if cur == "" {
		cur = "ILS"
	}
	b["currency_display"] = cur
	b["currency_payment"] = cur
	if o.ChargeCurrency != "" {
		b["currency_payment"] = o.ChargeCurrency
	}
	if o.TestMode != "" {
		b["test_mode"] = json.Number(o.TestMode)
	}
	if o.DeclineCode != 0 {
		b["decline_code"] = json.Number(strconv.Itoa(o.DeclineCode))
		b["decline_reason"] = o.Reason
		b["error"] = o.Reason
	} else if o.Reason != "" {
		b["error"] = o.Reason
	}
	if o.Refunded != "" {
		b["refunded"] = json.Number(o.Refunded)
	}
	if o.Cancelled {
		b["cancelled"] = json.Number("1")
	}
	if o.Receipt != "" {
		b["receipt"] = o.Receipt
	}
	return JSON(b)
}

// Token is a gettoken answer.
func Token(orderID, token, mask, brand, exp string, testMode, foreign int) Response {
	return JSON(map[string]any{
		"order_id":     orderID,
		"allpay_token": token,
		"card_mask":    mask,
		"card_brand":   brand,
		"card_exp":     exp,
		"test_mode":    json.Number(strconv.Itoa(testMode)),
		"foreign_card": json.Number(strconv.Itoa(foreign)),
	})
}

// Cancelled is a cancelpayment success ({"order_id","status":0,"cancelled":1}).
func Cancelled(orderID string) Response {
	return JSON(map[string]any{"order_id": orderID, "status": json.Number("0"), "cancelled": json.Number("1")})
}

// ─────────────────────────────────────────────────────────────────────────────
// Webhooks
// ─────────────────────────────────────────────────────────────────────────────

// ChargeWebhookFields is the payment webhook of a token charge (API
// reference: "identical in structure to webhooks from regular payments").
func ChargeWebhookFields(orderID, amountMajor, currency string, status, testMode int) map[string]any {
	return map[string]any{
		"order_id":         orderID,
		"status":           json.Number(strconv.Itoa(status)),
		"amount":           json.Number(amountMajor),
		"currency_display": currency,
		"currency_payment": currency,
		"currency_course":  json.Number("1"),
		"inst":             json.Number("1"),
		"method":           "card",
		"card_mask":        "465901******7049",
		"card_brand":       "Visa",
		"card_exp":         "0829",
		"test_mode":        json.Number(strconv.Itoa(testMode)),
		"foreign_card":     json.Number("0"),
	}
}

// CaptureWebhookFields is a successful Capture Token webhook (status 1,
// amount 0, subscription_create 0, allpay_token).
func CaptureWebhookFields(orderID, token string, testMode int) map[string]any {
	return map[string]any{
		"order_id":            orderID,
		"status":              json.Number("1"),
		"amount":              json.Number("0"),
		"subscription_create": json.Number("0"),
		"allpay_token":        token,
		"items":               []any{map[string]any{"name": "Save payment method"}},
		"method":              "card",
		"card_mask":           "465901******7049",
		"card_brand":          "Visa",
		"card_exp":            "0829",
		"test_mode":           json.Number(strconv.Itoa(testMode)),
		"foreign_card":        json.Number("0"),
	}
}

// SignedWebhook adds `sign` under apiKey and marshals the body.
func SignedWebhook(apiKey string, fields map[string]any) []byte {
	m := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		m[k] = v
	}
	m["sign"] = Sign(apiKey, m)
	// The fields are JSON-safe values built by the caller; a failure leaves
	// nil, which no verifier accepts.
	b, _ := json.Marshal(m)
	return b
}

// ─────────────────────────────────────────────────────────────────────────────
// Signature (API reference, "Signature Algorithm"), written independently
// ─────────────────────────────────────────────────────────────────────────────

// Sign is AllPay's signature: values of the sorted keys (sign, "" and null
// left out; arrays and objects flattened, object keys sorted at every level),
// joined with ":", the API key appended, SHA-256, lowercase hex.
func Sign(apiKey string, params map[string]any) string {
	var parts []string
	for _, k := range sorted(params) {
		v := params[k]
		if k == "sign" {
			continue
		}
		switch t := v.(type) {
		case []any:
			for _, item := range t {
				parts = appendItem(parts, item)
			}
		case map[string]any:
			for _, kk := range sorted(t) {
				parts = appendItem(parts, t[kk])
			}
		default:
			if s, ok := valueText(v); ok {
				parts = append(parts, s)
			}
		}
	}
	parts = append(parts, apiKey)
	sum := sha256.Sum256([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])
}

func appendItem(parts []string, item any) []string {
	if m, ok := item.(map[string]any); ok {
		for _, k := range sorted(m) {
			if s, ok := valueText(m[k]); ok {
				parts = append(parts, s)
			}
		}
		return parts
	}
	if s, ok := valueText(item); ok {
		parts = append(parts, s)
	}
	return parts
}

// valueText: "" and null are skipped; true/false are 1/0; a JSON number in
// its shortest exact form (100.00 → 100, 100.50 → 100.5).
func valueText(v any) (string, bool) {
	switch t := v.(type) {
	case nil:
		return "", false
	case string:
		return t, t != ""
	case bool:
		if t {
			return "1", true
		}
		return "0", true
	case json.Number:
		lit := t.String()
		if !strings.ContainsAny(lit, ".eE") {
			return lit, true
		}
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil {
			return lit, true
		}
		return strconv.FormatFloat(f, 'f', -1, 64), true
	case int:
		return strconv.Itoa(t), true
	case int64:
		return strconv.FormatInt(t, 10), true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func sorted(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func decode(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("allpaytest: empty body")
	}
	return m, nil
}
