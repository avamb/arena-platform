package templates

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
)

// unsubscribeNotes is the sentence pair every buyer letter ends with
// (owner decision 2026-10-15, task U-2). Brevo's relay adds a
// List-Unsubscribe header to the letters and arena cannot remove it, so the
// footer says in plain words what pressing "Unsubscribe" does and that arena
// sends no marketing mail without consent. The table is the single source of
// truth for the wording: a locale or a kind that drifts from it fails below.
// The note is plain text, never a link.
var unsubscribeNotes = map[string]string{
	"en": "If you click “Unsubscribe”, the letters with your tickets and the important letters about your order will no longer reach you. We do not send marketing mailings without your consent.",
	"ru": "Если вы нажмёте «Отписаться», письма с билетами и важные письма о вашем заказе к вам больше не придут. Рекламных рассылок без вашего согласия мы не отправляем.",
	"es": "Si pulsas «Cancelar suscripción», dejarás de recibir los correos con tus entradas y los correos importantes sobre tu pedido. No enviamos correos publicitarios sin tu consentimiento.",
	"cs": "Pokud kliknete na „Odhlásit odběr“, přestanou vám chodit e-maily s vašimi vstupenkami i důležité e-maily o vaší objednávce. Reklamní e-maily bez vašeho souhlasu neposíláme.",
	"de": "Wenn Sie auf „Abbestellen“ klicken, erhalten Sie keine E-Mails mit Ihren Tickets und keine wichtigen E-Mails zu Ihrer Bestellung mehr. Werbe-Mailings senden wir nicht ohne Ihre Einwilligung.",
	"fr": "Si vous cliquez sur « Se désabonner », vous ne recevrez plus les e-mails contenant vos billets ni les e-mails importants concernant votre commande. Nous n’envoyons pas de communications commerciales sans votre consentement.",
	"he": "אם תלחצו על ״ביטול הרשמה״, לא תקבלו יותר את המיילים עם הכרטיסים שלכם ואת המיילים החשובים על ההזמנה שלכם. אנחנו לא שולחים דיוורים שיווקיים ללא הסכמתכם.",
	"et": "Kui vajutate „Tellimus lõpetada“, ei jõua teieni enam piletitega kirjad ega olulised kirjad teie tellimuse kohta. Turundusuudiskirju me ilma teie nõusolekuta ei saada.",
	"fi": "Jos napsautatte ”Peruuta tilaus”, lippunne sisältävät viestit ja tilaustanne koskevat tärkeät viestit eivät enää saavu teille. Emme lähetä markkinointiviestejä ilman suostumustanne.",
	"hu": "Ha a „Leiratkozás” gombra kattint, a jegyeit tartalmazó levelek és a rendeléséről szóló fontos levelek többé nem érkeznek meg Önhöz. Az Ön hozzájárulása nélkül nem küldünk marketinglevelet.",
	"lt": "Jei paspausite „Atsisakyti prenumeratos“, laiškai su Jūsų bilietais ir svarbūs laiškai apie Jūsų užsakymą Jūsų nebepasieks. Rinkodaros laiškų be Jūsų sutikimo nesiunčiame.",
	"lv": "Ja noklikšķināsiet uz “Atteikties no abonēšanas”, jūs vairs nesaņemsiet e-pastus ar biļetēm un svarīgus e-pastus par pasūtījumu. Mēs nesūtām mārketinga ziņojumus bez jūsu piekrišanas.",
	"pl": "Jeśli klikną Państwo „Wypisz się”, wiadomości z biletami oraz ważne wiadomości o zamówieniu przestaną do Państwa docierać. Nie wysyłamy wiadomości marketingowych bez Państwa zgody.",
	"uk": "Якщо Ви натиснете «Відписатися», листи з Вашими квитками й важливі листи про Ваше замовлення більше не надходитимуть. Маркетингових розсилок без Вашої згоди ми не надсилаємо.",
}

// shopUnsubscribeNotes is the same note for the merchandise shop's letters
// (SB-10). A shop buyer bought no ticket, so the note speaks of "letters about
// your orders" in every language, with the same meaning as the ticket note.
var shopUnsubscribeNotes = map[string]string{
	"en": "If you click “Unsubscribe”, the letters about your orders will no longer reach you. We do not send marketing mailings without your consent.",
	"ru": "Если вы нажмёте «Отписаться», письма о ваших заказах к вам больше не придут. Рекламных рассылок без вашего согласия мы не отправляем.",
	"es": "Si pulsas «Cancelar suscripción», dejarás de recibir los correos sobre tus pedidos. No enviamos correos publicitarios sin tu consentimiento.",
	"cs": "Pokud kliknete na „Odhlásit odběr“, přestanou vám chodit e-maily o vašich objednávkách. Reklamní e-maily bez vašeho souhlasu neposíláme.",
	"de": "Wenn Sie auf „Abbestellen“ klicken, erhalten Sie keine E-Mails zu Ihren Bestellungen mehr. Werbe-Mailings senden wir nicht ohne Ihre Einwilligung.",
	"fr": "Si vous cliquez sur « Se désabonner », vous ne recevrez plus les e-mails concernant vos commandes. Nous n’envoyons pas de communications commerciales sans votre consentement.",
	"he": "אם תלחצו על ״ביטול הרשמה״, לא תקבלו יותר את המיילים על ההזמנות שלכם. אנחנו לא שולחים דיוורים שיווקיים ללא הסכמתכם.",
}

// saleUnsubscribeNotes is the note of the two "notify me when sales open"
// letters (owner decision 2026-10-31): the person has no ticket yet, and the
// note says plainly that "Unsubscribe" blocks every letter to the address for
// good, tickets included.
var saleUnsubscribeNotes = map[string]string{
	"en": "If you click «Unsubscribe», letters from us will never reach this address again, tickets included.",
	"ru": "Если вы нажмёте «Отписаться», письма от нас на этот адрес больше никогда не придут, в том числе билеты.",
	"es": "Si pulsas «Cancelar suscripción», nuestros correos no volverán a llegar nunca a esta dirección, tampoco las entradas.",
	"cs": "Pokud kliknete na „Odhlásit odběr“, e-maily od nás už na tuto adresu nikdy nepřijdou, ani vstupenky.",
	"de": "Wenn Sie auf „Abbestellen“ klicken, erreichen Sie unsere E-Mails an diese Adresse nie wieder, auch keine Tickets.",
	"fr": "Si vous cliquez sur « Se désabonner », nos e-mails n’arriveront plus jamais à cette adresse, billets compris.",
	"he": "אם תלחצו על ״ביטול הרשמה״, המיילים שלנו לא יגיעו יותר לעולם לכתובת הזאת, גם לא כרטיסים.",
	"et": "Kui vajutate «Tellimus lõpetada», ei jõua meie kirjad sellele aadressile enam kunagi, ka piletid mitte.",
	"fi": "Jos napsautatte ”Peruuta tilaus”, viestimme eivät enää koskaan saavu tähän osoitteeseen, eivät myöskään liput.",
	"hu": "Ha a „Leiratkozás” gombra kattint, tőlünk többé nem érkezik levél erre a címre, a jegyeket is beleértve.",
	"lt": "Jei paspausite „Atsisakyti prenumeratos“, mūsų laiškai šiuo adresu Jūsų nebepasieks niekada, įskaitant bilietus.",
	"lv": "Ja noklikšķināsiet uz «Atteikties no abonēšanas», e-pasti no mums uz šo adresi vairs nekad nenāks, arī biļetes.",
	"pl": "Jeśli klikną Państwo „Wypisz się”, nasze wiadomości nigdy więcej nie dotrą na ten adres, w tym bilety.",
	"uk": "Якщо Ви натиснете «Відписатися», наші листи більше ніколи не надходитимуть на цю адресу, зокрема й квитки.",
}

// noteFor is the note the letters of a kind end with.
func noteFor(kind, loc string) string {
	switch kind {
	case TemplateKindShopOrderReceived, TemplateKindShopOrderShipped, TemplateKindShopOrderDelivered, TemplateKindShopOrderRefunded:
		return shopUnsubscribeNotes[loc]
	case TemplateKindSaleSubscribeConfirm, TemplateKindSaleOpen, TemplateKindMarketingConfirm:
		return saleUnsubscribeNotes[loc]
	}
	return unsubscribeNotes[loc]
}

// buyerLetterKinds are the kinds a buyer receives. The two organizer letters
// (refund_blocked, refund_scan_exception) go to an organization's owners and
// carry no note.
func buyerLetterKinds() map[string]Data {
	base := Data{TicketID: "id", EventName: "E", RecipientEmail: "x@y.z"}
	return map[string]Data{
		TemplateKindTicket:                      base,
		TemplateKindInvitation:                  base,
		TemplateKindChange:                      changeTestData(),
		TemplateKindCancel:                      changeTestData(),
		TemplateKindRefund:                      refundData(),
		TemplateKindShopOrderReceived:           shopTestData(),
		TemplateKindShopOrderShipped:            shopTestData(),
		TemplateKindShopOrderDelivered:          shopTestData(),
		TemplateKindShopOrderRefunded:           shopRefundTestData(),
		TemplateKindSaleSubscribeConfirm:        {EventName: "E", RecipientEmail: "x@y.z", SaleNotice: SaleNoticeData{URL: "https://t.example/c", When: "w"}},
		TemplateKindSaleOpen:                    {EventName: "E", RecipientEmail: "x@y.z", SaleNotice: SaleNoticeData{URL: "https://t.example/b", When: "w"}},
		TemplateKindReferralCashbackSent:        referralBuyerData(),
		TemplateKindReferralCashbackUnavailable: referralBuyerData(),
		TemplateKindCheckoutReminder:            {EventName: "E", RecipientEmail: "x@y.z", CartReminder: CartReminderData{URL: "https://a.example/r", When: "w", HoldUntil: "h", Tickets: 2, Total: "1.00 EUR", OrderNumber: "7"}},
		TemplateKindMyTicketsLink:               {EventName: "E", RecipientEmail: "x@y.z", MyTickets: MyTicketsLinkData{URL: "https://a.example/t"}},
		TemplateKindMarketingConfirm:            {EventName: "E", RecipientEmail: "x@y.z", Marketing: MarketingConfirmData{ConfirmURL: "https://a.example/c", WithdrawURL: "https://a.example/w"}},
		TemplateKindLatePayment:                 {EventName: "E", RecipientEmail: "x@y.z", LatePayment: LatePaymentData{Refunding: true, Total: "1.00 EUR", OrderNumber: "7", When: "w"}},
		TemplateKindPaymentDateCancelled:        {EventName: "E", RecipientEmail: "x@y.z", LatePayment: LatePaymentData{Total: "1.00 EUR", OrderNumber: "7", When: "w"}},
	}
}

func TestBuyerLetters_EndWithTheUnsubscribeNote(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	// The shop letters are not translated into the seven locales added in
	// L-4 (they fall back to English), so the shop table has no row for them.
	if len(unsubscribeNotes) != len(SupportedLocales) || len(saleUnsubscribeNotes) != len(SupportedLocales) {
		t.Fatalf("the tables have %d and %d locales, the renderer %d", len(unsubscribeNotes), len(saleUnsubscribeNotes), len(SupportedLocales))
	}
	for _, loc := range SupportedLocales {
		if unsubscribeNotes[loc] == "" || saleUnsubscribeNotes[loc] == "" {
			t.Fatalf("no note in the tables for locale %s", loc)
		}
		if translated(r, TemplateKindShopOrderReceived, loc) && shopUnsubscribeNotes[loc] == "" {
			t.Fatalf("no shop note in the table for locale %s", loc)
		}
	}
	for kind, d := range buyerLetterKinds() {
		for _, loc := range SupportedLocales {
			// An untranslated kind is rendered in English and ends with the English note.
			noteLoc := loc
			if !translated(r, kind, loc) {
				noteLoc = "en"
			}
			note := noteFor(kind, noteLoc)
			out, err := r.Render(kind, loc, d)
			if err != nil {
				t.Fatalf("%s/%s: %v", kind, loc, err)
			}
			if got := strings.Count(out.TextBody, note); got != 1 {
				t.Errorf("%s/%s: the text part carries the note %d times, want 1", kind, loc, got)
			} else if !strings.HasSuffix(strings.TrimSpace(out.TextBody), note) {
				t.Errorf("%s/%s: the note is not the last line of the text part", kind, loc)
			}
			if got := strings.Count(out.HTMLBody, note); got != 1 {
				t.Errorf("%s/%s: the HTML part carries the note %d times, want 1", kind, loc, got)
				continue
			}
			// The last footer line: after the platform line, and no link
			// follows it (the note explains the relay's link, it is not one).
			at := strings.Index(out.HTMLBody, note)
			if i := strings.Index(out.HTMLBody, platformLineIn(kind, loc)); i < 0 || i > at {
				t.Errorf("%s/%s: the note does not come after the platform line", kind, loc)
			}
			if strings.Contains(out.HTMLBody[at:], "<a ") || strings.Contains(out.HTMLBody[at:], "href") {
				t.Errorf("%s/%s: a link follows the note", kind, loc)
			}
			if strings.Count(out.HTMLBody, "</body>") != 1 {
				t.Errorf("%s/%s: the HTML part must keep exactly one </body> (Brevo injects its pixel there)", kind, loc)
			}
		}
	}
}

// The organizer letters are not for buyers and carry no note.
func TestOrganizerLetters_HaveNoUnsubscribeNote(t *testing.T) {
	for _, kind := range []string{TemplateKindRefundBlocked, TemplateKindScanException, TemplateKindSalesAlert} {
		for _, loc := range SupportedLocales {
			raw, err := templateFS.ReadFile(kind + "." + loc + ".tmpl")
			if errors.Is(err, fs.ErrNotExist) && isSiteLocale(loc) {
				continue // organizer kinds have no file for the L-4 locales: English fallback
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), unsubscribeNotes[loc]) {
				t.Errorf("%s.%s is an organizer letter and must not carry the buyer note", kind, loc)
			}
		}
	}
}
