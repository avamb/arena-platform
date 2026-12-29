package hfeed

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSentTicketEmail(t *testing.T) {
	buyer, other := "alice@example.com", "other@example.com"
	for _, status := range []string{"pending", "processing", "failed", "skipped", "disabled"} {
		if sentTicketEmail(buyer, status, &buyer, nil) != "" {
			t.Errorf("unexpected address for %s", status)
		}
	}
	if sentTicketEmail(buyer, "sent", nil, &buyer) != "a•••@example.com" ||
		sentTicketEmail(buyer, "sent", &other, &buyer) != "" ||
		sentTicketEmail(buyer, "sent", nil, nil) != "" {
		t.Fatal("wrong delivery recipient or mask")
	}
}

// The order status changes within seconds of a payment and carries ticket
// links: every answer, errors included, must be uncacheable.
func TestHandleGetPublicCheckoutStatus_SetsNoStoreOnErrors(t *testing.T) {
	h := &Handler{} // no queries wired: the 503 dependency path
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/public/checkout/abc", nil)

	h.HandleGetPublicCheckoutStatus(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}
