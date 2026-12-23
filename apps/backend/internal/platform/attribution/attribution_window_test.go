package attribution_test

import (
	"testing"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/attribution"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

var windowNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) string { return windowNow.Add(-d).Format(time.RFC3339) }

func TestCleanAdWindow(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		in string
		ok bool
	}{
		{`{"utm_source":"ig","landed_at":"` + ago(90*day) + `"}`, true},
		{`{"utm_campaign":"c","ref":"x7k2qpm","landed_at":"` + ago(89*day) + `"}`, true},
		{`{"utm_source":"ig","landed_at":"` + ago(90*day+time.Second) + `"}`, false},
		{`{"ref":"x7k2qpm","landed_at":"` + ago(8*day) + `"}`, false},
	}
	for _, c := range cases {
		if _, ok := attribution.Clean([]byte(c.in), windowNow); ok != c.ok {
			t.Errorf("Clean(%s) ok = %v; want %v", c.in, ok, c.ok)
		}
	}
	a, ok := attribution.Clean([]byte(`{"utm_source":"tg","first":{"utm_source":"ig","campaign_id":"1","adset_id":"2","ad_id":"bad value!","landed_at":"`+ago(day)+`"}}`), windowNow)
	if !ok || a.First == nil || a.First.CampaignID != "1" || a.First.AdsetID != "2" || a.First.AdID != "" {
		t.Errorf("first ad ids = %+v", a.First)
	}
}

func TestMergeTouchLastAdWins(t *testing.T) {
	ad := attribution.Attribution{Touch: attribution.Touch{
		UTMSource: "IG", UTMCampaign: "c1", CampaignID: "1", AdsetID: "2", AdID: "3",
		LandedAt: windowNow.Add(-attribution.Window),
	}}
	bare := attribution.Attribution{Touch: attribution.Touch{UTMSource: "facebook", UTMMedium: "fbclid", LandedAt: windowNow}}

	got := attribution.MergeTouch(ad, bare)
	if got.Touch != ad.Touch || got.First != nil {
		t.Errorf("bare fbclid replaced the ad: %+v", got)
	}
	withRef := bare
	withRef.Ref = "x7k2qpm"
	if got = attribution.MergeTouch(ad, withRef); got.Ref != "x7k2qpm" || got.UTMCampaign != "c1" {
		t.Errorf("ref of next not kept: %+v", got.Touch)
	}
	old := ad
	old.LandedAt = old.LandedAt.Add(-time.Second)
	got = attribution.MergeTouch(old, bare)
	if got.UTMMedium != "fbclid" || got.First == nil || got.First.AdID != "3" || got.First.CampaignID != "1" || got.First.AdsetID != "2" {
		t.Errorf("an ad older than the window must give way, first with ids: %+v", got)
	}
	other := ad
	other.UTMSource = "google"
	if got = attribution.MergeTouch(other, bare); got.UTMMedium != "fbclid" {
		t.Errorf("a non-Meta campaign must give way: %+v", got.Touch)
	}
}

// Every source MergeTouch treats as Meta is one the ads reconciliation counts.
func TestMergeTouchMetaSources(t *testing.T) {
	bare := attribution.Attribution{Touch: attribution.Touch{UTMSource: "facebook", UTMMedium: "fbclid", LandedAt: windowNow}}
	for _, src := range []string{"facebook", "fb", "instagram", "ig", "meta", "facebook_ads", "instagram_ads", "an", "msg"} {
		prev := attribution.Attribution{Touch: attribution.Touch{UTMSource: src, UTMCampaign: "c", LandedAt: windowNow}}
		if !metaconnect.IsMetaSource(src) || attribution.MergeTouch(prev, bare).UTMCampaign != "c" {
			t.Errorf("source %q differs between attribution and metaconnect", src)
		}
	}
}
