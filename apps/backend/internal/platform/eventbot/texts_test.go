package eventbot

import (
	"strings"
	"testing"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/i18n"
)

// Every bot.* key must resolve in every supported catalog: a missing
// translation would otherwise reach an organizer as a raw key name.
func TestEventBot_LocaleBundleHasEveryKey(t *testing.T) {
	t.Parallel()
	bundle, err := i18n.NewBundle()
	if err != nil {
		t.Fatalf("i18n.NewBundle: %v", err)
	}
	texts := NewTexts(bundle)
	// One bag of template values covers every templated key: a field a
	// message does not use is harmless, a missing one renders "<no value>".
	seed := map[string]any{
		"Org": "Org", "Role": "owner", "Page": 1, "Pages": 1, "Name": "N", "Status": "S", "Email": "a@b.c", "Marks": "",
		"When": "w", "Venue": "v", "Sold": 1, "Total": 2, "Available": 1, "Held": 0, "Money": "m",
		"Paid": "1 EUR", "Orders": 1, "Value": "x", "Label": "L", "Currency": "EUR", "N": 1, "Title": "t", "W": 1080, "H": 1350,
		"Reason": "r", "City": "c", "Capacity": 80, "Date": "d", "List": "l", "Price": "p",
		"Schedule": "", "Age": "18+", "Promoter": "", "Poster": "", "Published": "", "Link": "", "Google": "", "Dist": "1", "Other": "o", "OtherKm": "1",
		"Warnings": "", "URL": "u", "State": "s", "Text": "tx", "Until": "d", "Limit": "5", "Raw": "r", "Tickets": "t", "Letter": "l", "TicketRule": "tr", "Issued": 2, "Cancelled": 1, "Active": 1, "Min": "01.01.2026", "Max": "02.01.2026",
		"Old": "o", "New": "n", "Contact": "c", "Letters": "", "Time": "19:30", "Now": "now", "Hours": 1, "Start": "19:30", "SalesEnd": "21:00", "Doors": "19:00", "Word": "CANCEL", "Subject": "s", "Zone": "Europe/Madrid",
		"Until6": "d", "Android": "a", "IOS": "i",
		"Message": "m", "Missing": "mi", "Pct": 40, "Links": "l", "Url": "https://x.test/a",
		// the Links and QR dialog (ql_keys.go)
		"Target": "t", "Place": "p", "Scans": 3, "Week": 2, "Today": 1, "Where": "w",
		// the page statistics line (page_stats.go)
		"Views": 12, "Days": 30, "Suspect": 2,
		// the event-center screens (ec_keys.go)
		"Filter": "f", "Search": "s", "Legend": "lg", "Query": "q", "Q": "q", "Count": 1, "Example": "e", "Amount": "1 EUR", "Net": "1 EUR", "Used": 1,
		"Code": "C", "Discount": "1 EUR", "Closed": "", "Places": 5, "Revenue": "1 EUR", "Transferred": 1, "Pending": "1 EUR",
		"Unavailable": 1, "Scope": "sc", "Charge": "1 EUR", "RefundCount": 1, "Refunded": "1 EUR", "External": "1 EUR",
		"PendingOrders": 1, "Rows": 3, "What": "w", "Bot": "@Bot",
		// the seating plan intake (plan_intake.go)
		"Sections": 2, "Note": "n",
		// categories per date (wizard_date_tickets.go)
		"Prev": "15.12.2026 20:00", "Plan": "P", "Extra": 1,
		// the orders screens (ord_keys.go)
		"Tab": "t", "Num": 1000000500, "Chip": "c", "Contacts": "", "Tier": "t", "Seat": "", "Entered": "", "Channel": "ch", "Provider": "stripe", "Msg": "m",
		// the goods of an order card (order_goods.go)
		"Qty": 2, "Goods": "1 EUR",
		// the invitations screens (invite_keys.go)
		"Order": "№1", "Gate": "2", "Ticket": "№1", "Next": "", "Chars": 1000, "Left": 2, "Sent": 3, "Got": 1, "Guests": "g", "Guest": "g", "Event": "e", "By": "b", "Mail": "ml", "Line": 2, "Done": 1, "Why": "w",
		// the Materials screens (materials_keys.go)
		"Caption": "c", "Seller": "s", "Lat": "50.075500", "Lon": "14.437800",
		// the seat layout screens (seat_layout_keys.go)
		"Seats": 3, "Share": 40, "Changed": 2, "Same": 1, "Cats": 3, "Top": "1 EUR", "Bottom": "1 EUR",
		// a hall plan sent from the wizard (plan_upload.go)
		"Element": "e",
		// the smart price screen (smart_price.go)
		"Step": 1, "Steps": 4, "Every": 30, "Cap": 50, "Rule": "r",
		// the sales state of a session (sessions_sales_state.go)
		"Free": 4, "Sites": 1, "Attempts": 2,
		// the Refer a friend screens (referral_dialog.go)
		"Friend": "№1", "Referrer": "№2", "Cashback": 20, "Codes": 3, "Friends": 2, "CashbackCount": 1,
		// the Disputes screens (disputes_keys.go)
		"Size": "12 KB", "Tag": " (t)",
		// the Shop screens (shop_keys.go)
		"ToShip": 3, "Review": "1", "Unpaid": 2, "Country": "ES", "Domain": "shop.example.test", "ReasonLine": "", "Seconds": 60, "Who": "who",
		// the help of a screen (screen_help.go)
		"Screen": "s", "Path": "p",
		// the funnel screens (funnel_screens.go)
		"From": "01.11.2026", "To": "30.11.2026", "Lost": 60, "Ad": 1, "Meta": 2, "Failed": "0",
		// the ad account screens (ads_screens.go)
		"Since": "s", "Account": "a", "Previous": "p", "Running": 1, "Paused": 2, "Tagged": 1, "Untagged": 2, "Campaign": "c", "Campaigns": 3, "Current": "c",
		// the translations screens (translations.go)
		"Lang": "Deutsch", "Langs": "Deutsch, English",
	}
	for _, loc := range SupportedLocales {
		for _, key := range MessageKeys {
			got := texts.T(loc, key, seed)
			if got == "" || got == key {
				t.Errorf("%s: key %q resolved to %q", loc, key, got)
			}
			if strings.Contains(got, "<no value>") {
				t.Errorf("%s: key %q rendered a missing template value: %q", loc, key, got)
			}
		}
	}
	// ru is really Russian, not a copy of en.
	if texts.T("ru", "bot.btn_events", nil) == texts.T("en", "bot.btn_events", nil) {
		t.Errorf("ru catalog should differ from en for bot.btn_events")
	}
	// An unsupported locale falls back to English, never to the key.
	if got := texts.T("he", "bot.btn_events", nil); got != texts.T("en", "bot.btn_events", nil) {
		t.Errorf("he should fall back to en, got %q", got)
	}
}

func TestEventBot_TextsWithoutBundleRenderKeys(t *testing.T) {
	t.Parallel()
	var nilTexts *Texts
	if got := nilTexts.T("en", "bot.help", nil); got != "bot.help" {
		t.Errorf("nil Texts should render the key, got %q", got)
	}
	if got := NewTexts(nil).T("en", "bot.help", nil); got != "bot.help" {
		t.Errorf("Texts without bundle should render the key, got %q", got)
	}
}

func TestEventBot_NormalizeLocale(t *testing.T) {
	t.Parallel()
	cases := map[string]string{"": "en", "en": "en", "en-US": "en", "ru": "ru", "RU": "ru", "ru-RU": "ru", "ru_RU": "ru", "es": "es", "es-ES": "es", "ES": "es", "es_MX": "es", "cs": "en", "he": "en", "xx": "en"}
	for in, want := range cases {
		if got := NormalizeLocale(in); got != want {
			t.Errorf("NormalizeLocale(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestEventBot_EscAndEmail(t *testing.T) {
	t.Parallel()
	if got := Esc(`<b>&"`); got != "&lt;b&gt;&amp;&#34;" {
		t.Errorf("Esc = %q", got)
	}
	for in, want := range map[string]bool{
		"name@company.com": true, "NAME@Company.CO": true, "no-at.com": false, "@x.com": false,
		"a@b": false, "a b@c.com": false, "": false,
	} {
		if got := looksLikeEmail(in); got != want {
			t.Errorf("looksLikeEmail(%q) = %v; want %v", in, got, want)
		}
	}
}
