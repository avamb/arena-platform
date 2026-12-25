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
	"errors"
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
//
// zoned is false when the zone of the venue is not known: no day of a price or
// of a category can be read then, so the set is only named (NoZone).
func readTickets(ctx context.Context, io EditIO, ws WizSession, eventID uuid.UUID, s openapi.SessionItem, loc *time.Location, zoned bool) (tk DraftTickets, places int, err error) {
	tiers, err := io.TiersWithLinks(ctx, ws.JWT, ws.OrgID, eventID, s.Id)
	if err != nil || len(tiers) == 0 {
		return DraftTickets{}, 0, err
	}
	for _, t := range tiers {
		if t.Quantity == nil && t.GaUnitCount != nil && *t.GaUnitCount > 0 {
			return DraftTickets{}, 0, errPlacesUnread
		}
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
		out.WebOnly, out.NoZone = webOnly || !zoned, !zoned
		return out, 0, nil
	}
	if !zoned {
		out := webOnlyTickets(tiers)
		out.NoZone = true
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
	markSiteState(&out, tiers, s)
	return out, places, nil
}

// errPlacesUnread: the server listed the categories without their counters, so
// how many places are taken is not known.
var errPlacesUnread = errors.New("eventbot: the place counters of the categories could not be read")

// markSiteState adds what the questions do not ask: the places of each
// category and how many are taken, which are closed, and a sale period a
// category has of its own.
func markSiteState(tk *DraftTickets, tiers []openapi.TicketTierItem, s openapi.SessionItem) {
	byID := map[string]openapi.TicketTierItem{}
	anyOpen := false
	for _, t := range tiers {
		byID[t.Id.String()] = t
		anyOpen = anyOpen || tierOpen(t)
	}
	for i := range tk.Categories {
		c := &tk.Categories[i]
		t := byID[c.TierID]
		switch {
		case t.Quantity != nil:
			c.Quantity = int(*t.Quantity)
		case t.Capacity != nil:
			c.Quantity = int(*t.Capacity)
		}
		c.Used = int(derefInt32(t.Sold) + derefInt32(t.Held))
		// In a line only one category is open at a time: the others wait for
		// their turn or have had it, and a line is closed as a whole.
		c.Closed = !tierOpen(t) && (tk.Mode != ModeSequence || !anyOpen)
		if tk.Mode == ModeSequence && i > 0 && tierOpen(t) {
			tk.Advanced = true
		}
		// The period the bot gives a step itself is not one of its own.
		var from, to *time.Time
		if from = t.SaleWindowStart; from != nil && i > 0 && tk.Mode == ModeSequence {
			prev := byID[tk.Categories[i-1].TierID]
			if tk.Categories[i-1].SellLimit == 0 && prev.SaleWindowEnd != nil && prev.SaleWindowEnd.Equal(*from) {
				from = nil
			}
		}
		if to = t.SaleWindowEnd; to != nil && (c.SellUntil != "" || to.Equal(s.StartAt) || to.Equal(s.SalesEndAt)) {
			to = nil
		}
		c.SaleFrom, c.SaleTo = instantMark(from), instantMark(to)
	}
}

// tierOpen reports a category on sale; an answer without the flag is an open one.
func tierOpen(t openapi.TicketTierItem) bool { return t.IsOpen == nil || *t.IsOpen }

func derefInt32(n *int32) int32 {
	if n == nil {
		return 0
	}
	return *n
}

func instantMark(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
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

// lockedKey is the text for prices the bot does not change: web when a date's
// prices are set up in the web event center, noZone when the only reason is a
// venue without a known time zone.
func (d *Draft) lockedKey(web, noZone string) string {
	for _, i := range d.liveDates() {
		if tk := d.ticketsOf(i); tk.WebOnly && !tk.NoZone {
			return web
		}
	}
	return noZone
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
