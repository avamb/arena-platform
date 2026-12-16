package delivery

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

func TestShopSubEmail_EveryLetterKindHasATemplate(t *testing.T) {
	r := mustRenderer(t)
	for _, k := range []string{shopsub.EmailKindCreated, shopsub.EmailKindUpcoming, shopsub.EmailKindPaid,
		shopsub.EmailKindPayLink, shopsub.EmailKindPaused, shopsub.EmailKindCancelled, shopsub.EmailKindResumed,
		shopsub.EmailKindCode, shopsub.EmailKindLogin, shopsub.EmailKindPaymentFailed, shopsub.EmailKindCardChanged,
		shopsub.EmailKindCardExpiring, shopsub.EmailKindSkipped, shopsub.EmailKindBlocked} {
		tk := shopSubTemplateKind(k)
		if tk == "" {
			t.Fatalf("%s has no template", k)
		}
		for _, loc := range shopsub.Locales {
			if r.ResolveLocale(tk, loc) != loc {
				t.Errorf("%s has no %s template", tk, loc)
			}
		}
	}
	if shopSubTemplateKind(shopsub.EmailKindUnpaidChat) != "" {
		t.Fatal("the sales-chat message is not a letter")
	}
}

func TestShopSubEmail_StorefrontAndPageLink(t *testing.T) {
	own := "vino.example"
	if got := shopSubStorefront(shopOrg{Slug: "vino", ShopDomain: &own}, "https://shop.arena.example"); got != "https://vino.example" {
		t.Fatalf("own domain: %q", got)
	}
	if got := shopSubStorefront(shopOrg{Slug: "vino"}, "https://shop.arena.example/"); got != "https://shop.arena.example/vino" {
		t.Fatalf("platform host: %q", got)
	}
	if got := shopSubStorefront(shopOrg{Slug: "vino"}, ""); got != "" {
		t.Fatalf("no host: %q", got)
	}
	id := uuid.New()
	signed := shopSubPageURL(shopsub.NewLinkSigner("k-0123456789abcdef0123456789abcdef"), "https://shop.arena.example/vino", id, 3)
	if !strings.HasPrefix(signed, "https://shop.arena.example/vino/subscription#s="+id.String()+"&e=3&m=") {
		t.Fatalf("signed link: %q", signed)
	}
	if got := shopSubPageURL(shopsub.LinkSigner{}, "https://shop.arena.example/vino", id, 3); got != "https://shop.arena.example/vino/subscription" {
		t.Fatalf("without a key the letter links the sign-in page: %q", got)
	}
}

func TestShopSubEmail_BlockedAdviceEveryReasonAndLocale(t *testing.T) {
	for _, reason := range []string{shopsub.BlockOutOfStock, shopsub.BlockCountryNotAllowed, shopsub.BlockAgeReconfirm, shopsub.BlockInvalidAddress} {
		if !shopsub.BuyerBlockReason(reason) {
			t.Fatalf("%s is not a buyer block", reason)
		}
		for _, loc := range shopsub.Locales {
			if blockedAdviceTexts[reason][loc] == "" {
				t.Errorf("%s has no %s advice", reason, loc)
			}
		}
	}
	if shopsub.BuyerBlockReason(shopsub.BlockMerchantConfig) {
		t.Fatal("a merchant block must not be mailed to the buyer")
	}
	if blockedAdvice(shopsub.BlockAgeReconfirm, "fi") != blockedAdviceTexts[shopsub.BlockAgeReconfirm]["en"] {
		t.Fatal("an unknown language falls back to English")
	}
}

func TestShopSubEmail_EventTimeReadsJournalDates(t *testing.T) {
	e := subEvent{Data: map[string]any{"next_charge_at": "2027-02-05T08:00:00Z", "bad": 3}}
	if got := e.time("next_charge_at"); got == nil || got.Day() != 5 {
		t.Fatalf("next_charge_at: %v", got)
	}
	if e.time("bad") != nil || e.time("missing") != nil {
		t.Fatal("a missing or non-string value is no date")
	}
}

func TestShopSubEmail_LoginLetterRenders(t *testing.T) {
	r := mustRenderer(t)
	for _, loc := range shopsub.Locales {
		out, err := r.Render(shopSubTemplateKind(shopsub.EmailKindLogin), loc, templateDataWithLink("https://shop.example/vino/subscription?login=abc"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.HTMLBody, "https://shop.example/vino/subscription?login=abc") ||
			!strings.Contains(out.TextBody, "https://shop.example/vino/subscription?login=abc") {
			t.Errorf("%s: the sign-in link is missing", loc)
		}
	}
}

func mustRenderer(t *testing.T) *templates.Renderer {
	t.Helper()
	r, err := templates.New()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func templateDataWithLink(link string) templates.Data {
	return templates.Data{MyTickets: templates.MyTicketsLinkData{URL: link}}
}

func TestShopSubEmail_CancelLetterSaysWhatHappenedToTheStartedPayment(t *testing.T) {
	cases := map[string]subEvent{
		cancelPayInFlight: {Data: map[string]any{"in_flight": float64(1), "revoking": float64(1)}},
		cancelPayRevoked:  {Data: map[string]any{"in_flight": float64(0), "revoking": float64(1)}},
		cancelPayNone:     {Data: map[string]any{"unsent": float64(2)}},
	}
	for want, ev := range cases {
		if got := cancelPaymentCase(ev); got != want {
			t.Errorf("case %v = %s; want %s", ev.Data, got, want)
		}
		for _, loc := range shopsub.Locales {
			if cancelPaymentTexts[want][loc] == "" {
				t.Errorf("%s has no %s text", want, loc)
			}
		}
	}
	r := mustRenderer(t)
	for _, loc := range shopsub.Locales {
		out, err := r.Render(shopSubTemplateKind(shopsub.EmailKindCancelled), loc, templates.Data{
			Change: templates.ChangeData{Message: cancelPaymentText(cases[cancelPayRevoked], loc)}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.TextBody, cancelPaymentTexts[cancelPayRevoked][loc]) {
			t.Errorf("%s: the started-payment line is missing", loc)
		}
	}
}
