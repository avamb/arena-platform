package delivery

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
)

// goodsLabels is the word of the "Goods" row of the Payment block per language.
var goodsLabels = map[string]string{
	"cs": "Zboží", "de": "Waren", "en": "Goods", "es": "Productos", "et": "Kaubad",
	"fi": "Tuotteet", "fr": "Articles", "he": "מוצרים", "hu": "Termékek", "lt": "Prekės",
	"lv": "Preces", "pl": "Towary", "ru": "Товары", "uk": "Товари",
}

func goodsPaymentSummary() gen.DeliveryPaymentSummary {
	n, status := int64(1001), "paid"
	return gen.DeliveryPaymentSummary{
		OrderNumber: &n, OrderStatus: &status, Currency: "ILS",
		Subtotal: 500, Total: 500, TicketCount: 1,
	}
}

func TestPaymentBlockChargedGoodsWithoutPickup(t *testing.T) {
	s := goodsPaymentSummary()
	s.HasPaidGoods = true
	if got := addGoodsToPayment(buildPaymentData(s, "UTC", 1), s, nil); got != nil {
		t.Fatalf("unexpected payment block: %+v", got)
	}
}

func TestPaymentBlock_FreeTicketsPaidGoods(t *testing.T) {
	s := goodsPaymentSummary()
	s.Subtotal, s.Total = 0, 0
	if got := buildPaymentData(s, "UTC", 1); got != nil {
		t.Fatalf("free order without goods: %+v", got)
	}
	s.HasPaidGoods = true
	pickup := &templates.EventPickup{TotalMinor: 20000, Currency: "ILS"}
	pay := addGoodsToPayment(buildPaymentData(s, "UTC", 1), s, pickup)
	if pay == nil || pay.Goods != "200.00 ILS" || pay.Total != "200.00 ILS" {
		t.Fatalf("payment = %+v", pay)
	}
	if got := addGoodsToPayment(buildPaymentData(s, "UTC", 1), s, nil); got != nil {
		t.Fatalf("goods not listable: %+v", got)
	}
}

// A ticket of 5.00 and goods of 200.00 bought together: the Payment block
// prints a Goods row and a total of 205.00 in the HTML and the text part of
// every language; without goods the row is absent and the total stays 5.00.
func TestPaymentBlock_GoodsInTotal_AllLocales(t *testing.T) {
	r, err := templates.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, loc := range templates.SupportedLocales {
		label, ok := goodsLabels[loc]
		if !ok {
			t.Fatalf("%s: no goods label in the test", loc)
		}
		render := func(pickup *templates.EventPickup) (html, text string) {
			s := goodsPaymentSummary()
			pay := buildPaymentData(s, "UTC", 1)
			addGoodsToPayment(pay, s, pickup)
			out, err := r.Render(templates.TemplateKindTicket, loc, templates.Data{
				TicketID: "253", RecipientEmail: "buyer@example.com", EventName: "Jazz Night",
				Tickets: []templates.TicketLine{{Number: "253", Price: "5.00 ILS"}},
				Payment: pay,
			})
			if err != nil {
				t.Fatalf("%s: %v", loc, err)
			}
			// A Windows checkout may hold the templates with CRLF line ends.
			return out.HTMLBody, strings.ReplaceAll(out.TextBody, "\r\n", "\n")
		}

		html, text := render(&templates.EventPickup{TotalMinor: 20000, Currency: "ILS"})
		for name, body := range map[string]string{"html": html, "text": text} {
			if !strings.Contains(body, label) {
				t.Errorf("%s %s: no goods label %q", loc, name, label)
			}
			if !strings.Contains(body, "200.00 ILS") || !strings.Contains(body, "205.00 ILS") {
				t.Errorf("%s %s: want goods 200.00 and total 205.00 ILS", loc, name)
			}
		}
		if !strings.Contains(text, "- "+label+": 200.00 ILS\n") {
			t.Errorf("%s text: goods line missing or malformed:\n%s", loc, text)
		}

		html, text = render(nil)
		for name, body := range map[string]string{"html": html, "text": text} {
			if strings.Contains(body, "200.00") || strings.Contains(body, "205.00") {
				t.Errorf("%s %s: goods amount without goods", loc, name)
			}
		}
		if strings.Contains(text, "- "+label+":") {
			t.Errorf("%s text: goods row without goods", loc)
		}
		if !strings.Contains(text, "5.00 ILS") {
			t.Errorf("%s text: total 5.00 ILS lost", loc)
		}
	}
}

func TestAddGoodsToPayment_Guards(t *testing.T) {
	s := goodsPaymentSummary()
	for name, pickup := range map[string]*templates.EventPickup{
		"no pickup":      nil,
		"other currency": {TotalMinor: 20000, Currency: "EUR"},
		"zero goods":     {TotalMinor: 0, Currency: "ILS"},
	} {
		pay := buildPaymentData(s, "UTC", 1)
		before := *pay
		addGoodsToPayment(pay, s, pickup)
		if *pay != before {
			t.Errorf("%s: payment changed: %+v", name, *pay)
		}
	}
	addGoodsToPayment(nil, s, &templates.EventPickup{TotalMinor: 100, Currency: "ILS"}) // no block: no panic
	pay := buildPaymentData(s, "UTC", 1)
	addGoodsToPayment(pay, s, &templates.EventPickup{TotalMinor: 20000, Currency: "ils"})
	if pay.Goods != "200.00 ILS" || pay.Total != "205.00 ILS" {
		t.Errorf("goods %q total %q", pay.Goods, pay.Total)
	}
}
