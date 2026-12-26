package salesnotify

// scan_notice.go — two announcements of the door-control app to the
// organization's own chats (spec 69 MA-17 and MA-18, spec 40 task V2):
//
//   - a VIP ticket was admitted (v1.ticket.scanned with first_admission): the
//     event, the date, the time, the gate, the controller, the ticket number
//     and the guest's name. One message per ticket, whatever the source (the
//     app, MACS) and however often the ticket is scanned afterwards;
//   - a ticket got in twice (v1.scanner.double_entry, written by the app's
//     record path when a record turns out not to be the first entry): both
//     entries with time, gate and controller, never a name. One message per
//     conflicting record.
//
// Both go only to subscriptions of the organization itself that hear tickets
// and have the matching switch on (on_vip_scan, on_scan_conflict, migration
// 0234) - never to the operator's chat, and never with an e-mail or a phone.
// Like every leg they only queue; the once-only claim keeps an outbox retry
// from repeating a message.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/outbox"
)

// Outbox event types of this file.
const (
	EventTicketScanned = "v1.ticket.scanned"
	// EventScanConflict: an entry of the app is not the first entry of its
	// ticket. Payload: scan_record_id (the conflicting record), ticket_id.
	EventScanConflict = "v1.scanner.double_entry"
)

// VIPEntry is the ticket behind a first admission.
type VIPEntry struct {
	OrgID        string
	OrgName      string
	EventName    string
	VenueName    string
	StartAt      time.Time
	TimeZone     string
	TicketNumber int64
	Category     string
	// VIP is tickets.vip now; a message goes out only when it is set.
	VIP        bool
	HolderName string
}

// ScanEntryInfo is one entry of a ticket, as a message shows it.
type ScanEntryInfo struct {
	At         time.Time
	Gate       string
	Controller string
}

// ScanConflict is a double entry: the conflicting record and the first
// entry of the ticket.
type ScanConflict struct {
	OrgID        string
	OrgName      string
	EventName    string
	VenueName    string
	StartAt      time.Time
	TimeZone     string
	TicketNumber int64
	First        ScanEntryInfo
	Second       ScanEntryInfo
}

// ScanStore is the extra reading the two announcements need. A Store that
// does not implement it simply never announces them.
type ScanStore interface {
	// VIPEntry reads the ticket; ErrNotFound when it does not exist.
	VIPEntry(ctx context.Context, ticketID string) (VIPEntry, error)
	// ScanConflict reads the conflicting record and the first entry of its
	// ticket; ErrNotFound when the record does not exist or is not (any
	// more) a conflict.
	ScanConflict(ctx context.Context, recordID string) (ScanConflict, error)
}

// isVIPAdmission reports whether ev is the first admission of a ticket.
func isVIPAdmission(ev outbox.Event) bool {
	return ev.EventType == EventTicketScanned && payloadBool(ev.Payload, "first_admission") &&
		payloadString(ev.Payload, "result", "admitted") == "admitted"
}

// routeOwn returns the subscriptions of the organization itself that hear
// tickets and have the switch on.
func routeOwn(subs []Subscription, orgID string, on func(Subscription) bool) []Subscription {
	var out []Subscription
	for _, s := range subs {
		if s.OrgID != "" && s.OrgID == orgID && s.Hears(KindTickets) && on(s) {
			out = append(out, s)
		}
	}
	return out
}

// handleScanNotice announces a VIP admission or a double entry.
func (d *Dispatcher) handleScanNotice(ctx context.Context, ev outbox.Event) {
	ss, ok := d.store.(ScanStore)
	if !ok {
		return
	}
	var (
		key, text, orgID string
		on               func(Subscription) bool
	)
	switch {
	case isVIPAdmission(ev):
		id := payloadString(ev.Payload, "ticket_id", ev.AggregateID)
		v, err := ss.VIPEntry(ctx, id)
		if err != nil {
			d.scanNoticeFailed(ev, err)
			return
		}
		if !v.VIP {
			return
		}
		at, _ := time.Parse(time.RFC3339, payloadString(ev.Payload, "scanned_at", ""))
		key, orgID = "vipscan:"+id, v.OrgID
		text = d.withFooter(FormatVIPEntry(v, ScanEntryInfo{
			At: at, Gate: payloadString(ev.Payload, "gate", ""), Controller: payloadString(ev.Payload, "scanner_label", ""),
		}))
		on = func(s Subscription) bool { return s.OnVIPScan }
	case ev.EventType == EventScanConflict:
		id := payloadString(ev.Payload, "scan_record_id", "")
		c, err := ss.ScanConflict(ctx, id)
		if err != nil {
			d.scanNoticeFailed(ev, err)
			return
		}
		key, orgID, text = "scanconflict:"+id, c.OrgID, d.withFooter(FormatScanConflict(c))
		on = func(s Subscription) bool { return s.OnScanConflict }
	default:
		return
	}
	subs, err := d.store.Subscriptions(ctx)
	if err != nil {
		d.logger.Warn("sales.notify: load subscriptions", "error", err.Error())
		return
	}
	targets := routeOwn(subs, orgID, on)
	if len(targets) == 0 {
		return
	}
	first, err := d.store.Claim(ctx, key)
	if err != nil {
		d.logger.Warn("sales.notify: claim", "key", key, "error", err.Error())
		return
	}
	if !first {
		return
	}
	for _, sub := range targets {
		_ = d.deliver(ctx, sub, text)
	}
}

func (d *Dispatcher) scanNoticeFailed(ev outbox.Event, err error) {
	if errors.Is(err, ErrNotFound) {
		return
	}
	d.logger.Warn("sales.notify: could not build scan notification",
		"event_type", ev.EventType, "aggregate_id", ev.AggregateID, "error", err.Error())
}

// clock renders the time of an entry in the venue's zone; unknown is "?".
func clock(t time.Time, tz string) string {
	if t.IsZero() {
		return "?"
	}
	if tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			t = t.In(loc)
			// allow:timeformat: human-readable Telegram text, not a wire timestamp
			return t.Format("15:04:05")
		}
	}
	// allow:timeformat: human-readable Telegram text, not a wire timestamp
	return t.UTC().Format("15:04:05") + " UTC"
}

// where names a gate and its controller: "Gate A, Ivan".
func where(e ScanEntryInfo) string {
	parts := make([]string, 0, 2)
	if g := strings.TrimSpace(e.Gate); g != "" {
		parts = append(parts, g)
	}
	if c := strings.TrimSpace(e.Controller); c != "" {
		parts = append(parts, c)
	}
	if len(parts) == 0 {
		return "unknown gate"
	}
	return strings.Join(parts, ", ")
}

// FormatVIPEntry renders the admission of a VIP ticket. The guest's name is
// shown, an e-mail or a phone never.
func FormatVIPEntry(v VIPEntry, e ScanEntryInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⭐ <b>VIP entered</b> — %s\n\n", esc(v.OrgName))
	writeEvent(&b, v.EventName, v.StartAt, v.TimeZone, v.VenueName)
	if n := strings.TrimSpace(v.HolderName); n != "" {
		fmt.Fprintf(&b, "\n👤 %s\n", esc(n))
	} else {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "🎫 Ticket #%d", v.TicketNumber)
	if v.Category != "" {
		fmt.Fprintf(&b, " · %s", esc(v.Category))
	}
	fmt.Fprintf(&b, "\n🚪 %s", esc(clock(e.At, v.TimeZone)))
	if gate := strings.TrimSpace(e.Gate); gate != "" {
		fmt.Fprintf(&b, " · %s", esc(gate))
	}
	if name := strings.TrimSpace(e.Controller); name != "" {
		fmt.Fprintf(&b, "\n🪪 Controller: %s", esc(name))
	}
	return b.String()
}

// FormatScanConflict renders a double entry: both entries by time, no name.
func FormatScanConflict(c ScanConflict) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⚠️ <b>Ticket entered twice</b> — %s\n\n", esc(c.OrgName))
	writeEvent(&b, c.EventName, c.StartAt, c.TimeZone, c.VenueName)
	fmt.Fprintf(&b, "\n🎫 Ticket #%d\n", c.TicketNumber)
	fmt.Fprintf(&b, "1️⃣ %s · %s\n", esc(clock(c.First.At, c.TimeZone)), esc(where(c.First)))
	fmt.Fprintf(&b, "2️⃣ %s · %s", esc(clock(c.Second.At, c.TimeZone)), esc(where(c.Second)))
	return b.String()
}
