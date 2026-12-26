package stripe

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/domain/payments"
)

// Only Stripe's own error speaks about the key; the 403 of a proxy does not.
func TestRefusedKeyIsStripesOwnWord(t *testing.T) {
	const html = `<html><body>403 Forbidden</body></html>`
	const own = `{"error":{"type":"invalid_request_error","message":"Invalid API Key provided"}}`
	for _, tc := range []struct {
		name, body string
		status     int
		refused    bool
	}{
		{"stripe 401", own, 401, true},
		{"stripe 403", `{"error":{"type":"permission_error","message":"no right"}}`, 403, true},
		{"proxy 401", html, 401, false},
		{"proxy 403", html, 403, false},
		{"empty 403", ``, 403, false},
		{"stripe 404", `{"error":{"type":"invalid_request_error","message":"No such session"}}`, 404, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			_, err := New(Config{SecretKey: "sk_test_abc", BaseURL: srv.URL + "/v1"}).ReadCheckoutSessionPayment(t.Context(), "cs_1")
			if err == nil || errors.Is(err, payments.ErrCredentialRefused) != tc.refused {
				t.Errorf("read = %v; key refused must be %v", err, tc.refused)
			}
			if got := errors.Is(disputeError(&apiError{Status: tc.status, Message: map[bool]string{true: "no"}[tc.refused], Type: map[bool]string{true: "x"}[tc.refused]}), payments.ErrDisputeNotWritable); got != tc.refused {
				t.Errorf("dispute: key refused = %v, want %v", got, tc.refused)
			}
		})
	}
}
