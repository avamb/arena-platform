package templates

import (
	"strings"
	"testing"
)

func TestRender_ShopReceived_CounterPromoBlock(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, loc := range SupportedLocales {
		render := func(cp *ShopCounterPromo) Rendered {
			d := shopTestData()
			d.Shop.CounterPromo = cp
			out, err := r.Render(TemplateKindShopOrderReceived, loc, d)
			if err != nil {
				t.Fatalf("%s: %v", loc, err)
			}
			return out
		}
		full := render(&ShopCounterPromo{PartnerName: "Jazz Club", Code: "GIFT-4821", ValidUntil: "31.12.2026 23:59", Conditions: "Tickets only <b>bold</b>"})
		for part, body := range map[string]string{"html": full.HTMLBody, "text": full.TextBody} {
			for _, want := range []string{"Jazz Club", "GIFT-4821", "31.12.2026 23:59", "Tickets only"} {
				if !strings.Contains(body, want) {
					t.Errorf("%s %s lacks %q", loc, part, want)
				}
			}
			if strings.Contains(body, "<no value>") || strings.Contains(body, "{{") {
				t.Errorf("%s %s has an unresolved placeholder", loc, part)
			}
		}
		if strings.Contains(full.HTMLBody, "<b>bold</b>") || !strings.Contains(full.HTMLBody, "&lt;b&gt;") {
			t.Errorf("%s: conditions are not HTML-escaped", loc)
		}
		noEnd := render(&ShopCounterPromo{PartnerName: "Jazz Club", Code: "GIFT-4821"})
		for part, body := range map[string]string{"html": noEnd.HTMLBody, "text": noEnd.TextBody} {
			if !strings.Contains(body, "GIFT-4821") {
				t.Errorf("%s %s without end date lacks the code", loc, part)
			}
			if strings.Contains(body, "31.12.2026") {
				t.Errorf("%s %s printed a date it was not given", loc, part)
			}
		}
		// The validity line carries one more label than the no-end letter.
		if len(full.HTMLBody) <= len(noEnd.HTMLBody) || len(full.TextBody) <= len(noEnd.TextBody) {
			t.Errorf("%s: validity/conditions lines missing", loc)
		}
		for name, cp := range map[string]*ShopCounterPromo{"nil": nil, "empty code": {PartnerName: "Jazz Club", Conditions: "x-cond"}} {
			out := render(cp)
			for part, body := range map[string]string{"html": out.HTMLBody, "text": out.TextBody} {
				if strings.Contains(body, "Jazz Club") || strings.Contains(body, "x-cond") {
					t.Errorf("%s %s: block printed for %s", loc, part, name)
				}
			}
		}
	}
}
