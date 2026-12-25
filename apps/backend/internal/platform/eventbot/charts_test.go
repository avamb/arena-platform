package eventbot

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// chartsURL is the address of the web_app button of the last screen, "" if none.
func chartsURL(t *testing.T, tg *feedStub) string {
	t.Helper()
	text, _ := lastCall(t, tg)
	calls := tg.all()
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].text != text {
			continue
		}
		var kb models.InlineKeyboardMarkup
		if err := json.Unmarshal([]byte(calls[i].markup), &kb); err != nil {
			t.Fatal(err)
		}
		for _, row := range kb.InlineKeyboard {
			for _, btn := range row {
				if btn.WebApp != nil {
					return btn.WebApp.URL
				}
			}
		}
		break
	}
	return ""
}

func chartsWant(path string) string {
	return "https://web.example.test/tg?next=" + url.QueryEscape(path)
}

func TestCharts_FunnelButton(t *testing.T) {
	s, ev := fnBig()
	b, tg := fnTestBot(t, s)
	b.eventCenterURL = "https://web.example.test/"
	ctx := context.Background()
	manager := fnIdentity(membershipRoleManager)
	org := "/o/" + manager.Current.OrgID.String()
	for press, want := range map[string]string{
		"m:30:0:1:o":              chartsWant(org + "/funnel"),
		"s:30:0:1:o":              chartsWant(org + "/funnel"),
		"r:30:0:1:o":              chartsWant(org + "/funnel"),
		"m:30:0:1:" + ev.String(): chartsWant(org + "/events/" + ev.String() + "/funnel"),
		"s:30:0:1:" + ev.String(): chartsWant(org + "/events/" + ev.String() + "/funnel"),
		"l:30:0:1:o":              "",
	} {
		b.funnelPress(ctx, 42, 10, manager, "jwt", press)
		if got := chartsURL(t, tg); got != want {
			t.Errorf("%s: %q, want %q", press, got, want)
		}
	}

	b.funnelPress(ctx, -42, 10, manager, "jwt", "m:30:0:1:o")
	if got := chartsURL(t, tg); got != "" {
		t.Errorf("group chat: %q", got)
	}
	super := fnIdentity("agent")
	super.Superadmin = true
	b.funnelPress(ctx, 42, 10, super, "jwt", "m:30:0:1:o")
	if got := chartsURL(t, tg); got != "" {
		t.Errorf("superadmin: %q", got)
	}
	for _, base := range []string{"", "http://web.example.test"} {
		b.eventCenterURL = base
		b.funnelPress(ctx, 42, 10, manager, "jwt", "m:30:0:1:o")
		if got := chartsURL(t, tg); got != "" {
			t.Errorf("base %q: %q", base, got)
		}
	}
}

func TestCharts_AdsButton(t *testing.T) {
	b, tg := adsTestBot(t, adsBig())
	ctx := context.Background()
	owner := fnIdentity(membershipRoleOwner)
	want := chartsWant("/o/" + owner.Current.OrgID.String() + "/ads/overview")
	for press, url := range map[string]string{"w:1": want, "c:30:r:1": want, "h": "", "k:30:r:1:210000000000": ""} {
		b.adsPress(ctx, 42, 10, owner, "jwt", press)
		if got := chartsURL(t, tg); got != url {
			t.Errorf("%s: %q, want %q", press, got, url)
		}
	}
	super := &Identity{Current: owner.Current, Superadmin: true}
	b.adsPress(ctx, 42, 10, super, "jwt", "w:1")
	if got := chartsURL(t, tg); got != "" {
		t.Errorf("superadmin: %q", got)
	}
}

// A failed read of the Meta connection keeps the button, so the owner learns why.
func TestAds_HubRowWhenTheStatusReadFails(t *testing.T) {
	s := &adsStub{status: 500, code: "x"}
	b, _ := adsTestBot(t, s)
	ctx := context.Background()
	if b.adsHubRow(ctx, "en", fnIdentity(membershipRoleOwner), "jwt") == nil {
		t.Error("the owner lost the button")
	}
	if b.adsHubRow(ctx, "en", fnIdentity(membershipRoleManager), "jwt") != nil {
		t.Error("a manager has the button")
	}
}

func TestMoneyOfAdsAndFunnel_FollowsTheCurrency(t *testing.T) {
	b, _ := fnTestBot(t, &fnStub{})
	for _, c := range []struct {
		minor    int64
		currency string
		locale   string
		want     string
	}{
		{1500, "JPY", "en", "1,500 JPY"},
		{1234567, "krw", "ru", "1\u00a0234\u00a0567 KRW"},
		{-25000, "VND", "es", "-25.000 VND"},
		{1500, "EUR", "en", "15 EUR"},
		{1890, "EUR", "en", "18.90 EUR"},
	} {
		if got := b.adsMoney(c.locale, c.minor, c.currency); got != c.want {
			t.Errorf("ads %d %s = %q, want %q", c.minor, c.currency, got, c.want)
		}
		if got := b.fnMoney(c.locale, []openapi.SalesFunnelMoney{{AmountMinor: c.minor, Currency: c.currency}}); got != c.want {
			t.Errorf("funnel %d %s = %q, want %q", c.minor, c.currency, got, c.want)
		}
	}
}
