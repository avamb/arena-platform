package eventbot

// wizard_places.go — the places of the categories that replace others.
//
// A category left out of a date's new list is closed, never deleted: the
// places sold or held in it stay taken. The category that comes in its place
// therefore gets the places of the date less the ones already taken, so the
// date never offers more places than it has. The numbers come from the last
// read of the date (wizard_fresh.go), which runs right before every save.

import (
	"strconv"
	"strings"
)

// placeSwap is what closing categories of an existing date means for its places.
type placeSwap struct {
	Taken int // sold or held in the categories this save closes
	// Head is the number of places of a single category or of a whole line, 0
	// to leave the places of the date as they are.
	Head int
	// Places are the places of categories sold at once, by index.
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
	total, closing, keptClosed := 0, 0, false
	taken := map[int]int{} // by the position on the site
	for p, c := range site.Categories {
		if c.Closed && anyOpen {
			// Closed before: it is not a part of what the date offers now.
			keptClosed = keptClosed || carried[c.TierID]
			continue
		}
		total += c.Quantity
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
	if site.Advanced && len(carried) > 0 {
		sw.Refused = "refuse_line_part"
		return sw, true
	}
	if tk.Mode != ModeParallel {
		if sw.Head = total - sw.Taken; sw.Head < 1 {
			sw.Refused = "refuse_no_places"
		}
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

// swapNotes tells what a save does with the places of date i.
func (w *Wizard) swapNotes(loc string, d *Draft, i int) []string {
	when := dateLabel(d.Sessions[i])
	sw, ok := d.placeSwapOf(i)
	var out []string
	if ok && sw.Refused == "" && sw.Taken > 0 {
		list := strconv.Itoa(sw.Head)
		if sw.Places != nil {
			var parts []string
			for j, c := range d.ticketsOf(i).Categories {
				if c.TierID == "" {
					parts = append(parts, quoted(loc, c.Name)+" — "+strconv.Itoa(sw.Places[j]))
				}
			}
			list = strings.Join(parts, ", ")
		}
		if list != "" {
			out = append(out, w.texts.T(loc, "bot.wz.preview_warn_taken", map[string]any{"When": when, "Count": sw.Taken, "List": list}))
		}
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
	if sw, ok := d.placeSwapOf(i); ok && sw.Refused != "" {
		return w.texts.T(loc, "bot.wz."+sw.Refused, map[string]any{"When": dateLabel(s), "Count": sw.Taken})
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
