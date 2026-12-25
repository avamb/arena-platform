package eventbot

// wizard_shape.go — which categories of an existing date the bot can change.
//
// The ticket questions know three shapes: one category with prices by day,
// several categories sold at once, and one line of categories sold in turn.
// The import takes a list of categories as the whole truth about a date, so a
// set the questions cannot say in full must not be re-entered here. Such a
// date is marked DraftTickets.WebOnly: its name and the rest of the event are
// still edited in the bot, its prices and categories in the web event center.

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const (
	pricingPayWhatYouWant = "pwyw"
	smartPriceActive      = "active"
)

// readTickets reads the categories of a date the platform sells, exactly as
// the site has them, and marks a set the questions cannot say in full. places
// is what categories sold in turn own together, 0 for any other set.
func readTickets(ctx context.Context, io EditIO, ws WizSession, eventID uuid.UUID, s openapi.SessionItem, loc *time.Location) (tk DraftTickets, places int, err error) {
	tiers, err := io.TiersWithLinks(ctx, ws.JWT, ws.OrgID, eventID, s.Id)
	if err != nil || len(tiers) == 0 {
		return DraftTickets{}, 0, err
	}
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].SortOrder < tiers[j].SortOrder })
	rules, err := io.SmartPriceRules(ctx, ws.JWT, ws.OrgID, s.Id)
	if err != nil {
		return DraftTickets{}, 0, err
	}
	webOnly := false
	for _, r := range rules {
		webOnly = webOnly || r.Status == smartPriceActive
	}
	for _, t := range tiers {
		// The import writes a price as "fixed" or "free" only.
		webOnly = webOnly || string(t.PricingMode) == pricingPayWhatYouWant
	}
	if s.SeatingPlanVersionId != nil {
		// Sold by a seating plan: the plan owns the places and the
		// categories, the wizard changes the prices (wizard_seated.go).
		out := loadSeatedTickets(tiers)
		out.WebOnly = webOnly
		return out, 0, nil
	}
	out, fits := ticketsShape(tiers, s.StartAt, loc)
	if webOnly || !fits {
		return webOnlyTickets(tiers), 0, nil
	}
	for i, t := range tiers {
		windows, err := io.TierPriceSchedule(ctx, ws.JWT, ws.OrgID, eventID, s.Id, t.Id)
		if err != nil {
			return DraftTickets{}, 0, err
		}
		if len(windows) == 0 {
			continue
		}
		steps, ok := daySteps(windows, loc)
		if out.Mode != ModeSingle || i > 0 || !ok {
			return webOnlyTickets(tiers), 0, nil
		}
		out.Schedule = steps
	}
	if out.Mode == ModeSequence {
		places = linePlaces(out, tiers)
	}
	return out, places, nil
}

// ticketsShape reads categories into one of the wizard's three shapes, price
// changes aside. It reports false for links that are not ONE line through
// every category, and for a turn that does not end with a calendar day.
func ticketsShape(tiers []openapi.TicketTierItem, startAt time.Time, loc *time.Location) (DraftTickets, bool) {
	if len(tiers) == 1 && tiers[0].NextTierId == nil {
		t := tiers[0]
		return DraftTickets{Mode: ModeSingle, Categories: []DraftCategory{{TierID: t.Id.String(), Name: t.Name, PriceMinor: t.PriceAmount}}}, true
	}
	links := 0
	byID := map[uuid.UUID]openapi.TicketTierItem{}
	pointed := map[uuid.UUID]bool{}
	for _, t := range tiers {
		byID[t.Id] = t
		if t.NextTierId != nil {
			links++
			pointed[*t.NextTierId] = true
		}
	}
	if links == 0 {
		return parallelTickets(tiers), true
	}
	// Categories sold in turn: from the head (the one nobody hands over to)
	// along the links, through every category exactly once.
	var cur *openapi.TicketTierItem
	for i := range tiers {
		if !pointed[tiers[i].Id] {
			cur = &tiers[i]
			break
		}
	}
	out := DraftTickets{Mode: ModeSequence}
	seen := map[uuid.UUID]bool{}
	for cur != nil && !seen[cur.Id] {
		seen[cur.Id] = true
		c := DraftCategory{TierID: cur.Id.String(), Name: cur.Name, PriceMinor: cur.PriceAmount}
		if cur.SellLimit != nil {
			c.SellLimit = int(*cur.SellLimit)
		}
		// "Sells until" is the day of the window's last second — unless the
		// window simply ends when the session starts, which is the default
		// every step gets and not a date anybody typed.
		if cur.NextTierId != nil && cur.SaleWindowEnd != nil && !cur.SaleWindowEnd.Equal(startAt) {
			if !midnight(*cur.SaleWindowEnd, loc) {
				return out, false
			}
			c.SellUntil = cur.SaleWindowEnd.Add(-time.Second).In(loc).Format(isoLayout)
		}
		out.Categories = append(out.Categories, c)
		if cur.NextTierId == nil {
			break
		}
		next, ok := byID[*cur.NextTierId]
		if !ok {
			return out, false
		}
		cur = &next
	}
	return out, len(seen) == len(tiers) && links == len(tiers)-1
}

// parallelTickets reads categories sold at once.
func parallelTickets(tiers []openapi.TicketTierItem) DraftTickets {
	out := DraftTickets{Mode: ModeParallel}
	for _, t := range tiers {
		c := DraftCategory{TierID: t.Id.String(), Name: t.Name, PriceMinor: t.PriceAmount, Addon: t.IsAddon != nil && *t.IsAddon}
		loadAdmits(&c, t)
		if t.Capacity != nil {
			c.Places = int(*t.Capacity)
		}
		out.Categories = append(out.Categories, c)
	}
	return out
}

// webOnlyTickets names the categories of a date the bot does not change. The
// mode is only what a NEW date is asked in when the person gives it
// categories of its own.
func webOnlyTickets(tiers []openapi.TicketTierItem) DraftTickets {
	out := parallelTickets(tiers)
	if len(tiers) == 1 {
		out.Mode = ModeSingle
	}
	out.WebOnly = true
	return out
}

// daySteps reads price windows as "from this day this price". It reports
// false when the days would not give the same windows back: a start inside a
// day, an end of the last window, or a gap between two windows.
func daySteps(windows []openapi.TierPriceWindow, loc *time.Location) ([]DraftPriceStep, bool) {
	windows = append([]openapi.TierPriceWindow(nil), windows...)
	sort.Slice(windows, func(i, j int) bool { return windows[i].ValidFrom.Before(windows[j].ValidFrom) })
	var out []DraftPriceStep
	for i, win := range windows {
		last := i == len(windows)-1
		if !midnight(win.ValidFrom, loc) || (last && win.ValidTo != nil) ||
			(!last && (win.ValidTo == nil || !win.ValidTo.Equal(windows[i+1].ValidFrom))) {
			return nil, false
		}
		out = append(out, DraftPriceStep{From: win.ValidFrom.In(loc).Format(isoLayout), PriceMinor: win.PriceAmount})
	}
	return out, true
}

// midnight reports an instant that begins a calendar day of loc.
func midnight(t time.Time, loc *time.Location) bool {
	l := t.In(loc)
	return t.Equal(time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc))
}

// linePlaces is how many places categories sold in turn own together, 0 when
// the site does not say. It never counts a category outside the line.
func linePlaces(tk DraftTickets, tiers []openapi.TicketTierItem) int {
	n := 0
	for _, t := range tiers {
		for _, c := range tk.Categories {
			if c.TierID != t.Id.String() {
				continue
			}
			switch {
			case t.Quantity != nil:
				n += int(*t.Quantity)
			case t.Capacity != nil:
				n += int(*t.Capacity)
			}
		}
	}
	return n
}

// anyWebOnly reports whether a live existing date has prices the bot does not
// change.
func (d *Draft) anyWebOnly() bool {
	for i, s := range d.Sessions {
		if s.SessionID != "" && !s.Gone && d.ticketsOf(i).WebOnly {
			return true
		}
	}
	return false
}

// liveDates is the draft's dates that still stand on the site or are new, by
// index: a date cancelled or deleted elsewhere is not among them.
func (d *Draft) liveDates() []int {
	var out []int
	for i, s := range d.Sessions {
		if !s.Gone {
			out = append(out, i)
		}
	}
	return out
}

// editableDates is the live dates whose prices and categories the bot can
// change.
func (d *Draft) editableDates() []int {
	var out []int
	for _, i := range d.liveDates() {
		if !d.ticketsOf(i).WebOnly {
			out = append(out, i)
		}
	}
	return out
}

// firstLive is the first live date, 0 when there is none.
func (d *Draft) firstLive() int {
	if live := d.liveDates(); len(live) > 0 {
		return live[0]
	}
	return 0
}

// webEventRow is the button to the event in the web event center, nil when
// the bot has no address for it. A platform superadmin works in the admin
// console and gets no link.
func (w *Wizard) webEventRow(ws WizSession, d *Draft) []Button {
	base := strings.TrimRight(w.eventCenter, "/")
	if base == "" || ws.Superadmin || d.Event.EventID == "" {
		return nil
	}
	return []Button{{Label: w.texts.T(ws.Locale, "bot.wz.web_event_btn", nil),
		URL: base + "/o/" + ws.OrgID.String() + "/events/" + d.Event.EventID}}
}
