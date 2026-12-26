package eventbot

// wizard_places.go — the places of the categories that replace others.
//
// Only categories sold at once are replaced here; one category and a line keep
// their categories and their places (wizard_shape.go). A category left out of
// a date's new list is closed, never deleted: the places sold or held in it
// stay taken. The category that comes in its place therefore gets the places
// entered less the ones already taken. The numbers come from the last read of
// the date (wizard_fresh.go), which runs right before every save.

import (
	"strconv"
	"strings"
)

// placeSwap is what closing categories of an existing date means for its places.
type placeSwap struct {
	Taken int // sold or held in the categories this save closes
	// Places are the places of the entered categories, by index.
	Places []int
	// Refused is the text key of a set that cannot be saved without offering
	// too many places or leaving the date with nothing on sale.
	Refused string
}

// placeSwapOf works out the places of date i. It reports false when the save
// closes no category of the date.
func (d *Draft) placeSwapOf(i int) (placeSwap, bool) {
	if d.Mode != ModeEdit || d.Loaded == nil || i < 0 || i >= len(d.Sessions) {
		return placeSwap{}, false
	}
	s := d.Sessions[i]
	if s.SessionID == "" || s.Gone || !s.Dirty || s.External != nil || s.seated() {
		return placeSwap{}, false
	}
	loaded, ok := d.Loaded.Dates[s.SessionID]
	if !ok {
		return placeSwap{}, false
	}
	site, tk := loaded.Tickets, *d.ticketsOf(i)
	if tk.Mode != ModeParallel {
		return placeSwap{}, false
	}
	carried := map[string]bool{}
	for _, c := range tk.Categories {
		if c.TierID != "" {
			carried[c.TierID] = true
		}
	}
	anyOpen := false
	for _, c := range site.Categories {
		anyOpen = anyOpen || !c.Closed
	}
	var sw placeSwap
	closing, keptClosed := 0, false
	taken := map[int]int{} // by the position on the site
	for p, c := range site.Categories {
		if c.Closed && anyOpen {
			// Closed before: it is not a part of what the date offers now.
			keptClosed = keptClosed || carried[c.TierID]
			continue
		}
		if carried[c.TierID] {
			keptClosed = keptClosed || c.Closed
			continue
		}
		closing++
		sw.Taken += c.Used
		taken[p] = c.Used
	}
	if closing == 0 {
		return placeSwap{}, false
	}
	if keptClosed {
		sw.Refused = "refuse_closed_name"
		return sw, true
	}
	sw.Places = make([]int, len(tk.Categories))
	fresh := 0
	for j, c := range tk.Categories {
		sw.Places[j] = c.Places
		if c.TierID == "" {
			fresh++
		}
	}
	if fresh == 0 {
		return sw, true // nothing comes in place of the closed ones
	}
	// The category entered in the place of a closed one gives its places
	// first, then the other new ones.
	rest := 0
	give := func(j, n int) int {
		if j >= len(tk.Categories) || tk.Categories[j].TierID != "" {
			return n
		}
		can := min(n, sw.Places[j]-1)
		if can > 0 {
			sw.Places[j] -= can
			n -= can
		}
		return n
	}
	for p := range site.Categories {
		rest += give(p, taken[p])
	}
	for j := range tk.Categories {
		rest = give(j, rest)
	}
	if rest > 0 {
		sw.Refused = "refuse_no_places"
	}
	return sw, true
}

// leavesNothing reports that date i has free places on sale now and would
// have none after the save. An add-on is not sold on its own.
func (d *Draft) leavesNothing(i int) bool {
	site, tk := d.siteTickets(i), *d.ticketsOf(i)
	if tk.Mode != ModeParallel {
		return false // the places stay where they are
	}
	now := map[string]DraftCategory{}
	before := false
	for _, c := range site.Categories {
		if !c.Closed {
			now[c.TierID] = c
			before = before || (!c.Addon && c.Quantity > c.Used)
		}
	}
	for _, c := range tk.Categories {
		x, open := now[c.TierID]
		if c.Addon || (c.TierID != "" && !open) {
			continue // a closed category stays closed
		}
		// A number below the places taken is not applied: the old one stays.
		if c.TierID == "" || c.Places > x.Used || (c.Places < x.Used && x.Quantity > x.Used) {
			return false
		}
	}
	return before
}

// grownNote names the categories of date i that stay and get more places than
// they have, "" for none.
func (w *Wizard) grownNote(loc string, d *Draft, i int) string {
	tk := d.ticketsOf(i)
	if d.Sessions[i].seated() || tk.Mode != ModeParallel {
		return ""
	}
	had := map[string]int{}
	for _, c := range d.siteTickets(i).Categories {
		had[c.TierID] = c.Quantity
	}
	var parts []string
	for _, c := range tk.Categories {
		if n, ok := had[c.TierID]; ok && c.TierID != "" && c.Places > n {
			parts = append(parts, quoted(loc, c.Name)+": "+strconv.Itoa(n)+" → "+strconv.Itoa(c.Places))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return w.texts.T(loc, "bot.wz.preview_warn_grows", map[string]any{"When": dateLabel(d.Sessions[i]), "List": strings.Join(parts, ", ")})
}

// renameNote names the categories of date i that keep their id under a new
// name, with the tickets sold in them: those show the new name too.
func (w *Wizard) renameNote(loc string, d *Draft, i int) string {
	was := map[string]DraftCategory{}
	for _, c := range d.siteTickets(i).Categories {
		was[c.TierID] = c
	}
	var parts []string
	for _, c := range d.ticketsOf(i).Categories {
		old, ok := was[c.TierID]
		if ok && c.TierID != "" && strings.TrimSpace(old.Name) != strings.TrimSpace(c.Name) {
			parts = append(parts, w.texts.T(loc, "bot.wz.preview_rename_item", map[string]any{"Old": quoted(loc, old.Name), "New": quoted(loc, c.Name), "Count": old.Sold}))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return w.texts.T(loc, "bot.wz.preview_warn_rename", map[string]any{"When": dateLabel(d.Sessions[i]), "List": strings.Join(parts, "; ")})
}

// swapNotes tells what a save does with the places of date i.
func (w *Wizard) swapNotes(loc string, d *Draft, i int) []string {
	when := dateLabel(d.Sessions[i])
	sw, ok := d.placeSwapOf(i)
	var out []string
	if ok && sw.Refused == "" && sw.Taken > 0 {
		var parts []string
		for j, c := range d.ticketsOf(i).Categories {
			if c.TierID == "" {
				parts = append(parts, quoted(loc, c.Name)+" — "+strconv.Itoa(sw.Places[j]))
			}
		}
		if len(parts) > 0 {
			out = append(out, w.texts.T(loc, "bot.wz.preview_warn_taken", map[string]any{"When": when, "Count": sw.Taken, "List": strings.Join(parts, ", ")}))
		}
	}
	if note := w.grownNote(loc, d, i); note != "" {
		out = append(out, note)
	}
	if n := d.takenInClosed(i); n > 0 && d.newCategories(i) {
		out = append(out, w.texts.T(loc, "bot.wz.preview_warn_taken_before", map[string]any{"When": when, "Count": n}))
	}
	return out
}

// takenInClosed is how many places are taken in categories of date i that were
// closed earlier and stay out of the new list.
func (d *Draft) takenInClosed(i int) int {
	if d.Loaded == nil || !d.Sessions[i].Dirty || d.Sessions[i].seated() {
		return 0
	}
	n, anyOpen := 0, false
	for _, c := range d.Loaded.Dates[d.Sessions[i].SessionID].Tickets.Categories {
		anyOpen = anyOpen || !c.Closed
		if c.Closed {
			n += c.Used
		}
	}
	if !anyOpen {
		return 0 // counted in full by placeSwapOf
	}
	return n
}

func (d *Draft) newCategories(i int) bool {
	for _, c := range d.ticketsOf(i).Categories {
		if c.TierID == "" {
			return true
		}
	}
	return false
}

// refusal is why date i cannot be saved as it stands, "" when it can.
func (w *Wizard) refusal(loc string, d *Draft, i int) string {
	s := d.Sessions[i]
	entered := s.SessionID != "" && s.Dirty && s.External == nil && !s.seated()
	if entered {
		zone, _ := zoneOf(VenueRef{Timezone: s.Timezone})
		if why, name := setProblem(*d.ticketsOf(i), d.siteTickets(i), zone); why != "" {
			return w.texts.T(loc, "bot.wz."+why, map[string]any{"When": dateLabel(s), "Name": Esc(name)})
		}
	}
	if sw, ok := d.placeSwapOf(i); ok && sw.Refused != "" {
		return w.texts.T(loc, "bot.wz."+sw.Refused, map[string]any{"When": dateLabel(s), "Count": sw.Taken})
	}
	if entered && d.leavesNothing(i) {
		return w.texts.T(loc, "bot.wz.refuse_nothing_free", map[string]any{"When": dateLabel(s)})
	}
	if s.SessionID == "" && s.External == nil && !s.zoneKnown() && (d.ticketsOf(i).dayBound() || s.SalesEndMin != 0 || s.DoorsMin != 0) {
		return w.texts.T(loc, "bot.wz.no_zone_steps", nil)
	}
	return w.unfilledRefusal(loc, d, i)
}

// refusals is every reason the dates of the plan cannot be saved.
func (w *Wizard) refusals(loc string, d *Draft) []string {
	var out []string
	for i, p := range d.sendPlan() {
		if !p || d.savedDone(i) {
			continue
		}
		if why := w.refusal(loc, d, i); why != "" && !contains(out, why) {
			out = append(out, why)
		}
	}
	return out
}
