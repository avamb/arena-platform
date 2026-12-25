package hauth

import (
	"net/http"
	"testing"
)

// The check and the confirmation share one limit per client address.
func TestVerifyEmailConfirm_SharesTheLimitOfTheCheck(t *testing.T) {
	h := newLimitTestHandler()
	for i := 0; i < verifyPerIPAttempts; i++ {
		handle, method := h.VerifyEmail, http.MethodGet
		if i%2 == 1 {
			handle, method = h.VerifyEmailConfirm, http.MethodPost
		}
		if rec := sendAccountRequest(handle, method, "/v1/auth/verify", "", "192.0.2.57:9"); rec.Code != http.StatusBadRequest {
			t.Fatalf("request %d: status = %d, want 400", i, rec.Code)
		}
	}
	assertRateLimited(t, sendAccountRequest(h.VerifyEmailConfirm, http.MethodPost, "/v1/auth/verify", `{}`, "192.0.2.57:9"))
}
