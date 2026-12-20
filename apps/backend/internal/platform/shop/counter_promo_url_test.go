package shop

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizePartnerURL(t *testing.T) {
	str := func(s string) *string { return &s }
	good := []string{
		"https://partner.example", "http://partner.example/shop?a=1&b=2#x", "  https://partner.example/  ",
		"https://partner.example:8443/path", "https://bücher.example/",
	}
	for _, in := range good {
		got, err := NormalizePartnerURL(str(in))
		if err != nil || got == nil || *got != strings.TrimSpace(in) {
			t.Errorf("%q: got %v, %v", in, got, err)
		}
	}
	for _, in := range []*string{nil, str(""), str("   ")} {
		if got, err := NormalizePartnerURL(in); err != nil || got != nil {
			t.Errorf("empty input must clear without error: %v %v", got, err)
		}
	}
	bad := []string{
		"partner.example", "//partner.example", "ftp://partner.example", "javascript:alert(1)",
		"https://", "https:///path", "https://user:pw@partner.example", "https://user@partner.example",
		"mailto:a@b.example", "https://partner .example", "https://partner.example/a b", "https://partner.example/\u202egnp.exe", "https://partner.example/a\u00a0b",
		"https://partner.example/" + strings.Repeat("a", 500),
	}
	for _, in := range bad {
		_, err := NormalizePartnerURL(str(in))
		e, ok := AsError(err)
		if !ok || e.Code != "counter_promo.invalid_partner_url" || e.Status != 422 {
			t.Errorf("%q: want 422 counter_promo.invalid_partner_url, got %v", in, err)
		}
	}
}

func TestCounterPromoPatch_PartnerURLTriState(t *testing.T) {
	var p CounterPromoPatch
	if err := json.Unmarshal([]byte(`{"name":"x"}`), &p); err != nil || p.PartnerURL.Set {
		t.Fatalf("an absent key must keep the link: %+v %v", p.PartnerURL, err)
	}
	p = CounterPromoPatch{}
	if err := json.Unmarshal([]byte(`{"partner_url":null}`), &p); err != nil || !p.PartnerURL.Set || p.PartnerURL.Value != nil {
		t.Fatalf("null must clear: %+v %v", p.PartnerURL, err)
	}
	p = CounterPromoPatch{}
	if err := json.Unmarshal([]byte(`{"partner_url":"https://partner.example"}`), &p); err != nil ||
		!p.PartnerURL.Set || p.PartnerURL.Value == nil || *p.PartnerURL.Value != "https://partner.example" {
		t.Fatalf("a value must be set: %+v %v", p.PartnerURL, err)
	}
	if err := json.Unmarshal([]byte(`{"partner_url":5}`), &CounterPromoPatch{}); err == nil {
		t.Fatal("a non-string link must be refused")
	}
}
