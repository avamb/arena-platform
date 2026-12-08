package hfeed

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

func TestMyTicketsConfig_SiteKeyOmittedWhenEmpty(t *testing.T) {
	for _, key := range []string{"site-key-1", ""} {
		h := (&Handler{rl: allowAllRateLimiter{}, logger: slog.Default()}).WithContactForm(true, key, "")
		w := httptest.NewRecorder()
		h.HandleMyTicketsConfig(w, httptest.NewRequest(http.MethodGet, "/v1/public/my-tickets/config", nil))
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("key %q: %d %s", key, w.Code, w.Body.String())
		}
		if key == "" && len(got) != 0 {
			t.Fatalf("empty key: %v", got)
		}
		if key != "" && got["turnstile_site_key"] != key {
			t.Fatalf("key %q: %v", key, got)
		}
	}
}

// TestMyTicketsGeneralLink_NoGateNoService: the general entry never runs
// without its service, and never without a captcha gate.
func TestMyTicketsGeneralLink_NoGateNoService(t *testing.T) {
	h := &Handler{rl: allowAllRateLimiter{}, logger: slog.Default()}
	w := httptest.NewRecorder()
	h.HandleMyTicketsGeneralLink(w, httptest.NewRequest(http.MethodPost, "/v1/public/my-tickets/link", strings.NewReader(`{"email":"a@b.co"}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no service: %d", w.Code)
	}
	h.WithMyTickets(mytickets.New(nil, nil), "salt")
	w = httptest.NewRecorder()
	h.HandleMyTicketsGeneralLink(w, httptest.NewRequest(http.MethodPost, "/v1/public/my-tickets/link", strings.NewReader(`{"email":"a@b.co"}`)))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "my_tickets.captcha_not_configured") {
		t.Fatalf("no gate: %d %s", w.Code, w.Body.String())
	}
}
