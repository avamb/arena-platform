// seat_categories.go - the ONE place that turns session_seats.tier_id into the
// category a buyer sees for a seat (execution spec 40, S1a; plan 26 section 1.1).
//
// A seating plan groups seats into geometry categories (index 1..N). The
// operator can repaint seats with PATCH .../seats/category, which writes a new
// session_seats.tier_id and leaves the geometry untouched. The per-seat tier is
// therefore the truth: every buyer render (widget /schema, BSS layout.svg, the
// Bil24 sbt/1.0 image) must take a seat's category and price from it, exactly
// as GET_SEAT_LIST already does. Anchoring a whole category on its FIRST seat
// (the old rule) made a repainted seat keep the old price in those renders.
//
// Model:
//
//   - Home tier of a plan category = the tier carried by most of its places
//     (ties: the tier met first in seat_key order). Standing zones count
//     their plan-minted GA places and use the same rule for their label.
//   - A seat whose tier is its category's home tier keeps the plan category.
//   - A seat with another tier moves to the category that is home to that tier
//     (the lowest such index). A tier that is home to no plan category gets a
//     synthetic category appended after the last plan index, so the seat still
//     points at an entry that carries exactly its tier and price.
//   - Seats without a resolvable tier (NULL, or a soft-deleted tier) keep
//     the plan category.
package hseating

import (
	"sort"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/domain/seating"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/seatmint"
)

// syntheticCategoryPalette colours the synthetic categories of tiers without a
// colour of their own (ticket_tiers.color, migration 0171), so a repainted seat
// gets a stable, distinct swatch instead of its old category's.
var syntheticCategoryPalette = []string{
	"#8e24aa", "#00897b", "#f4511e", "#3949ab",
	"#7cb342", "#d81b60", "#00acc1", "#6d4c41",
}

// extraCategory is a synthetic category: a tier that carries seats but is the
// home tier of no plan category.
type extraCategory struct {
	Index int
	Tier  gen.TicketTierRow
	Color string
}

// seatCategoryResolution is the per-seat category truth of one session.
type seatCategoryResolution struct {
	// Home maps each plan category that has resolvable places to its home tier.
	Home map[int]gen.TicketTierRow
	// Extra lists the synthetic categories, ordered by Index.
	Extra []extraCategory
	// SeatIndex maps seat_key to the effective category index, ONLY for
	// seats whose effective category differs from the plan one.
	SeatIndex map[string]int
	// PlanColor maps a plan category index to the colour its home tier has
	// (ticket_tiers.color). Set by withTierColors; absent means the plan's own.
	PlanColor map[int]string
}

// resolveSeatCategories computes the resolution from the live seats and the
// session's tiers. Pure and deterministic: tiers are visited in slice order
// and seats in slice order (ListSessionSeats returns seat_key order).
func resolveSeatCategories(
	g seating.Geometry,
	seats []gen.SessionSeatRow,
	tiers []gen.TicketTierRow,
	seatIdx map[string]seating.Seat,
) seatCategoryResolution {
	tierByID := make(map[string]gen.TicketTierRow, len(tiers))
	tierPos := make(map[string]int, len(tiers))
	for i, t := range tiers {
		tierByID[t.ID.String()] = t
		tierPos[t.ID.String()] = i
	}

	gaZones := make(map[int]bool)
	for _, c := range g.Categories {
		if c.IsGA() {
			gaZones[c.Index] = true
		}
	}

	type seatTier struct {
		key  string
		cat  int
		tier string
	}
	// counts[cat][tier] and first-seen order per category (tie-break).
	counts := make(map[int]map[string]int)
	order := make(map[int][]string)
	resolved := make([]seatTier, 0, len(seats))
	for _, s := range seats {
		if s.TierID == nil {
			continue
		}
		var cat int
		isGA := s.Kind == "ga_unit"
		if isGA {
			idx, ok := seatmint.PlanZoneIndex(s.SeatKey)
			if !ok || !gaZones[idx] {
				continue
			}
			cat = idx
		} else {
			seat, ok := seatIdx[s.SeatKey]
			if !ok {
				continue
			}
			cat = seat.CategoryIndex
		}
		tid := s.TierID.String()
		if _, ok := tierByID[tid]; !ok {
			continue
		}
		if !isGA {
			resolved = append(resolved, seatTier{key: s.SeatKey, cat: cat, tier: tid})
		}
		c := counts[cat]
		if c == nil {
			c = make(map[string]int)
			counts[cat] = c
		}
		if c[tid] == 0 {
			order[cat] = append(order[cat], tid)
		}
		c[tid]++
	}

	res := seatCategoryResolution{
		Home:      make(map[int]gen.TicketTierRow, len(counts)),
		SeatIndex: make(map[string]int),
	}
	homeID := make(map[int]string, len(counts))
	for cat, c := range counts {
		best, bestN := "", 0
		for _, tid := range order[cat] {
			if c[tid] > bestN {
				best, bestN = tid, c[tid]
			}
		}
		homeID[cat] = best
		res.Home[cat] = tierByID[best]
	}

	// Representative seated index of a tier: the lowest seated category it is home to.
	rep := make(map[string]int)
	for cat, tid := range homeID {
		if gaZones[cat] {
			continue
		}
		if cur, ok := rep[tid]; !ok || cat < cur {
			rep[tid] = cat
		}
	}

	// Synthetic categories for moved-to tiers that are home to no category.
	maxIdx := 0
	for _, c := range g.Categories {
		if c.Index > maxIdx {
			maxIdx = c.Index
		}
	}
	needsExtra := make(map[string]bool)
	for _, st := range resolved {
		if homeID[st.cat] == st.tier {
			continue
		}
		if _, ok := rep[st.tier]; !ok {
			needsExtra[st.tier] = true
		}
	}
	extraIDs := make([]string, 0, len(needsExtra))
	for tid := range needsExtra {
		extraIDs = append(extraIDs, tid)
	}
	sort.Slice(extraIDs, func(i, j int) bool { return tierPos[extraIDs[i]] < tierPos[extraIDs[j]] })
	for n, tid := range extraIDs {
		idx := maxIdx + 1 + n
		rep[tid] = idx
		res.Extra = append(res.Extra, extraCategory{
			Index: idx,
			Tier:  tierByID[tid],
			Color: syntheticCategoryPalette[n%len(syntheticCategoryPalette)],
		})
	}

	for _, st := range resolved {
		if homeID[st.cat] == st.tier {
			continue
		}
		res.SeatIndex[st.key] = rep[st.tier]
	}
	return res
}

// withTierColors gives every synthetic category the colour of its own tier
// when the organizer chose one (ticket_tiers.color: the colour of the
// category in the seat manager and the event wizard), so a buyer sees the
// seat in the colour the organizer painted it. Tiers without a colour keep
// the palette swatch.
//
// A PLAN category takes the colour of its home tier by the same rule (one
// colour of a category for the organizer and the buyer): PlanColor maps the
// plan index to that colour; a home tier without a colour keeps the plan's.
func (r seatCategoryResolution) withTierColors(colors map[uuid.UUID]string) seatCategoryResolution {
	if len(colors) == 0 {
		return r
	}
	if len(r.Extra) > 0 {
		extra := append([]extraCategory(nil), r.Extra...)
		for i := range extra {
			if c := colors[extra[i].Tier.ID]; c != "" {
				extra[i].Color = c
			}
		}
		r.Extra = extra
	}
	plan := make(map[int]string, len(r.Home))
	for idx, t := range r.Home {
		if c := colors[t.ID]; c != "" {
			plan[idx] = c
		}
	}
	r.PlanColor = plan
	return r
}

// withSharedHomeColors gives plan categories that share ONE home tier one
// colour: that of the lowest-index one (its PlanColor, else the plan's own).
// They are one category of the date, sold under one name and price, so the
// legend has one row and one swatch for all of them.
func (r seatCategoryResolution) withSharedHomeColors(g seating.Geometry) seatCategoryResolution {
	cats := append([]seating.Category(nil), g.Categories...)
	sort.SliceStable(cats, func(i, j int) bool { return cats[i].Index < cats[j].Index })

	plan := make(map[int]string, len(r.PlanColor)+len(r.Home))
	for idx, c := range r.PlanColor {
		plan[idx] = c
	}
	lead := make(map[uuid.UUID]string, len(r.Home))
	for _, cat := range cats {
		tier, ok := r.Home[cat.Index]
		if !ok {
			continue
		}
		if c, seen := lead[tier.ID]; seen {
			plan[cat.Index] = c
			continue
		}
		c := plan[cat.Index]
		if c == "" {
			c = cat.Color
		}
		lead[tier.ID] = c
	}
	r.PlanColor = plan
	return r
}

// EffectiveIndex returns the category index a seat shows: the override when
// the seat was repainted, otherwise its plan category.
func (r seatCategoryResolution) EffectiveIndex(seatKey string, planIndex int) int {
	if idx, ok := r.SeatIndex[seatKey]; ok {
		return idx
	}
	return planIndex
}

// CategoryTiers maps every category index, plan or synthetic, to the tier it
// shows.
func (r seatCategoryResolution) CategoryTiers() map[int]gen.TicketTierRow {
	out := make(map[int]gen.TicketTierRow, len(r.Home)+len(r.Extra))
	for idx, t := range r.Home {
		out[idx] = t
	}
	for _, e := range r.Extra {
		out[e.Index] = e.Tier
	}
	return out
}

// Categories returns the geometry's categories followed by the synthetic ones,
// ordered by index, so a renderer can walk one list.
func (r seatCategoryResolution) Categories(g seating.Geometry) []seating.Category {
	out := append([]seating.Category(nil), g.Categories...)
	for i := range out {
		if c := r.PlanColor[out[i].Index]; c != "" {
			out[i].Color = c
		}
	}
	for _, e := range r.Extra {
		out = append(out, seating.Category{Index: e.Index, Name: e.Tier.Name, Color: e.Color})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out
}
