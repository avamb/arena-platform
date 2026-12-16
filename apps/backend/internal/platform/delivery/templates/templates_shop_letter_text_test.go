package templates

import (
	"strings"
	"testing"
)

// The owner's own text is printed in the order letter and in the goods block
// of the ticket letter: escaped, with its line breaks, and nowhere else.
func TestRender_ShopOwnerLetterText(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{"First <b>line</b>", "", "שורה שנייה"}
	const html = "First &lt;b&gt;line&lt;/b&gt;<br><br>שורה שנייה"
	const text = "First <b>line</b>\n\nשורה שנייה\n"
	check := func(kind, loc string, d Data) {
		t.Helper()
		out, err := r.Render(kind, loc, d)
		if err != nil {
			t.Fatalf("%s/%s: %v", kind, loc, err)
		}
		if !strings.Contains(out.HTMLBody, html) || strings.Contains(out.HTMLBody, "<b>line") {
			t.Errorf("%s/%s: html lacks the escaped text", kind, loc)
		}
		if !strings.Contains(strings.ReplaceAll(out.TextBody, "\r\n", "\n"), text) {
			t.Errorf("%s/%s: plain part lacks the text", kind, loc)
		}
	}
	for _, loc := range []string{"cs", "de", "en", "es", "fr", "he", "ru"} {
		d := shopTestData()
		d.Shop.LetterLines = lines
		check(TemplateKindShopOrderReceived, loc, d)
		out, err := r.Render(TemplateKindShopOrderShipped, loc, d)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.TextBody, "שורה שנייה") {
			t.Errorf("shipped/%s carries the order letter text", loc)
		}
	}
	for _, loc := range SupportedLocales {
		order := shopTestData().Shop
		order.LetterLines = lines
		check(TemplateKindTicket, loc, Data{Tickets: []TicketLine{{Number: "1", Pickup: &EventPickup{Order: order}}}})
	}
}
