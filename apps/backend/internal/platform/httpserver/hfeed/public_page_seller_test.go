package hfeed

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func sp(s string) *string { return &s }

func fullSellerRow() gen.HostedPageSellerRow {
	return gen.HostedPageSellerRow{
		OrgName:            "Teatro Ejemplo",
		LegalName:          sp("Teatro Ejemplo S.L."),
		LegalForm:          sp(" S.L. "),
		TaxID:              sp("ESB12345678"),
		TaxIDScheme:        sp("eu_vat"),
		RegistrationNumber: sp("B12345678"),
		AddressLine1:       sp("Calle Mayor 1"),
		AddressLine2:       sp("Planta 2"),
		AddressPostalCode:  sp("28013"),
		AddressCity:        sp("Madrid"),
		AddressCountry:     sp("es"),
		OrgCountry:         "DE",
		ShowSeller:         true,
		PublicContact:      []byte(`{"email":"tickets@example.com","phone":"+34 600 000 000"}`),
	}
}

// P1a: the legacy show_seller flag no longer decides; a complete profile is
// shown by default.
func TestBuildSeller_CompleteProfileIsShownWhateverTheLegacyFlag(t *testing.T) {
	t.Parallel()
	row := fullSellerRow()
	row.ShowSeller = false
	if got := buildSeller(row); got == nil {
		t.Fatal("a complete profile with the legacy show_seller off must be shown")
	}
}

func TestBuildSeller_SuperadminHiddenPublishesNothing(t *testing.T) {
	t.Parallel()
	row := fullSellerRow()
	row.SellerHidden = true
	if got := buildSeller(row); got != nil {
		t.Fatalf("buildSeller with seller_hidden = %+v, want nil", got)
	}
}

func TestBuildSeller_IncompleteProfilePublishesNothing(t *testing.T) {
	t.Parallel()
	for name, mut := range map[string]func(*gen.HostedPageSellerRow){
		"legal name":  func(r *gen.HostedPageSellerRow) { r.LegalName = sp("  ") },
		"tax id":      func(r *gen.HostedPageSellerRow) { r.TaxID = nil },
		"street":      func(r *gen.HostedPageSellerRow) { r.AddressLine1 = sp("") },
		"city":        func(r *gen.HostedPageSellerRow) { r.AddressCity = nil },
		"postal code": func(r *gen.HostedPageSellerRow) { r.AddressPostalCode = nil },
		"public mail": func(r *gen.HostedPageSellerRow) { r.PublicContact = []byte(`{"phone":"+34 600 000 000"}`) },
		"no contact":  func(r *gen.HostedPageSellerRow) { r.PublicContact = nil },
	} {
		row := fullSellerRow()
		mut(&row)
		if got := buildSeller(row); got != nil {
			t.Errorf("incomplete (%s): buildSeller = %+v, want nil", name, got)
		}
	}
}

func TestBuildSeller_FlagOnPublishesLegalIdentity(t *testing.T) {
	t.Parallel()
	got := buildSeller(fullSellerRow())
	if got == nil {
		t.Fatal("buildSeller returned nil with show_seller on")
	}
	if got.LegalName != "Teatro Ejemplo S.L." || got.TaxID != "ESB12345678" ||
		got.TaxScheme != "eu_vat" || got.RegistrationNumber != "B12345678" || got.LegalForm != "S.L." {
		t.Fatalf("identity wrong: %+v", got)
	}
	if got.Country != "ES" {
		t.Fatalf("country = %q, want the legal-address country ES, not the org country", got.Country)
	}
	if got.Address == nil || got.Address.Line1 != "Calle Mayor 1" || got.Address.City != "Madrid" ||
		got.Address.PostalCode != "28013" || got.Address.Country != "ES" {
		t.Fatalf("address wrong: %+v", got.Address)
	}
	// The e-mail is never published (HP contact form); the phone is.
	if got.PublicContact == nil || got.PublicContact.Email != "" || got.PublicContact.Phone != "+34 600 000 000" {
		t.Fatalf("contact wrong: %+v", got.PublicContact)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "tickets@example.com") {
		t.Fatalf("the public e-mail leaked into the seller block: %s", b)
	}
}

func TestBuildSeller_OptionalFieldsAreOmitted(t *testing.T) {
	t.Parallel()
	got := buildSeller(gen.HostedPageSellerRow{
		OrgName:           "Plain Org",
		LegalName:         sp("Plain Org s.r.o."),
		TaxID:             sp("CZ12345678"),
		AddressLine1:      sp("Ulice 1"),
		AddressCity:       sp("Praha"),
		AddressPostalCode: sp("11000"),
		OrgCountry:        "cz",
		PublicContact:     []byte(`{"email":"tickets@example.com"}`),
	})
	if got == nil {
		t.Fatal("nil seller")
	}
	if got.Country != "CZ" {
		t.Fatalf("country = %q, want fallback to org country CZ", got.Country)
	}
	if got.PublicContact != nil {
		t.Fatalf("contact must be omitted: %+v", got)
	}
	b, _ := json.Marshal(got)
	if s := string(b); strings.Contains(s, "registration_number") || strings.Contains(s, "legal_form") ||
		strings.Contains(s, "line2") || strings.Contains(s, "public_contact") {
		t.Fatalf("empty values leaked into the JSON: %s", s)
	}
}

func TestParsePublicContact(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want *hostedPageSellerContact
	}{
		{"both", `{"email":" a@b.c ","phone":"123"}`, &hostedPageSellerContact{Email: "a@b.c", Phone: "123"}},
		{"email only", `{"email":"a@b.c"}`, &hostedPageSellerContact{Email: "a@b.c"}},
		{"phone only", `{"phone":"123","email":""}`, &hostedPageSellerContact{Phone: "123"}},
		{"empty object", `{}`, nil},
		{"blank values", `{"email":"  ","phone":""}`, nil},
		{"wrong types", `{"email":5,"phone":["x"]}`, nil},
		{"not an object", `"a@b.c"`, nil},
		{"null", `null`, nil},
		{"garbage", `{`, nil},
	}
	for _, tc := range cases {
		got := parsePublicContact([]byte(tc.raw))
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: parsePublicContact(%s) = %+v, want %+v", tc.name, tc.raw, got, tc.want)
		}
	}
	if parsePublicContact(nil) != nil {
		t.Error("nil input must yield nil")
	}
}

// The seller row has no field the organization's own contact columns could
// travel in: a contact can only come from the channel's public_contact.
func TestSellerRowCarriesNoOrganizationContact(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(gen.HostedPageSellerRow{})
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"Email", "Phone", "Contact"} {
		if strings.Contains(strings.ReplaceAll(string(b), "PublicContact", ""), banned) {
			t.Fatalf("HostedPageSellerRow exposes a %q field: %s", banned, b)
		}
	}
}

func TestPublishedContact_EmailOnlyChannelPublishesNothing(t *testing.T) {
	t.Parallel()
	if c := publishedContact([]byte(`{"email":"tickets@example.com"}`)); c != nil {
		t.Fatalf("an e-mail-only contact must publish nothing, got %+v", c)
	}
}

// A hidden phone is never published, and neither is the flag; the seller block
// itself stays.
func TestBuildSeller_HiddenPhoneIsNotPublished(t *testing.T) {
	t.Parallel()
	row := fullSellerRow()
	row.PublicContact = []byte(`{"email":"tickets@example.com","phone":"+34 600 000 000","phone_hidden":true}`)
	got := buildSeller(row)
	if got == nil || got.PublicContact != nil {
		t.Fatalf("buildSeller with a hidden phone = %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), "600") || strings.Contains(string(raw), "phone_hidden") {
		t.Fatalf("the hidden phone leaks: %s %v", raw, err)
	}
}

func TestContactForm_OfferedOnlyWithAPublicEmailAndACaptcha(t *testing.T) {
	t.Parallel()
	row := fullSellerRow()
	row.ShowSeller = false // the form does not depend on the seller block
	h := (&Handler{}).WithContactForm(true, "site-key", "https://arenasoldout.com/legal/privacy")
	f := h.contactForm(row, false, nil)
	if f == nil || !f.Available || f.TurnstileSiteKey != "site-key" || f.PrivacyURL != "https://arenasoldout.com/legal/privacy" {
		t.Fatalf("form = %+v", f)
	}
	if b, _ := json.Marshal(f); strings.Contains(string(b), "@") {
		t.Fatalf("the form block must never carry the address: %s", b)
	}
	if f := (&Handler{}).WithContactForm(false, "site-key", "").contactForm(row, false, nil); f != nil {
		t.Fatalf("a deployment that cannot check the captcha offers no form, got %+v", f)
	}
	// A promoter's page takes the owner only: the public e-mail does not
	// make the form available (owner decision 2026-10-14).
	if f := h.contactForm(row, true, func() bool { return false }); f != nil {
		t.Fatalf("a promoter's page without an owner offers no form, got %+v", f)
	}
	if f := h.contactForm(row, true, func() bool { return true }); f == nil || !f.Available {
		t.Fatalf("a promoter's page with an owner offers the form, got %+v", f)
	}
	row.PublicContact = []byte(`{"phone":"+34 600 000 000"}`)
	if f := h.contactForm(row, false, nil); f != nil {
		t.Fatalf("a page whose messages would reach nobody offers no form, got %+v", f)
	}
	// Without a public e-mail the messages go to the organization's own
	// address, which the block never carries: the letters of such a page link
	// this form instead of printing an address.
	f = h.contactForm(row, false, func() bool { return true })
	if f == nil || !f.Available {
		t.Fatalf("a page whose organization has an address offers the form, got %+v", f)
	}
	if b, _ := json.Marshal(f); strings.Contains(string(b), "@") {
		t.Fatalf("the form block must never carry an address: %s", b)
	}
}
