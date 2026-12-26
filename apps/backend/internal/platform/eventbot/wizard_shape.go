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
		if tk.Mode == ModeSequence && tierOpen(t) {
			tk.Selling = i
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
		c.StoredFrom, c.StoredTo = instantMark(t.SaleWindowStart), instantMark(t.SaleWindowEnd)
		c.Sold = int(derefInt32(t.Sold))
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

// siteTickets is what an existing date sells on the site, as last read; a date
// the draft adds has nothing there.
func (d *Draft) siteTickets(i int) DraftTickets {
	id := d.Sessions[i].SessionID
	if id == "" {
		return DraftTickets{}
	}
	if d.Loaded != nil {
		if l, ok := d.Loaded.Dates[id]; ok {
			return l.Tickets
		}
	}
	return *d.ticketsOf(i)
}

// soldAlone finds the one category a date sells, closed ones aside.
func soldAlone(t DraftTickets) (at int, ok bool) {
	if len(t.Categories) == 1 {
		return 0, true
	}
	if t.Mode != ModeParallel {
		return 0, false
	}
	n := 0
	for i, c := range t.Categories {
		if !c.Closed {
			at, n = i, n+1
		}
	}
	return at, n == 1
}

// sameWay reports that tk sells the way the site does: one category, several
// at once, or a line of as many categories. The import closes a category that is
// left out and never moves its places inside a line, so anything else could
// leave an existing date with nothing on sale; it is changed in the web event
// center. A date without categories takes any set.
func sameWay(tk, site DraftTickets) bool {
	if !hasCategories(site) {
		return true
	}
	if _, one := soldAlone(site); tk.Mode == ModeSingle && one {
		return true
	}
	return tk.Mode == site.Mode && (tk.Mode != ModeSequence || len(tk.Categories) == len(site.Categories))
}

// fitsSite is sameWay for the categories entered: a line also keeps its order,
// because its categories keep what they sold by position.
func fitsSite(tk, site DraftTickets) bool {
	if !sameWay(tk, site) {
		return false
	}
	if tk.Mode != ModeSequence {
		return true
	}
	for i, c := range tk.Categories {
		if outOfTurn(site.Categories, i, c.Name) {
			return false
		}
	}
	return true
}

// outOfTurn reports a name that belongs to another category of the line than
// the one at position i.
func outOfTurn(line []DraftCategory, i int, name string) bool {
	if i < len(line) && sameName(line[i].Name, name) {
		return false
	}
	for _, x := range line {
		if sameName(x.Name, name) {
			return true
		}
	}
	return false
}

// setProblem is the text key of a set an existing date cannot take, and the
// category it is about; "" when it can. tk carries the ids of the site.
func setProblem(tk, site DraftTickets, loc *time.Location) (key, category string) {
	if !fitsSite(tk, site) {
		return "refuse_shape", ""
	}
	if !hasCategories(site) {
		return "", ""
	}
	for _, c := range tk.Categories {
		if takesClosedName(c.Name, site) {
			return "refuse_closed_name", ""
		}
	}
	if tk.Mode != ModeSequence {
		return "", ""
	}
	for i, c := range tk.Categories {
		if endIsKept(site, i) && c.SellUntil == "" {
			return "refuse_end_kept", c.Name
		}
	}
	for i, c := range storedSale(tk, site, 0, loc) {
		from, to := c.SellStartTime, c.SellEndTime
		if from == "" {
			from = site.Categories[i].StoredFrom
		}
		if to == "" {
			to = site.Categories[i].StoredTo
		}
		start, err1 := time.Parse(time.RFC3339, from)
		end, err2 := time.Parse(time.RFC3339, to)
		if err1 == nil && err2 == nil && !end.After(start) {
			return "refuse_period", tk.Categories[i].Name
		}
	}
	return "", ""
}

// endIsKept reports a stored last day of sale that a number of tickets alone
// would leave in place: the import changes such a day but never clears it. A
// category that has had its turn is over, so its day no longer matters.
func endIsKept(site DraftTickets, i int) bool {
	return site.Mode == ModeSequence && i >= site.Selling && i < len(site.Categories) && site.Categories[i].SellUntil != ""
}

// savedEnd is the stored last day of the category of a line being entered, ""
// when a number of tickets alone may end it.
func (d *Draft) savedEnd() string {
	i, ok := d.workDate()
	if !ok || d.siteLine() == nil {
		return ""
	}
	site, n := d.siteTickets(i), len(d.tk().Categories)
	if !endIsKept(site, n) {
		return ""
	}
	return site.Categories[n].SellUntil
}

// exampleEnd is a last day the category being entered can be given, for the
// hint about its stored one (end): not before the category ahead of it ends,
// and after that day when this category starts selling only then (setProblem).
// It is "" when such a day would be after the date itself.
func (d *Draft) exampleEnd(end string) string {
	i, ok := d.workDate()
	if !ok {
		return ""
	}
	cats := d.tk().Categories
	day := max(end, lastUntil(cats))
	if n := len(cats); n > d.siteTickets(i).Selling && n > 0 && cats[n-1].SellUntil != "" && cats[n-1].SellLimit == 0 {
		if prev, err := time.Parse(isoLayout, cats[n-1].SellUntil); err == nil {
			day = max(day, prev.AddDate(0, 0, 1).Format(isoLayout))
		}
	}
	if day > d.Sessions[i].Date {
		return ""
	}
	return day
}

// takesClosedName reports a name that belongs to a closed category beside the
// ones on sale: under that name a category would not be sold, or two could not
// be told apart.
func takesClosedName(name string, site DraftTickets) bool {
	anyOpen, taken := false, false
	for _, c := range site.Categories {
		anyOpen = anyOpen || !c.Closed
		if sameName(c.Name, name) {
			if !c.Closed {
				return false
			}
			taken = true
		}
	}
	return anyOpen && taken
}

// askedAs is a date's categories as the questions change them: one category on
// sale with closed ones beside it is one category.
func askedAs(t DraftTickets) DraftTickets {
	if at, one := soldAlone(t); one && t.Mode == ModeParallel {
		t.Mode, t.Categories = ModeSingle, t.Categories[at:at+1]
	}
	return t
}

// likeSample reports that date i has the categories the first date has on the
// site, by name. "For all dates" changes only such dates: a new name given to a
// category goes to the tickets sold in it. A date without categories takes any.
func (d *Draft) likeSample(i int) bool {
	site := d.siteTickets(i)
	if !hasCategories(site) {
		return true
	}
	a, b := saleNames(d.siteTickets(d.firstLive())), saleNames(site)
	if len(a) != len(b) {
		return false
	}
	for j := range a {
		if a[j] != b[j] {
			return false
		}
	}
	return true
}

// saleNames is the names of the categories a date sells, for a comparison: a
// line in its order, any other set sorted, closed categories aside unless
// everything is closed.
func saleNames(t DraftTickets) []string {
	var open, all []string
	for _, c := range t.Categories {
		n := strings.ToLower(strings.TrimSpace(c.Name))
		all = append(all, n)
		if !c.Closed {
			open = append(open, n)
		}
	}
	if len(open) > 0 {
		all = open
	}
	if t.Mode != ModeSequence {
		sort.Strings(all)
	}
	return all
}

// workDate is the date the ticket questions are for, the first one of "for all
// dates".
func (d *Draft) workDate() (int, bool) {
	i := d.Scratch.WorkFor - 1
	if d.Scratch.WorkAll {
		i = d.firstLive()
	}
	return i, d.Scratch.Work != nil && i >= 0 && i < len(d.Sessions)
}

// siteLine is the line of the existing date the ticket questions are for, nil
// when a line may be entered freely.
func (d *Draft) siteLine() []DraftCategory {
	i, ok := d.workDate()
	if !ok || d.Scratch.Work.Mode != ModeSequence {
		return nil
	}
	site := d.siteTickets(i)
	if site.Mode != ModeSequence || !hasCategories(site) {
		return nil
	}
	return site.Categories
}

// otherWays is the dates "for all dates" leaves as they are because they sell
// in another way than the first one or have categories of other names.
func (d *Draft) otherWays() []string {
	var out []string
	first := askedAs(*d.ticketsOf(d.firstLive()))
	for _, i := range d.liveDates() {
		if !sameWay(first, d.siteTickets(i)) || !d.likeSample(i) {
			out = append(out, dateLabel(d.Sessions[i]))
		}
	}
	return out
}

// lineRows is the button to the web event center next to the questions about a
// line of an existing date: only there it gets or loses a category.
func (w *Wizard) lineRows(ws WizSession, d *Draft) [][]Button {
	if row := w.webEventRow(ws, d); row != nil && d.siteLine() != nil {
		return [][]Button{row}
	}
	return nil
}

// skippedDates says which dates "for all dates" does not change, "" for none.
func (w *Wizard) skippedDates(loc string, dates []string) string {
	if len(dates) == 0 {
		return ""
	}
	return w.texts.T(loc, "bot.wz.t_date_all_skips", map[string]any{"List": strings.Join(dates, ", ")})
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
