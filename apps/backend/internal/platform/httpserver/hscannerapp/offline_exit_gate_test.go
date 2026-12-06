package hscannerapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOfflineExitV1UnavailableUntilProtocolReady(t *testing.T) {
	h := New(nil, nil)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/scanner-app/scans-exit-v1", strings.NewReader(`{"scans":[]}`))
	h.HandleOfflineExitV1(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("disabled offline exit: got HTTP %d, want 404", w.Code)
	}
}
