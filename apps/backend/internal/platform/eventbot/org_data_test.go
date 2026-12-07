package eventbot

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sellerinfo"
)

func TestParseOrgField(t *testing.T) {
	country, _ := orgFieldByCode("k")
	if v, key := parseOrgField(country, " es "); key != "" || v != "ES" {
		t.Errorf("country es = %q %q", v, key)
	}
	for _, bad := range []string{"Spain", "E", "1A", "ÑA"} {
		if _, key := parseOrgField(country, bad); key != "bot.og.err_country" {
			t.Errorf("country %q must be refused, got %q", bad, key)
		}
	}
	form, _ := orgFieldByCode("f")
	if v, key := parseOrgField(form, "  S.L.  "); key != "" || v != "S.L." {
		t.Errorf("form = %q %q", v, key)
	}
	if _, key := parseOrgField(form, strings.Repeat("x", 81)); key != "bot.og.err_legal_form" {
		t.Errorf("an 81-rune form must be refused, got %q", key)
	}
	name, _ := orgFieldByCode("n")
	if v, _ := parseOrgField(name, "Teatro\n Ejemplo   S.L."); v != "Teatro Ejemplo S.L." {
		t.Errorf("a name is folded onto one line, got %q", v)
	}
	if _, key := parseOrgField(name, "   "); key != "bot.og.err_legal_name" {
		t.Errorf("an empty name must be refused, got %q", key)
	}
}

func TestParseOrgTax(t *testing.T) {
	if v, key := parseOrgTax(sellerinfo.SchemeEUVAT, "es b-1234 5678"); key != "" || v != "ESB12345678" {
		t.Errorf("eu vat = %q %q", v, key)
	}
	if _, key := parseOrgTax(sellerinfo.SchemeEUVAT, "B12345678"); key != "bot.og.err_tax_eu_vat" {
		t.Errorf("a bare NIF under EU VAT must be refused with its own hint, got %q", key)
	}
	if v, key := parseOrgTax(sellerinfo.SchemeOther, " B12345678 "); key != "" || v != "B12345678" {
		t.Errorf("other = %q %q", v, key)
	}
}

// The channel card marks a hidden phone and offers the opposite switch.
func TestOrgPhoneLineAndToggle(t *testing.T) {
	t.Parallel()
	b := promoTestBot(t)
	phone, hidden := "+34 600 000 000", true
	ch := openapi.SellerProfileChannel{Id: uuid.New()}
	if row := b.orgPhoneToggleRow("ru", ch); row != nil {
		t.Errorf("no phone, no switch: %+v", row)
	}
	ch.PublicContact = &openapi.SellerProfileContact{Phone: &phone}
	mark := b.texts.T("ru", "bot.og.phone_hidden_mark", nil)
	if line := b.orgPhoneLine("ru", ch); !strings.Contains(line, phone) || strings.Contains(line, mark) {
		t.Errorf("shown line = %q", line)
	}
	if row := b.orgPhoneToggleRow("ru", ch); len(row) != 1 || row[0].CallbackData != "og:cph:"+ch.Id.String() {
		t.Errorf("hide button = %+v", row)
	}
	ch.PublicContact.PhoneHidden = &hidden
	if line := b.orgPhoneLine("ru", ch); !strings.Contains(line, phone+mark) {
		t.Errorf("hidden line = %q", line)
	}
	if row := b.orgPhoneToggleRow("ru", ch); len(row) != 1 || row[0].CallbackData != "og:cps:"+ch.Id.String() {
		t.Errorf("show button = %+v", row)
	}
}

// The move/cancel dialog names the contact buyers get: no hidden number.
func TestContactLabel_OmitsAHiddenPhone(t *testing.T) {
	t.Parallel()
	c := openapi.OrganizerContact{Name: "Org", Email: "o@example.com", Phone: "+34 600 000 000"}
	if got := contactLabel(c); !strings.Contains(got, c.Phone) {
		t.Errorf("shown phone: %q", got)
	}
	c.PhoneHidden = true
	if got := contactLabel(c); strings.Contains(got, c.Phone) {
		t.Errorf("hidden phone: %q", got)
	}
}

// Every field, scheme and missing-field code the screens can name has its
// text keys, so no screen ever prints a raw key.
func TestOrgDataKeysCoverEveryCode(t *testing.T) {
	have := map[string]bool{}
	for _, k := range orgDataKeys {
		have[k] = true
	}
	need := []string{}
	for _, f := range orgFields {
		need = append(need, "bot.og.btn_"+f.Key, "bot.og.q_"+f.Key, "bot.og.err_"+f.Key)
	}
	for _, s := range sellerinfo.Schemes {
		need = append(need, "bot.og.scheme_"+s, "bot.og.q_tax_"+s, "bot.og.err_tax_"+s)
	}
	for _, m := range sellerinfo.Missing(sellerinfo.Profile{}) {
		need = append(need, "bot.og.m_"+m)
	}
	for _, k := range need {
		if !have[k] {
			t.Errorf("missing text key %s", k)
		}
	}
}
