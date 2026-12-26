package eventbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestScannerPrivacySettings(t *testing.T) {
	org, event := uuid.New(), uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/organizations/"+org.String()+"/scanner/events/"+event.String()+"/privacy" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong scope")
		}
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if r.Method == http.MethodGet {
			v := false
			input.Enabled = &v
		} else if r.Method != http.MethodPut || json.NewDecoder(r.Body).Decode(&input) != nil || input.Enabled == nil {
			t.Error("invalid update")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(input)
	}))
	defer srv.Close()
	c := NewArenaClient(srv.URL, "", srv.Client())
	on, off := true, false
	for _, value := range []*bool{nil, &on, &off} {
		got, err := c.ScannerPrivacy(context.Background(), "test", org, event, value)
		if err != nil || got != (value != nil && *value) {
			t.Fatalf("privacy %v: %v", got, err)
		}
	}
}
