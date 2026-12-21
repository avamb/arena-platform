package shop

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCleanAttribution_KeepsLabelsDropsRefAndUnknownKeys(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	raw := `{"ref":"abc1234","utm_source":"facebook","utm_medium":"cpc","utm_campaign":"winter","utm_content":"v1",
		"utm_term":"wine","placement":"feed","campaign_id":"111","adset_id":"222","ad_id":"333","surprise":"x",
		"landed_at":"2026-12-20T10:00:00Z","first":{"ref":"zzz9999","utm_source":"google","landed_at":"2026-12-01T10:00:00Z"}}`
	got := CleanAttribution(json.RawMessage(raw), now)
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("stored %s: %v", got, err)
	}
	want := map[string]string{"utm_source": "facebook", "utm_medium": "cpc", "utm_campaign": "winter", "utm_content": "v1",
		"utm_term": "wine", "placement": "feed", "campaign_id": "111", "adset_id": "222", "ad_id": "333",
		"landed_at": "2026-12-20T10:00:00Z"}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %q", k, m[k], v)
		}
	}
	for _, k := range []string{"ref", "surprise"} {
		if _, ok := m[k]; ok {
			t.Errorf("key %q must be dropped: %s", k, got)
		}
	}
	first, ok := m["first"].(map[string]any)
	if !ok || first["utm_source"] != "google" {
		t.Fatalf("first = %v", m["first"])
	}
	if _, ok := first["ref"]; ok {
		t.Errorf("first.ref must be dropped: %s", got)
	}
}

func TestCleanAttribution_GarbageIsEmpty(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, raw := range []string{
		"", "null", `"x"`, "42", "[1]", "{}", "{not json",
		`{"ref":"abc1234"}`,
		`{"utm_source":"bad value"}`,
		`{"utm_source":"facebook","landed_at":"2026-01-01T00:00:00Z"}`,
		`{"utm_source":"facebook","landed_at":17}`,
	} {
		if got := string(CleanAttribution(json.RawMessage(raw), now)); got != "{}" {
			t.Errorf("CleanAttribution(%q) = %s, want {}", raw, got)
		}
	}
}

func TestCleanAttribution_LongValueCutTo64(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	got := CleanAttribution(json.RawMessage(`{"utm_source":"`+strings.Repeat("a", 100)+`"}`), now)
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	if s, _ := m["utm_source"].(string); len(s) > 64 {
		t.Fatalf("utm_source kept %d characters", len(s))
	}
}

func TestCleanAttribution_FirstWithOnlyRefIsDropped(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	got := CleanAttribution(json.RawMessage(`{"utm_source":"ig","first":{"ref":"abc1234","landed_at":"2026-12-01T00:00:00Z"}}`), now)
	if strings.Contains(string(got), "first") || !strings.Contains(string(got), `"utm_source":"ig"`) {
		t.Fatalf("got %s", got)
	}
}
