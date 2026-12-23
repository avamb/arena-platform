package salesnotify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/attribution"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

func TestSourceText_Variants(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	touch := func(a attribution.Touch) Sale { return Sale{Attribution: attribution.Attribution{Touch: a}} }
	bare := func(age time.Duration, first attribution.First) Sale {
		first.LandedAt = now.Add(-age)
		return Sale{Attribution: attribution.Attribution{
			Touch: attribution.Touch{UTMSource: "facebook", UTMMedium: "fbclid", LandedAt: now},
			First: &first,
		}}
	}
	named := touch(attribution.Touch{UTMSource: "fb", CampaignID: "111", AdID: "222"})
	named.AdNames = map[string]string{"111": "Spring", "222": "Video 1"}
	linked := named
	linked.HasSalesLink, linked.SalesLink = true, "Poster at the door"
	metaFirst := attribution.First{UTMSource: "ig", UTMCampaign: "999"}

	cases := map[string]struct {
		sale Sale
		want string
	}{
		"ad with names":       {named, "Facebook ad · campaign «Spring» · ad «Video 1»"},
		"ad without names":    {touch(attribution.Touch{UTMSource: "instagram", UTMCampaign: "111", AdID: "222"}), "Instagram ad · campaign 111 · ad 222"},
		"campaign name label": {touch(attribution.Touch{UTMSource: "facebook", UTMCampaign: "spring-sale", CampaignID: "111"}), "Facebook ad · campaign «spring-sale»"},
		"meta, no labels":     {touch(attribution.Touch{UTMSource: "instagram"}), "Instagram, no ad labels"},
		"meta, not an ad":     {touch(attribution.Touch{UTMSource: "facebook", UTMCampaign: "bio"}), "Facebook / bio"},
		"sales link wins":     {linked, "sales link «Poster at the door»"},
		"utm source and name": {touch(attribution.Touch{UTMSource: "newsletter", UTMCampaign: "may"}), "newsletter / may"},
		"utm source only":     {touch(attribution.Touch{UTMSource: "newsletter"}), "newsletter"},
		"utm campaign only":   {touch(attribution.Touch{UTMCampaign: "may"}), "campaign may"},
		"nothing":             {Sale{}, "direct or unknown"},
		"fbclid, first ad":    {bare(89*24*time.Hour, metaFirst), "Instagram ad · campaign 999"},
		"fbclid, first old":   {bare(91*24*time.Hour, metaFirst), "Facebook, no ad labels"},
		"fbclid, first other": {bare(time.Hour, attribution.First{UTMSource: "newsletter", UTMCampaign: "may"}), "Facebook, no ad labels"},
	}
	for name, c := range cases {
		if got := sourceText(c.sale); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestFormatSale_SourceLineIsEscaped(t *testing.T) {
	msg := FormatSale(Sale{HasSalesLink: true, SalesLink: "A<B & C"})
	if !strings.Contains(msg, "📣 Source: sales link «A&lt;B &amp; C»\n") {
		t.Fatalf("message = %q", msg)
	}
	if msg := FormatSale(Sale{Source: "complimentary"}); strings.Contains(msg, "Source:") {
		t.Fatalf("an invitation has no source: %q", msg)
	}
}

type fakeAdNames struct {
	store          *fakeStore
	err            error
	campaigns, ads int
}

func (f *fakeAdNames) Refresh(ctx context.Context, _ uuid.UUID) error {
	f.campaigns++
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("no deadline")
	}
	if f.err == nil {
		f.store.metaNames["111"] = "Spring <1>"
	}
	return f.err
}

func (f *fakeAdNames) RefreshAds(context.Context, uuid.UUID) error {
	f.ads++
	if f.err == nil {
		f.store.metaNames["222"] = "Video"
	}
	return f.err
}

func TestHandle_AdNamesAreBestEffort(t *testing.T) {
	org := uuid.NewString()
	for name, c := range map[string]struct {
		refreshErr, readErr error
		want                string
	}{
		"refreshed":    {want: "Source: Facebook ad · campaign «Spring &lt;1&gt;» · ad «Video»"},
		"meta fails":   {refreshErr: errors.New("boom"), want: "Source: Facebook ad · campaign 111 · ad 222"},
		"lookup fails": {readErr: errors.New("boom"), want: "Source: Facebook ad · campaign 111 · ad 222"},
	} {
		store := newFakeStore(Subscription{ID: "1", ChatID: "c", OnOrderPaid: true})
		store.metaNames, store.namesErr = map[string]string{}, c.readErr
		store.sales["o"] = Sale{OrgID: org, Attribution: attribution.Attribution{
			Touch: attribution.Touch{UTMSource: "facebook", CampaignID: "111", AdID: "222"}}}
		sender := &fakeSender{}
		names := &fakeAdNames{store: store, err: c.refreshErr}
		d := NewDispatcher(store, sender, nil).WithAdNames(names)
		d.Handle(context.Background(), outbox.Event{EventType: EventOrderPaid, AggregateID: "o"})
		if len(sender.sent) != 1 || !strings.Contains(sender.sent[0].text, c.want) {
			t.Errorf("%s: sent %+v, want %q", name, sender.sent, c.want)
		}
	}
}
