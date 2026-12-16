package templates

import (
	"strings"
	"testing"
)

var shopSubKinds = []string{
	TemplateKindShopSubCreated,
	TemplateKindShopSubUpcoming,
	TemplateKindShopSubPaid,
	TemplateKindShopSubPaymentFailed,
	TemplateKindShopSubPayLink,
	TemplateKindShopSubCardChanged,
	TemplateKindShopSubCardExpiring,
	TemplateKindShopSubPaused,
	TemplateKindShopSubCancelled,
	TemplateKindShopSubResumed,
	TemplateKindShopSubSkipped,
	TemplateKindShopSubBlocked,
	TemplateKindShopSubItemReplaced,
	TemplateKindShopSubCode,
}

func eachShopSub(t *testing.T, check func(*testing.T, string, Rendered)) {
	t.Helper()
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	data := Data{
		HumanCode: "SUB-42",
		Marketing: MarketingConfirmData{WithdrawURL: "https://example.test/cancel/signed"},
		Contact:   BuyerContact{Email: "seller@example.test"},
	}
	for _, kind := range shopSubKinds {
		for _, loc := range []string{"cs", "de", "en", "es", "fr", "he", "ru"} {
			t.Run(kind+"."+loc, func(t *testing.T) {
				if r.ResolveLocale(kind, loc) != loc || r.ResolveLocale(kind, "fi") != "en" {
					t.Fatal("unexpected locale resolution")
				}
				out, err := r.Render(kind, loc, data)
				if err != nil {
					t.Fatal(err)
				}
				check(t, loc, out)
			})
		}
	}
}

func TestShopSubTemplates_FooterHasCancelAndContact(t *testing.T) {
	eachShopSub(t, func(t *testing.T, _ string, out Rendered) {
		for _, part := range []string{"SUB-42", "https://example.test/cancel/signed", "seller@example.test"} {
			if !strings.Contains(out.HTMLBody, part) || !strings.Contains(out.TextBody, part) {
				t.Errorf("missing %q", part)
			}
		}
		if !strings.Contains(out.HTMLBody, `href="https://example.test/cancel/signed"`) || !strings.Contains(out.HTMLBody, `href="mailto:seller@example.test`) {
			t.Error("missing footer link")
		}
	})
}

func TestShopSubTemplates_RTL(t *testing.T) {
	eachShopSub(t, func(t *testing.T, loc string, out Rendered) {
		dir := "ltr"
		if loc == "he" {
			dir = "rtl"
		}
		if !strings.Contains(out.HTMLBody, `<html lang="`+loc+`" dir="`+dir+`">`) {
			t.Error("wrong language or direction")
		}
	})
}

func TestShopSubTemplates_UpcomingAndCode(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	data := Data{
		Shop:         &ShopOrderData{StatusURL: "https://example.test/items", Total: "20 EUR"},
		Change:       ChangeData{NewStart: "2027-02-01"},
		CartReminder: CartReminderData{HoldUntil: "2027-01-30"},
		SaleNotice:   SaleNoticeData{URL: "https://example.test/skip"},
		MyTickets:    MyTicketsLinkData{URL: "https://example.test/address"},
	}
	for _, loc := range []string{"en", "cs", "de", "ru", "es", "fr", "he"} {
		out, err := r.Render(TemplateKindShopSubUpcoming, loc, data)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range []string{data.Change.NewStart, data.CartReminder.HoldUntil, data.Shop.Total, data.Shop.StatusURL, data.SaleNotice.URL, data.MyTickets.URL} {
			if !strings.Contains(out.HTMLBody, value) || !strings.Contains(out.TextBody, value) {
				t.Errorf("%s missing %s", loc, value)
			}
		}
		code, err := r.Render(TemplateKindShopSubCode, loc, Data{Change: ChangeData{Message: "012345"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{code.HTMLBody, code.TextBody} {
			if !strings.Contains(body, "012345") || !strings.Contains(body, "15") {
				t.Errorf("%s missing code or lifetime", loc)
			}
		}
	}
}

func TestShopSubTemplates_OrderAndEvent(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	order := &ShopOrderData{OrderNumber: "ORD-7", Items: []ShopLine{{Title: "A & B", Qty: 2, LineTotal: "42 EUR"}}, Total: "42 EUR", Address: []string{"Street 7"}}
	data := Data{Shop: order, Change: ChangeData{NewStart: "2027-01-15"}}
	check := func(kind string, parts ...string) {
		t.Helper()
		out, err := r.Render(kind, "en", data)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			if !strings.Contains(out.TextBody, part) || !strings.Contains(out.HTMLBody, part) {
				t.Errorf("%s missing %q", kind, part)
			}
		}
		if !strings.Contains(out.HTMLBody, "A &amp; B") || !strings.Contains(out.TextBody, "A & B") {
			t.Error("item title lost or incorrectly escaped")
		}
	}
	check(TemplateKindShopSubCreated, "2027-01-15", "42 EUR")
	check(TemplateKindShopSubPaid, "ORD-7", "Street 7", "42 EUR", "pending")
	data.Change.Message = "organizer"
	check(TemplateKindShopSubPaid, "organizer will send")
	order.StatusURL = "https://example.test/receipt"
	check(TemplateKindShopSubPaid, order.StatusURL)
}
