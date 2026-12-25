package salesnotify

import (
	"fmt"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/attribution"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/opsalert"
)

// Buyer is who bought, as the order recorded it. Organizers see it in their
// own group so they can reach the buyer (owner decision 2026-09-25); any
// field may be empty.
type Buyer struct {
	Name  string
	Email string
	Phone string
}

// Staff is the member of the organization (or the API key) behind a staff
// invitation: who issued it and who cancelled it (spec 46 section 3.7). Role
// is Owner, Manager, Platform operator or API key, Email the person's address
// and Label the name of an API key. The zero value means "not an invitation".
type Staff struct {
	Role  string
	Email string
	Label string
}

// IsZero reports whether nothing is known about the person.
func (s Staff) IsZero() bool { return s.Role == "" && s.Email == "" && s.Label == "" }

// Sale is one paid order, as the notification shows it.
type Sale struct {
	Cart        ShopOrder
	OrgID       string
	OrgName     string
	EventName   string
	VenueName   string
	StartAt     time.Time
	TimeZone    string
	OrderNumber int64
	Source      string
	ChannelName string
	Currency    string
	Total       int64
	PromoCode   string
	Categories  []CategoryCount
	Buyer       Buyer
	// IssuedBy is set only for a staff invitation (orders.issued_via).
	IssuedBy Staff
	// IsTest marks an order of a test sales channel: the message says so.
	IsTest bool
	// Attribution is orders.attribution; HasSalesLink and SalesLink (the
	// link's label, else its code) come from orders.sales_link_id.
	Attribution  attribution.Attribution
	HasSalesLink bool
	SalesLink    string
	// AdNames maps Meta campaign and ad ids to their names, as far as known.
	AdNames map[string]string
}

// CategoryCount is how many units of one category an order bought.
type CategoryCount struct {
	Name  string `json:"name"`
	Count int    `json:"n"`
}

// Tickets is the number of units in the order.
func (s Sale) Tickets() int {
	n := 0
	for _, c := range s.Categories {
		n += c.Count
	}
	return n
}

// Refund is one refunded or cancelled ticket.
type Refund struct {
	OrgID        string
	OrgName      string
	EventName    string
	VenueName    string
	StartAt      time.Time
	TimeZone     string
	OrderNumber  int64 // 0 = unknown
	TicketNumber int64
	Currency     string
	Amount       int64 // 0 = cancelled without money back
	Buyer        Buyer
	// CancelledBy is set only for a ticket of a staff invitation that a
	// member of the organization (or an API key) cancelled.
	CancelledBy Staff
	// IsTest marks a ticket of a test-channel order: the message says so.
	IsTest bool
}

// sourceLabel names where the sale came from.
func sourceLabel(source string) string {
	switch source {
	case "bil24_gateway":
		return "website"
	case "public_feed", "checkout_api":
		return "widget"
	case "complimentary":
		return "invitation"
	case "legacy_import":
		return "Bil24, before the platform"
	default:
		return source
	}
}

// humanTimeLayout is how a session start reads in a chat message.
const humanTimeLayout = "Mon 02 Jan 2006, 15:04"

// sessionTime renders the session start in the venue's own zone, the way
// the buyer's ticket shows it; an unknown zone falls back to UTC, labelled.
func sessionTime(t time.Time, tz string) string {
	if tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			// allow:timeformat: human-readable Telegram text, not a wire timestamp
			return t.In(loc).Format(humanTimeLayout)
		}
	}
	// allow:timeformat: human-readable Telegram text, not a wire timestamp
	return t.UTC().Format(humanTimeLayout) + " UTC"
}

func esc(s string) string { return opsalert.EscapeHTML(s) }

func money(amount int64, currency string) string {
	return opsalert.FormatMinorUnits(amount, strings.TrimSpace(currency))
}

// writeEvent renders the event block: name, then when and where on lines
// of their own.
func writeEvent(b *strings.Builder, name string, start time.Time, tz, venue string) {
	fmt.Fprintf(b, "<b>%s</b>\n", esc(name))
	fmt.Fprintf(b, "📅 %s\n", esc(sessionTime(start, tz)))
	if venue != "" {
		fmt.Fprintf(b, "📍 %s\n", esc(venue))
	}
}

// writeBuyer renders the buyer block, preceded by a blank line; nothing when
// the order recorded no contact at all.
func writeBuyer(b *strings.Builder, buyer Buyer) {
	if buyer.Name == "" && buyer.Email == "" && buyer.Phone == "" {
		return
	}
	b.WriteString("\n")
	if buyer.Name != "" {
		fmt.Fprintf(b, "\n👤 %s", esc(buyer.Name))
	}
	if buyer.Email != "" {
		fmt.Fprintf(b, "\n✉️ %s", esc(buyer.Email))
	}
	if buyer.Phone != "" {
		fmt.Fprintf(b, "\n📞 %s", esc(buyer.Phone))
	}
}

// writeStaff renders the "who did it" line of a staff invitation, preceded by
// a blank line; nothing when the person is unknown. verb is "Issued by" or
// "Cancelled by".
func writeStaff(b *strings.Builder, verb string, st Staff) {
	if st.IsZero() {
		return
	}
	who := st.Email
	if who == "" {
		who = st.Label
	}
	fmt.Fprintf(b, "\n\n🙋 %s: ", verb)
	switch {
	case st.Role != "" && who != "":
		fmt.Fprintf(b, "%s · %s", esc(st.Role), esc(who))
	case st.Role != "":
		b.WriteString(esc(st.Role))
	default:
		b.WriteString(esc(who))
	}
}

// EventsBotFooter is the line that points an organizer at the Telegram
// event-center bot (spec 28 §10 step 7): one tap from a sale to creating or
// editing an event. username is the bot's @-name without the "@".
func EventsBotFooter(username string) string {
	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	if username == "" {
		return ""
	}
	return fmt.Sprintf(`🤖 <a href="https://t.me/%s">@%s</a> — create and edit your events from Telegram`, esc(username), esc(username))
}

// testPrefix marks the message of a test-channel order: such an order is not
// a real sale and must never be taken for one.
func testPrefix(isTest bool) string {
	if isTest {
		return "<b>TEST</b> · "
	}
	return ""
}

// FormatSale renders one sale.
func FormatSale(s Sale) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🎟 %s<b>New sale</b> — %s\n\n", testPrefix(s.IsTest), esc(s.OrgName))
	writeEvent(&b, s.EventName, s.StartAt, s.TimeZone, s.VenueName)
	src := sourceLabel(s.Source)
	if s.ChannelName != "" {
		src += " (" + s.ChannelName + ")"
	}
	fmt.Fprintf(&b, "\n🧾 Order #%d · %s\n", s.OrderNumber, esc(src))
	// A staff invitation was not bought from anywhere.
	if s.Source != "complimentary" {
		fmt.Fprintf(&b, "📣 Source: %s\n", esc(sourceText(s)))
	}
	if len(s.Categories) == 0 {
		fmt.Fprintf(&b, "🎫 %d ticket(s)\n", s.Tickets())
	}
	for _, c := range s.Categories {
		fmt.Fprintf(&b, "🎫 %d × %s\n", c.Count, esc(c.Name))
	}
	if s.PromoCode != "" {
		fmt.Fprintf(&b, "🏷 Promo code: <code>%s</code>\n", esc(s.PromoCode))
	}
	total := s.Total
	if s.Cart.Order.PickupSessionID != nil {
		fmt.Fprintf(&b, "Tickets: %s\nProducts: %s\n", esc(money(s.Total, s.Currency)), esc(money(s.Cart.Order.Total, s.Currency)))
		total += s.Cart.Order.Total
	}
	fmt.Fprintf(&b, "💰 Total: <b>%s</b>", esc(money(total, s.Currency)))
	writeBuyer(&b, s.Buyer)
	writeStaff(&b, "Issued by", s.IssuedBy)
	if len(s.Cart.Items) > 0 {
		if s.Cart.Order.PickupSessionID != nil {
			fmt.Fprintf(&b, "\n%s · №%d", pickupHeading(s.Cart), s.Cart.Order.Number)
		}
		const prefix = "\n+ товар: "
		used := len([]rune(b.String() + prefix))
		b.WriteString(prefix)
		b.WriteString(strings.Join(shopItemLines(s.Cart.Locale, s.Cart.Items, used), ", "))
	}
	return b.String()
}

// FormatRefund renders one refunded ticket; one cancelled without money
// back says so instead of showing a zero amount.
func FormatRefund(r Refund) string {
	var b strings.Builder
	title := "Refund"
	if r.Amount == 0 {
		title = "Ticket cancelled"
	}
	fmt.Fprintf(&b, "↩️ %s<b>%s</b> — %s\n\n", testPrefix(r.IsTest), title, esc(r.OrgName))
	writeEvent(&b, r.EventName, r.StartAt, r.TimeZone, r.VenueName)
	if r.OrderNumber != 0 {
		fmt.Fprintf(&b, "\n🧾 Order #%d · ticket #%d\n", r.OrderNumber, r.TicketNumber)
	} else {
		fmt.Fprintf(&b, "\n🧾 Ticket #%d\n", r.TicketNumber)
	}
	if r.Amount == 0 {
		b.WriteString("💸 No money returned")
	} else {
		fmt.Fprintf(&b, "💸 Refunded: <b>%s</b>", esc(money(r.Amount, r.Currency)))
	}
	writeBuyer(&b, r.Buyer)
	writeStaff(&b, "Cancelled by", r.CancelledBy)
	return b.String()
}

// FormatScanException renders the notice that a platform superadmin allowed
// one refund of a ticket that was already scanned. No buyer data.
func FormatScanException(r Refund, note, expiresAt string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⚠️ <b>Refund of a used ticket allowed by the platform operator</b> - %s\n\n", esc(r.OrgName))
	writeEvent(&b, r.EventName, r.StartAt, r.TimeZone, r.VenueName)
	if r.OrderNumber != 0 {
		fmt.Fprintf(&b, "\n🧾 Order #%d · ticket #%d\n", r.OrderNumber, r.TicketNumber)
	} else {
		fmt.Fprintf(&b, "\n🧾 Ticket #%d\n", r.TicketNumber)
	}
	if note != "" {
		if r := []rune(note); len(r) > 500 {
			note = string(r[:500]) + "…"
		}
		fmt.Fprintf(&b, "📝 Note: %s\n", esc(note))
	}
	if t, err := time.Parse(time.RFC3339, expiresAt); err == nil {
		// In the venue's zone (Madrid when it has none), never in UTC.
		zone := r.TimeZone
		loc, lerr := time.LoadLocation(zone)
		if zone == "" || lerr != nil {
			zone = "Europe/Madrid"
			loc, lerr = time.LoadLocation(zone)
		}
		if lerr == nil {
			fmt.Fprintf(&b, "⏳ Valid for one refund until %s (%s)\n", t.In(loc).Format("2006-01-02 15:04"), zone) // allow:timeformat
		}
	}
	b.WriteString("Nothing has been refunded yet.")
	return b.String()
}

// FormatRefundBlocked renders the alert for a refund refused because the
// ticket was already scanned at the gate. No buyer data: it is a security
// notice about who tried, not a sale.
func FormatRefundBlocked(r Refund, actor string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⛔ <b>Refund blocked - the ticket was already used</b> - %s\n\n", esc(r.OrgName))
	writeEvent(&b, r.EventName, r.StartAt, r.TimeZone, r.VenueName)
	if r.OrderNumber != 0 {
		fmt.Fprintf(&b, "\n🧾 Order #%d · ticket #%d\n", r.OrderNumber, r.TicketNumber)
	} else {
		fmt.Fprintf(&b, "\n🧾 Ticket #%d\n", r.TicketNumber)
	}
	if actor != "" {
		fmt.Fprintf(&b, "👤 Tried by: %s\n", esc(actor))
	}
	b.WriteString("Nothing was refunded and the ticket is unchanged.")
	return b.String()
}
