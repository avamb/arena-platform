package termsdefault

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	placeholder = regexp.MustCompile(`\{\{[A-Z_]+\}\}`)
	// The goods are any goods of the shop: no draft names a kind of them.
	banned = regexp.MustCompile(`(?i)w[i]ne|в[и]н[оа]`)
)

func placeholders(s string) []string {
	var out []string
	for _, p := range placeholder.FindAllString(s, -1) {
		if p != "{{NAME}}" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func TestTermsDefault_AllLocalesHavePlaceholders(t *testing.T) {
	en, err := Text("en")
	if err != nil {
		t.Fatal(err)
	}
	want := placeholders(en)
	for _, p := range []string{"{{MONTHLY_AMOUNT}}", "{{CHARGE_DAY}}", "{{ORGANIZER_LEGAL_NAME}}",
		"{{ORGANIZER_PHONE}}", "{{ORGANIZER_EMAIL}}", "{{MIN_AGE}}", "{{SHIP_COUNTRIES}}"} {
		if !slices.Contains(want, p) {
			t.Errorf("en: no %s", p)
		}
	}
	for _, l := range Locales {
		s, err := Text(l)
		if err != nil {
			t.Fatalf("%s: %v", l, err)
		}
		if got := placeholders(s); !slices.Equal(got, want) {
			t.Errorf("%s: placeholders %v, want %v", l, got, want)
		}
		if !strings.HasPrefix(s, "<!-- DRAFT: legal review required -->") {
			t.Errorf("%s: not marked as a draft", l)
		}
		if banned.MatchString(s) {
			t.Errorf("%s: names a kind of goods", l)
		}
		if l != "en" && s == en {
			t.Errorf("%s: the English text", l)
		}
	}
	if other, err := Text("uk"); err != nil || other != en {
		t.Errorf("another language must get English: %v", err)
	}
}
