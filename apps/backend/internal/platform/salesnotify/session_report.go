package salesnotify

// session_report.go — the report after a date (spec 69 MA-1B): how many got
// in, by category and by gate, how many double entries and how many records
// came from offline queues. It goes once per date to the organization's OWN
// sales chats that hear tickets and keep on_session_report on (migration
// 0233), never to the operator's chat, and carries no buyer data at all:
// numbers and names of categories and gates only.

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// ReportCount is one line of a breakdown.
type ReportCount struct {
	Name    string
	Entered int64
	// Total is the active tickets of the line; 0 where it is not known (gates).
	Total int64
}

// SessionReport is what the post-session message states.
type SessionReport struct {
	SessionID string
	OrgID     string
	OrgName   string
	EventName string
	VenueName string
	StartAt   time.Time
	TimeZone  string
	// Entered / Total are the door counters: active tickets used / active.
	Entered int64
	Total   int64
	// Categories are the active tickets by category, biggest first.
	Categories []ReportCount
	// Gates are the entries by the gate of the first entry; an entry with no
	// gate name is counted under "" and shown as "No gate name".
	Gates []ReportCount
	// Conflicts are the entries that were not the first of their ticket.
	Conflicts int64
	// OfflineRecords are the records a phone made without a connection and
	// uploaded later.
	OfflineRecords int64
}

// reportKey is the once-only claim of a date's report.
func reportKey(sessionID string) string { return "scanreport:" + sessionID }

// FormatSessionReport renders the report. Counts only, no buyer data.
func FormatSessionReport(r SessionReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "📊 <b>Entry report</b> — %s\n\n", esc(r.OrgName))
	writeEvent(&b, r.EventName, r.StartAt, r.TimeZone, r.VenueName)
	fmt.Fprintf(&b, "\n✅ Entered <b>%d</b> of %d", r.Entered, r.Total)
	if r.Total > 0 {
		fmt.Fprintf(&b, " (%s%%)", percent(r.Entered, r.Total))
	}
	b.WriteString("\n")
	if len(r.Categories) > 0 {
		b.WriteString("\n<b>By category</b>\n")
		for _, c := range r.Categories {
			fmt.Fprintf(&b, "• %s — %d / %d\n", esc(c.Name), c.Entered, c.Total)
		}
	}
	if len(r.Gates) > 0 {
		b.WriteString("\n<b>By gate</b>\n")
		for _, g := range r.Gates {
			name := strings.TrimSpace(g.Name)
			if name == "" {
				name = "No gate name"
			}
			fmt.Fprintf(&b, "• %s — %d\n", esc(name), g.Entered)
		}
	}
	fmt.Fprintf(&b, "\n⚠️ Double entries: %d", r.Conflicts)
	fmt.Fprintf(&b, "\n📴 Records uploaded from offline: %d", r.OfflineRecords)
	return b.String()
}

// percent renders part/total as a percentage with one decimal, trailing ".0"
// dropped.
func percent(part, total int64) string {
	if total <= 0 {
		return "0"
	}
	tenths := (part*1000 + total/2) / total
	if tenths%10 == 0 {
		return fmt.Sprintf("%d", tenths/10)
	}
	return fmt.Sprintf("%d.%d", tenths/10, tenths%10)
}

// SessionReportsEnabled says whether a report can go anywhere at all: the
// dispatcher has a Telegram sender. The job asks before it collects numbers.
func (d *Dispatcher) SessionReportsEnabled() bool { return d != nil && d.sender != nil }

// AnnounceSessionReport posts the report of one date to the organization's own
// chats that switched it on, claimed once per date (key scanreport:<session>).
// It answers how many chats were addressed; 0 means nothing was claimed or
// sent (no such chat, no bot, or the report already went), so the caller does
// not need to build it again. A Dispatcher without a Telegram sender does
// nothing.
func (d *Dispatcher) AnnounceSessionReport(ctx context.Context, r SessionReport) int {
	if d == nil || d.sender == nil || r.OrgID == "" {
		return 0
	}
	subs, err := d.store.Subscriptions(ctx)
	if err != nil {
		d.logger.Warn("sales.notify: load subscriptions for a session report", "error", err.Error())
		return 0
	}
	targets := routeOwn(subs, r.OrgID, func(s Subscription) bool { return s.OnSessionReport })
	if len(targets) == 0 {
		return 0
	}
	first, err := d.store.Claim(ctx, reportKey(r.SessionID))
	if err != nil {
		d.logger.Warn("sales.notify: claim", "key", reportKey(r.SessionID), "error", err.Error())
		return 0
	}
	if !first {
		return 0
	}
	text := d.withFooter(FormatSessionReport(r))
	for _, sub := range targets {
		_ = d.deliver(ctx, sub, text)
	}
	return len(targets)
}
