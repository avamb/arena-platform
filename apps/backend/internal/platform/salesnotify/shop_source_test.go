package salesnotify

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/attribution"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func adSample(locale string) ShopOrder {
	s := shopSample()
	s.Locale = locale
	s.Attribution = &attribution.Attribution{Touch: attribution.Touch{
		UTMSource: "ig", UTMCampaign: "120", CampaignID: "120", AdID: "777",
	}}
	s.AdNames = map[string]string{"120": "Весна <1>", "777": "Видео"}
	return s
}

const (
	ruAdLine = "📣 Источник: реклама в Instagram · кампания «Весна &lt;1&gt;» · объявление «Видео»"
	enAdLine = "📣 Source: Instagram ad · campaign «Весна &lt;1&gt;» · ad «Видео»"
)

func TestShopSourceLine_Texts(t *testing.T) {
	for locale, want := range map[string]string{"ru": ruAdLine, "en": enAdLine} {
		if got := FormatShopSale(adSample(locale)); !strings.HasSuffix(got, "\n"+want) {
			t.Errorf("%s:\n%s", locale, got)
		}
	}
	for locale, want := range map[string]string{
		"ru": "📣 Источник: прямой переход или неизвестно", "en": "📣 Source: direct or unknown",
	} {
		s := shopSample()
		s.Locale, s.Attribution = locale, &attribution.Attribution{}
		if got := FormatShopSale(s); !strings.HasSuffix(got, "\n"+want) {
			t.Errorf("%s unknown:\n%s", locale, got)
		}
	}
	s := adSample("ru")
	s.AdNames = nil
	s.Attribution = &attribution.Attribution{Touch: attribution.Touch{UTMSource: "news<", UTMCampaign: "may"}}
	if got := shopSourceLine(s); got != "📣 Источник: news&lt; / may" {
		t.Errorf("other utm: %q", got)
	}
	// Not read, or a monthly charge: no line. The courier text never has one.
	if got := FormatShopSale(shopSample()); strings.Contains(got, "📣") {
		t.Errorf("unread attribution printed a source:\n%s", got)
	}
	s = adSample("ru")
	s.Order.Origin = "subscription"
	if got := FormatShopSale(s); strings.Contains(got, "📣") {
		t.Errorf("subscription printed a source:\n%s", got)
	}
	s = adSample("ru")
	s.ShowSource = true
	if got := FormatShopCourierText(s); strings.Contains(got, "📣") {
		t.Errorf("courier text carries the source:\n%s", got)
	}
}

func TestRenderDeliveryCard_SourceOnlyWhenShown(t *testing.T) {
	st := cardSample(shop.StepPacked)
	st.Shop = adSample("ru")
	if got := RenderDeliveryCard(st).Text; strings.Contains(got, "📣") {
		t.Errorf("pure delivery card:\n%s", got)
	}
	st.Shop.ShowSource = true
	if got := RenderDeliveryCard(st).Text; !strings.Contains(got, ruAdLine) {
		t.Errorf("card of a sales chat:\n%s", got)
	}
}

// hearsStore is cardStore whose cards remember whether the chat hears
// shop_sale, as PGStore.Cards does.
type hearsStore struct{ *cardStore }

func (c hearsStore) Cards(ctx context.Context, orderID string) ([]CardRef, error) {
	refs, err := c.cardStore.Cards(ctx, orderID)
	for i := range refs {
		refs[i].HearsSale = refs[i].SubscriptionID == "both"
	}
	return refs, err
}

func TestDispatcher_SourceOnCardFollowsTheChat_AndSurvivesReRender(t *testing.T) {
	subs := []Subscription{
		{ID: "both", OrgID: orgVino, ChatID: "-3", OnOrderPaid: true, Kinds: []string{KindShopSale, KindShopDelivery}},
		{ID: "delivery", OrgID: orgVino, ChatID: "-2", OnOrderPaid: true, Kinds: []string{KindShopDelivery}},
	}
	for _, buttons := range []bool{true, false} {
		store := hearsStore{&cardStore{fakeStore: newFakeStore(subs...), saved: map[string]int64{}}}
		store.shopOrds["o-1"] = adSample("en")
		store.state = cardSample(shop.StepWaiting)
		store.state.Shop = adSample("en")
		// An unreadable name never stops the message.
		store.namesErr = errors.New("boom")
		snd := &cardSender{}
		d := NewDispatcher(store, snd, nil).WithDeliveryButtons(buttons)
		ctx := context.Background()
		d.Handle(ctx, shopEvent(EventShopOrderPaid, "o-1", nil))
		both, pure := sentTo(&snd.fakeSender, "-3"), sentTo(&snd.fakeSender, "-2")
		if len(both) != 1 || len(pure) != 1 || !strings.Contains(both[0], enAdLine) || strings.Contains(pure[0], "📣") {
			t.Fatalf("buttons %v: both %v pure %v", buttons, both, pure)
		}
		if !buttons {
			continue
		}
		store.state = cardSample(shop.StepPacked)
		store.state.Shop = adSample("en")
		for sub, want := range map[string]bool{"both": true, "delivery": false} {
			store.saved, snd.edits = map[string]int64{sub: 1}, nil
			d.RefreshCards(ctx, orgVino, "o-1")
			if len(snd.edits) != 1 || strings.Contains(snd.edits[0].Text, enAdLine) != want {
				t.Fatalf("re-render for %s: %+v", sub, snd.edits)
			}
		}
	}
}
