package templates

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// hasSiteLocaleTemplate reports whether a template file kind.loc is expected:
// the seven languages added in L-4 (parityLocales) are translated only for the
// buyer kinds in buyerKindsForSiteLocales; every older language has every kind.
func hasSiteLocaleTemplate(kind, loc string) bool {
	isNew := false
	for _, l := range parityLocales {
		if l == loc {
			isNew = true
		}
	}
	if !isNew {
		return true
	}
	for _, k := range buyerKindsForSiteLocales {
		if k == kind {
			return true
		}
	}
	return false
}

func TestNew_ParsesAllEmbeddedFiles(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := r.KnownTemplates()
	var want []string
	for _, kind := range []string{
		TemplateKindTicket, TemplateKindInvitation,
		TemplateKindChange, TemplateKindCancel, TemplateKindRefundBlocked, TemplateKindScanException, TemplateKindRefund,
		TemplateKindShopOrderReceived, TemplateKindShopOrderShipped, TemplateKindShopOrderDelivered, TemplateKindShopOrderRefunded, TemplateKindSalesAlert,
		TemplateKindShopSubCreated, TemplateKindShopSubUpcoming, TemplateKindShopSubPaid,
		TemplateKindShopSubPaymentFailed, TemplateKindShopSubPayLink, TemplateKindShopSubCardChanged,
		TemplateKindShopSubCardExpiring, TemplateKindShopSubPaused, TemplateKindShopSubCancelled,
		TemplateKindShopSubResumed, TemplateKindShopSubSkipped, TemplateKindShopSubBlocked, TemplateKindShopSubItemReplaced, TemplateKindShopSubCode, TemplateKindShopSubLogin,
		TemplateKindSaleSubscribeConfirm, TemplateKindSaleOpen,
		TemplateKindReferralCashbackSent, TemplateKindReferralCashbackUnavailable, TemplateKindReferralReversalOrganizer,
		TemplateKindReferralPayoutOrganizer,
		TemplateKindCheckoutReminder, TemplateKindMarketingConfirm, TemplateKindMyTicketsLink, TemplateKindLatePayment, TemplateKindPaymentDateCancelled,
	} {
		for _, loc := range SupportedLocales {
			if !hasSiteLocaleTemplate(kind, loc) {
				continue // organizer and shop kinds stay English for the L-4 locales
			}
			want = append(want, kind+"."+loc)
		}
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("KnownTemplates mismatch:\n got=%v\nwant=%v", got, want)
	}
}

func TestSupportedLocalesMatchEmbeddedFiles(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	for _, loc := range SupportedLocales {
		for _, kind := range []string{
			TemplateKindTicket, TemplateKindInvitation,
			TemplateKindChange, TemplateKindCancel, TemplateKindRefundBlocked, TemplateKindScanException, TemplateKindRefund,
			TemplateKindShopOrderReceived, TemplateKindShopOrderShipped, TemplateKindShopOrderDelivered, TemplateKindShopOrderRefunded, TemplateKindSalesAlert,
			TemplateKindSaleSubscribeConfirm, TemplateKindSaleOpen,
			TemplateKindReferralCashbackSent, TemplateKindReferralCashbackUnavailable, TemplateKindReferralReversalOrganizer,
			TemplateKindReferralPayoutOrganizer,
			TemplateKindCheckoutReminder, TemplateKindMarketingConfirm, TemplateKindMyTicketsLink, TemplateKindLatePayment, TemplateKindPaymentDateCancelled,
		} {
			want := loc
			if !hasSiteLocaleTemplate(kind, loc) {
				want = DefaultLocale // not translated on purpose: English fallback
			}
			if got := r.ResolveLocale(kind, loc); got != want {
				t.Errorf("ResolveLocale(%q,%q)=%q, want %q", kind, loc, got, want)
			}
		}
	}
}

func TestResolveLocale_FallbacksToEnglish(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	cases := []string{"", "pt", "klingon", "EN-US", "  ", "ZH-Hant-TW"}
	for _, in := range cases {
		got := r.ResolveLocale(TemplateKindTicket, in)
		// "EN-US" should normalize to "en" — a hit, not a fallback.
		if strings.EqualFold(strings.SplitN(in, "-", 2)[0], "en") {
			if got != "en" {
				t.Errorf("ResolveLocale(%q)=%q want en", in, got)
			}
			continue
		}
		if got != DefaultLocale {
			t.Errorf("ResolveLocale(%q)=%q want %q", in, got, DefaultLocale)
		}
	}
}

func TestRender_AllLocalesEmitNonEmptyOutput(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	data := Data{
		TicketID:       "11111111-2222-3333-4444-555555555555",
		RecipientEmail: "fan@example.com",
		HolderName:     "Lena",
		EventName:      "Symphonic Night",
		SessionStart:   "2026-09-12 20:00 (Europe/Berlin)",
		VenueName:      "Philharmonie Berlin",
		TierName:       "Parkett A",
		Branding: Branding{
			OrgName:      PlatformOrgName,
			LogoURL:      PlatformLogoURL,
			LogoAlt:      PlatformOrgName,
			LegalName:    PlatformLegalName,
			ContactEmail: PlatformContactEmail,
		},
	}
	for _, kind := range []string{TemplateKindTicket, TemplateKindInvitation} {
		for _, loc := range SupportedLocales {
			out, err := r.Render(kind, loc, data)
			if err != nil {
				t.Fatalf("Render(%s,%s): %v", kind, loc, err)
			}
			if out.Subject == "" {
				t.Errorf("%s/%s: empty subject", kind, loc)
			}
			if !strings.Contains(out.HTMLBody, data.EventName) {
				t.Errorf("%s/%s: HTMLBody missing event name", kind, loc)
			}
			if !strings.Contains(out.TextBody, data.EventName) {
				t.Errorf("%s/%s: TextBody missing event name", kind, loc)
			}
			if !strings.Contains(out.TextBody, data.TicketID) {
				t.Errorf("%s/%s: TextBody missing ticket id", kind, loc)
			}
			// HTML body must declare the locale on <html lang="..">
			if !strings.Contains(out.HTMLBody, `lang="`+loc+`"`) {
				t.Errorf("%s/%s: HTMLBody missing lang attribute", kind, loc)
			}
		}
	}
}

func TestRender_HebrewIsRTL(t *testing.T) {
	r, _ := New()
	for _, kind := range []string{TemplateKindTicket, TemplateKindInvitation} {
		out, err := r.Render(kind, "he", Data{
			TicketID: "t", EventName: "Concert", RecipientEmail: "a@b.c",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.HTMLBody, `dir="rtl"`) {
			t.Errorf("%s/he: expected dir=\"rtl\" in HTML body", kind)
		}
	}
}

func TestRender_HTMLEscapingAppliesToData(t *testing.T) {
	r, _ := New()
	out, err := r.Render(TemplateKindTicket, "en", Data{
		TicketID: "t1", EventName: "<script>alert(1)</script>",
		RecipientEmail: "x@y.z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTMLBody, "<script>alert(1)</script>") {
		t.Errorf("HTMLBody not escaped: %q", out.HTMLBody)
	}
	if !strings.Contains(out.HTMLBody, "&lt;script&gt;") {
		t.Errorf("HTMLBody missing escaped form: %q", out.HTMLBody)
	}
	// Text body intentionally NOT escaped — it stays literal for the
	// plain-text MIME part.
	if !strings.Contains(out.TextBody, "<script>alert(1)</script>") {
		t.Errorf("TextBody should preserve literal text: %q", out.TextBody)
	}
}

func TestRender_UnknownKindErrors(t *testing.T) {
	r, _ := New()
	_, err := r.Render("nope", "en", Data{TicketID: "t", EventName: "E", RecipientEmail: "x"})
	if err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestRender_OptionalFieldsOmitted(t *testing.T) {
	r, _ := New()
	out, err := r.Render(TemplateKindTicket, "en", Data{
		TicketID: "id-1", EventName: "Show", RecipientEmail: "x@y.z",
	})
	if err != nil {
		t.Fatal(err)
	}
	// With no HolderName the greeting must NOT contain a stray dangling
	// name space — the {{with}} guard suppresses the leading space.
	if strings.Contains(out.TextBody, "Hello ,") {
		t.Errorf("greeting did not collapse empty name: %q", out.TextBody)
	}
	// Optional rows should be absent when their inputs are empty.
	if strings.Contains(out.HTMLBody, "Session:") || strings.Contains(out.HTMLBody, "Venue:") {
		t.Errorf("optional rows leaked when inputs empty: %q", out.HTMLBody)
	}
}

func TestRender_LocaleFallbackProducesEnglish(t *testing.T) {
	r, _ := New()
	out, err := r.Render(TemplateKindTicket, "klingon", Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.HTMLBody, `lang="en"`) {
		t.Errorf("fallback did not produce English: %q", out.HTMLBody)
	}
}

// ──────────────────────────────────────────────────────────────────────────────
// Feature #290 (T-3) Branding hooks on ticket emails
// ──────────────────────────────────────────────────────────────────────────────

func TestRender_Branding_HeaderUsesOrgFields(t *testing.T) {
	r, _ := New()
	data := Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
		Branding: Branding{
			OrgName:    "Globe Theatre",
			WebsiteURL: "https://globe.example.com",
			LogoURL:    "https://media.example.com/o/abc/logo.png?sig=xyz",
			LogoAlt:    "Globe Theatre",
			LegalName:  "Globe Theatre Ltd",
		},
	}
	for _, kind := range []string{TemplateKindTicket, TemplateKindInvitation} {
		for _, loc := range SupportedLocales {
			out, err := r.Render(kind, loc, data)
			if err != nil {
				t.Fatalf("%s/%s: %v", kind, loc, err)
			}
			if !strings.Contains(out.HTMLBody, "Globe Theatre") {
				t.Errorf("%s/%s: header missing OrgName", kind, loc)
			}
			if !strings.Contains(out.HTMLBody, "https://globe.example.com") {
				t.Errorf("%s/%s: header missing WebsiteURL", kind, loc)
			}
			if !strings.Contains(out.HTMLBody, `src="https://media.example.com/o/abc/logo.png?sig=xyz"`) {
				t.Errorf("%s/%s: header missing logo <img src>", kind, loc)
			}
			if !strings.Contains(out.TextBody, "Globe Theatre") {
				t.Errorf("%s/%s: text body missing OrgName", kind, loc)
			}
		}
	}
}

func TestRender_Branding_FooterCarriesLegalIdentification(t *testing.T) {
	r, _ := New()
	data := Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
		Branding: Branding{
			OrgName:                "Globe Theatre",
			LogoURL:                PlatformLogoURL,
			LogoAlt:                "Globe Theatre",
			LegalName:              "Globe Theatre Ltd",
			LegalAddressLine1:      "21 New Globe Walk",
			LegalAddressLine2:      "Suite 4",
			LegalAddressPostalCode: "SE1 9DT",
			LegalAddressCity:       "London",
			LegalAddressCountry:    "GB",
			ContactEmail:           "hello@globe.example.com",
		},
	}
	for _, kind := range []string{TemplateKindTicket, TemplateKindInvitation} {
		for _, loc := range SupportedLocales {
			out, err := r.Render(kind, loc, data)
			if err != nil {
				t.Fatalf("%s/%s: %v", kind, loc, err)
			}
			for _, want := range []string{
				"Globe Theatre Ltd",
				"21 New Globe Walk",
				"Suite 4",
				"SE1 9DT",
				"London",
				"GB",
				"hello@globe.example.com",
			} {
				if !strings.Contains(out.HTMLBody, want) {
					t.Errorf("%s/%s: footer HTML missing %q", kind, loc, want)
				}
				if !strings.Contains(out.TextBody, want) {
					t.Errorf("%s/%s: footer text missing %q", kind, loc, want)
				}
			}
		}
	}
}

func TestRender_Branding_PlatformFallbackLogo(t *testing.T) {
	r, _ := New()
	// When the org has no logo_media_id the worker substitutes the platform
	// logo URL, which is EMPTY on purpose (there is no hosted platform logo; a
	// placeholder address made Gmail show a broken picture). The header then
	// carries the organization's name instead of an <img>.
	out, err := r.Render(TemplateKindTicket, "en", Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
		Branding: Branding{
			OrgName:      PlatformOrgName,
			LogoURL:      PlatformLogoURL,
			LegalName:    PlatformLegalName,
			ContactEmail: PlatformContactEmail,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if PlatformLogoURL != "" {
		t.Errorf("PlatformLogoURL = %q, want empty: no placeholder address may reach a buyer's inbox", PlatformLogoURL)
	}
	if strings.Contains(out.HTMLBody, "<img") {
		t.Errorf("an e-mail without a logo must not carry an <img>: %q", out.HTMLBody)
	}
	if !strings.Contains(out.HTMLBody, ">"+PlatformOrgName+"</td>") {
		t.Errorf("header missing the organization name in place of the logo: %q", out.HTMLBody)
	}
	if !strings.Contains(out.HTMLBody, PlatformLegalName) {
		t.Errorf("footer missing platform legal name: %q", out.HTMLBody)
	}
}

func TestRender_Branding_LogoOmittedWhenURLEmpty(t *testing.T) {
	// Defensive: when LogoURL is empty (worker bug — should never happen
	// in production) the <img> tag is suppressed by the {{with}} guard
	// rather than emitting src="".
	r, _ := New()
	out, err := r.Render(TemplateKindTicket, "en", Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
		Branding: Branding{OrgName: "X", LegalName: "X Ltd"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTMLBody, `src=""`) {
		t.Errorf("emitted empty <img src=''>: %q", out.HTMLBody)
	}
}

func TestRender_Branding_OptionalFooterFieldsOmitted(t *testing.T) {
	// When only LegalName is set, the address lines and contact email
	// must not leak as empty lines or dangling labels.
	r, _ := New()
	out, err := r.Render(TemplateKindTicket, "en", Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
		Branding: Branding{
			OrgName:   PlatformOrgName,
			LogoURL:   PlatformLogoURL,
			LegalName: "Solo Ltd",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTMLBody, "Contact:") {
		t.Errorf("HTML leaked Contact label with no email: %q", out.HTMLBody)
	}
	if strings.Contains(out.TextBody, "Contact:") {
		t.Errorf("text leaked Contact label with no email: %q", out.TextBody)
	}
}

func TestRender_Branding_HTMLEscapingAppliesToFooter(t *testing.T) {
	// Legal-name and address fields are user-controlled; they must be
	// auto-escaped in the HTML body.
	r, _ := New()
	out, err := r.Render(TemplateKindTicket, "en", Data{
		TicketID: "id", EventName: "E", RecipientEmail: "x@y.z",
		Branding: Branding{
			OrgName:           PlatformOrgName,
			LogoURL:           PlatformLogoURL,
			LegalName:         "<script>x</script>",
			LegalAddressLine1: "Evil & Co.",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.HTMLBody, "<script>x</script>") {
		t.Errorf("LegalName not escaped: %q", out.HTMLBody)
	}
	if !strings.Contains(out.HTMLBody, "Evil &amp; Co.") {
		t.Errorf("LegalAddressLine1 not HTML-escaped: %q", out.HTMLBody)
	}
}

// TestRender_RussianAndCzechMarkers guards the feature #565 locale launch:
// every supported locale must render without error and the cs/ru bodies
// must actually contain localized text (not a silent English fallback) and
// escape HTML in the event name like every other locale.
func TestRender_RussianAndCzechMarkers(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		locale       string
		htmlLangAttr string
		ticketMarker string
		inviteMarker string
	}{
		{locale: "ru", htmlLangAttr: `lang="ru"`, ticketMarker: "Спасибо за покупку", inviteMarker: "Вы приглашены!"},
		{locale: "cs", htmlLangAttr: `lang="cs"`, ticketMarker: "Děkujeme za nákup", inviteMarker: "Jste pozváni!"},
		// French, added for the first French-market organizer (2026-10-01).
		{locale: "fr", htmlLangAttr: `lang="fr"`, ticketMarker: "Merci pour votre achat", inviteMarker: "Vous êtes invité(e) !"},
	}
	data := Data{
		TicketID:       "11111111-2222-3333-4444-555555555555",
		RecipientEmail: "fan@example.com",
		HolderName:     "<b>Lena</b>",
		EventName:      "Symphonic Night <script>alert(1)</script>",
		SessionStart:   "2026-10-01 20:00 (Europe/Prague)",
		VenueName:      "Forum Karlín",
		TierName:       "VIP",
		Branding: Branding{
			OrgName:      PlatformOrgName,
			LogoURL:      PlatformLogoURL,
			LogoAlt:      PlatformOrgName,
			LegalName:    PlatformLegalName,
			ContactEmail: PlatformContactEmail,
		},
	}
	for _, tc := range cases {
		t.Run(tc.locale, func(t *testing.T) {
			ticketOut, err := r.Render(TemplateKindTicket, tc.locale, data)
			if err != nil {
				t.Fatalf("Render(ticket,%s): %v", tc.locale, err)
			}
			if ticketOut.Subject == "" {
				t.Errorf("ticket/%s: empty subject", tc.locale)
			}
			if !strings.Contains(ticketOut.HTMLBody, tc.htmlLangAttr) {
				t.Errorf("ticket/%s: HTMLBody missing %s", tc.locale, tc.htmlLangAttr)
			}
			if !strings.Contains(ticketOut.HTMLBody, tc.ticketMarker) {
				t.Errorf("ticket/%s: HTMLBody missing localized marker %q:\n%s",
					tc.locale, tc.ticketMarker, ticketOut.HTMLBody)
			}
			if !strings.Contains(ticketOut.HTMLBody, "&lt;script&gt;") {
				t.Errorf("ticket/%s: HTMLBody did not escape event name: %q", tc.locale, ticketOut.HTMLBody)
			}
			if strings.Contains(ticketOut.HTMLBody, "<script>alert(1)</script>") {
				t.Errorf("ticket/%s: HTMLBody leaked unescaped script tag", tc.locale)
			}

			inviteOut, err := r.Render(TemplateKindInvitation, tc.locale, data)
			if err != nil {
				t.Fatalf("Render(invitation,%s): %v", tc.locale, err)
			}
			if inviteOut.Subject == "" {
				t.Errorf("invitation/%s: empty subject", tc.locale)
			}
			if !strings.Contains(inviteOut.HTMLBody, tc.htmlLangAttr) {
				t.Errorf("invitation/%s: HTMLBody missing %s", tc.locale, tc.htmlLangAttr)
			}
			if !strings.Contains(inviteOut.HTMLBody, tc.inviteMarker) {
				t.Errorf("invitation/%s: HTMLBody missing localized marker %q:\n%s",
					tc.locale, tc.inviteMarker, inviteOut.HTMLBody)
			}
			if !strings.Contains(inviteOut.HTMLBody, "&lt;script&gt;") {
				t.Errorf("invitation/%s: HTMLBody did not escape event name: %q", tc.locale, inviteOut.HTMLBody)
			}
		})
	}
}

// TestResolveLocale_LocaleTagVariantsNormalizeToCsRu covers the exact
// BCP-47 tags a real browser/widget sends: region-qualified tags must
// resolve to the base language, and Ukrainian/Belarusian — which share a
// script and some vocabulary with Russian but are distinct languages —
// must NOT silently be treated as Russian; they fall back to English like
// any other unsupported locale.
func TestResolveLocale_LocaleTagVariantsNormalizeToCsRu(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in   string
		want string
	}{
		{"ru-RU", "ru"},
		{"RU", "ru"},
		{"cs-CZ", "cs"},
		{"CS", "cs"},
		{"fr-FR", "fr"},
		{"FR", "fr"},
		{"uk", "uk"},             // Ukrainian has its own templates since L-4, never Russian
		{"uk-UA", "uk"},          // Ukrainian has its own templates since L-4, never Russian
		{"be", DefaultLocale},    // Belarusian must not map to Russian
		{"be-BY", DefaultLocale}, // Belarusian must not map to Russian
	}
	for _, kind := range []string{TemplateKindTicket, TemplateKindInvitation} {
		for _, tc := range cases {
			got := r.ResolveLocale(kind, tc.in)
			if got != tc.want {
				t.Errorf("%s: ResolveLocale(%q)=%q want %q", kind, tc.in, got, tc.want)
			}
		}
	}
}

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"":          "",
		"en":        "en",
		"EN":        "en",
		"  En  ":    "en",
		"en-US":     "en",
		"zh-Hant":   "zh",
		"HE":        "he",
		"de-DE-x-y": "de",
		"ru-RU":     "ru",
		"RU":        "ru",
		"cs-CZ":     "cs",
		"fr-FR":     "fr",
		"uk-UA":     "uk",
		"be-BY":     "be",
	}
	for in, want := range cases {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q)=%q want %q", in, got, want)
		}
	}
}
