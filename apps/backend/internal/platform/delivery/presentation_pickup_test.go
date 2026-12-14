package delivery

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/delivery/templates"
)

func TestEventPickupLetters(t *testing.T) {
	r, err := templates.New()
	if err != nil {
		t.Fatal(err)
	}
	order := gen.ShopOrderRow{Number: 81722, Total: 1200, Currency: "EUR", DeliveryKind: "pickup", ShipAddress1: "Unused address", Origin: "ticket_cart"}
	items := []gen.ShopOrderItemRow{{ProductTitle: "Poster", Qty: 2, TotalMinor: 1200, ProductKind: "physical"}}
	for _, tc := range []struct{ lang, title, desk, topup, tickets, goods, date string }{
		{"ru", "Товар к получению на мероприятии", "у стойки выдачи", "Самовывоз", "Билеты", "Товар", "в новую дату"},
		{"en", "Items to collect at the event", "at the pickup desk", "Pickup", "Tickets", "Items", "on the new date"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			render := func(kind string, d templates.Data, want ...string) templates.Rendered {
				t.Helper()
				out, err := r.Render(kind, tc.lang, d)
				if err != nil {
					t.Fatal(err)
				}
				for _, body := range []string{out.HTMLBody, out.TextBody} {
					for _, s := range want {
						if !strings.Contains(body, s) {
							t.Errorf("%s missing %q", kind, s)
						}
					}
					if strings.Contains(body, order.ShipAddress1) {
						t.Error("unexpected address")
					}
				}
				return out
			}
			pickup := &templates.EventPickup{Order: buildShopOrderData(order, items, "")}
			members := []*letterMember{{number: "1"}, {number: "2", pickup: pickup}}
			d := templates.Data{Tickets: ticketLines(members, tc.lang, false)}
			out := render(templates.TemplateKindTicket, d, tc.title, tc.desk, "81722", "Poster × 2", pickup.Order.Total)
			for _, body := range []string{out.HTMLBody, out.TextBody} {
				if strings.Count(body, tc.title) != 1 {
					t.Error("expected one pickup block")
				}
			}
			pickup.Location = "<Hall>"
			out = render(templates.TemplateKindTicket, d)
			if !strings.Contains(out.HTMLBody, "&lt;Hall&gt;") || !strings.Contains(out.TextBody, "<Hall>") || strings.Contains(out.HTMLBody, tc.desk) {
				t.Error("custom pickup location")
			}
			d.Tickets[1].Pickup = nil
			out = render(templates.TemplateKindTicket, d)
			if strings.Contains(out.HTMLBody+out.TextBody, tc.title) {
				t.Error("unexpected pickup")
			}
			topup := order
			topup.Origin = "ticket_topup"
			render(templates.TemplateKindShopOrderReceived, templates.Data{Shop: buildShopOrderData(topup, items, "")}, tc.topup)
			render(templates.TemplateKindLatePayment, templates.Data{LatePayment: templates.LatePaymentData{TicketTotal: "30.00 EUR", GoodsTotal: "12.00 EUR", Total: "42.00 EUR"}}, tc.tickets, "30.00 EUR", tc.goods, "12.00 EUR", "42.00 EUR")
			render(templates.TemplateKindChange, templates.Data{Change: templates.ChangeData{Date: true}}, tc.date)
		})
	}
}
