package eventbot

// wizard_load.go — "Edit" and "Repeat as new": an existing event is read
// back from arena (never from what was typed last time — a price changed in
// the admin, a chain that already handed over, all of it is visible) and
// turned into a draft (logic doc §5). The same draft with the ids stripped
// and the dates cleared is the copy.

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// EditIO is what loading an event needs from arena-api.
type EditIO interface {
	GetEvent(ctx context.Context, jwt string, eventID uuid.UUID) (openapi.EventItem, error)
	ListSessions(ctx context.Context, jwt string, orgID, eventID uuid.UUID) ([]openapi.SessionItem, error)
	// TiersWithLinks lists a session's categories and fails when the links
	// between them could not be read: "no links" must mean there are none.
	TiersWithLinks(ctx context.Context, jwt string, orgID, eventID, sessionID uuid.UUID) ([]openapi.TicketTierItem, error)
	TierPriceSchedule(ctx context.Context, jwt string, orgID, eventID, sessionID, tierID uuid.UUID) ([]openapi.TierPriceWindow, error)
	SmartPriceRules(ctx context.Context, jwt string, orgID, sessionID uuid.UUID) ([]openapi.SmartPriceRule, error)
}

// ErrNotEditable is returned for an event the wizard cannot represent: a
// session with a seating plan (the bot only knows general admission) or an
// event with no sessions at all.
var ErrNotEditable = errors.New("eventbot: event cannot be edited from the bot")

// LoadEventDraft reads the event and builds a ModeEdit draft positioned at
// the edit card. Every date carries its own categories, read from that
// date's tiers with their own ids (two dates of one event may sell different
// categories); Draft.Tickets mirrors the first date. The returned notes are
// things the person should know before saving (e.g. that the dates carry
// different categories, which are then changed date by date).
func (w *Wizard) LoadEventDraft(ctx context.Context, io EditIO, ws WizSession, eventID uuid.UUID) (*Draft, []string, error) {
	ev, err := io.GetEvent(ctx, ws.JWT, eventID)
	if err != nil {
		return nil, nil, err
	}
	if ev.OrgId != ws.OrgID {
		return nil, nil, ErrNotEditable
	}
	sessions, err := io.ListSessions(ctx, ws.JWT, ws.OrgID, eventID)
	if err != nil {
		return nil, nil, err
	}
	live := sessions[:0:0]
	for _, s := range sessions {
		if string(s.Status) == "cancelled" {
			continue
		}
		live = append(live, s)
	}
	if len(live) == 0 {
		return nil, nil, ErrNotEditable
	}
	sort.SliceStable(live, func(i, j int) bool { return live[i].StartAt.Before(live[j].StartAt) })

	ids := make([]string, 0, len(live))
	for _, s := range live {
		ids = append(ids, s.VenueId.String())
	}
	byVenue, err := w.venuesOf(ctx, ws, ids)
	if err != nil {
		return nil, nil, err
	}
	countries, err := w.refs.Countries(ctx, ws.JWT, ws.Locale)
	if err != nil {
		return nil, nil, err
	}
	byISO := map[string]RefItem{}
	for _, c := range countries {
		byISO[strings.ToUpper(c.ISO2)] = c
	}

	d := &Draft{Version: draftSchemaVersion, Key: newDraftKey(), Mode: ModeEdit, Step: stEditMenu}
	d.Event = draftEventOf(ev)
	d.Publish = string(ev.Status) == "published"

	var notes []string
	for i, s := range live {
		v := byVenue[s.VenueId.String()]
		ds := siteDateOf(s, v)
		if c, ok := byISO[strings.ToUpper(v.CountryISO2)]; ok {
			ds.CountryID, ds.CountryName, ds.CountryISO2, ds.Currency = c.ID, c.Name, c.ISO2, c.Currency
		}
		if i == 0 {
			d.Currency = s.Currency
		}
		if ds.External != nil {
			// A partner box office sells this date: it owns no categories, and the
			// card shows the box office instead of them.
			if d.External == nil {
				d.External = ds.External.clone()
			}
			none := DraftTickets{}
			if i == 0 {
				d.Tickets = DraftTickets{}
			}
			ds.Tickets = &none
			d.Sessions = append(d.Sessions, ds)
			continue
		}
		loc, zoned := zoneOf(v)
		own, places, err := readTickets(ctx, io, ws, eventID, s, loc, zoned)
		if err != nil {
			return nil, nil, err
		}
		if places > 0 {
			ds.Capacity = places
		}
		if !hasCategories(own) {
			if i == 0 {
				return nil, nil, ErrNotEditable
			}
			// A later date with no category yet: it sells nothing until one
			// is given to it, in the first date's mode.
			own = DraftTickets{Mode: d.Tickets.Mode}
		}
		if i == 0 {
			d.Tickets = cloneTickets(own)
		}
		ds.Tickets = &own
		d.Sessions = append(d.Sessions, ds)
	}
	d.Cur = len(d.Sessions) - 1
	// What every undo on the card goes back to (wizard_undo.go).
	d.Loaded = snapshotLoaded(d)
	if d.ticketsDiffer() {
		notes = append(notes, w.texts.T(ws.Locale, "bot.wz.edit_tickets_differ", nil))
	}
	if d.anyWebOnly() {
		notes = append(notes, w.texts.T(ws.Locale, "bot.wz."+d.lockedKey("web_only_note", "no_zone_note"), nil))
	}
	return d, notes, nil
}

// loadSeatedTickets reads the categories of a date sold by a seating plan: one
// parallel category per tier, each with the arena id the bundle addresses it
// by. A tier's current price is read as it stands; a schedule is left alone
// (the bundle sends none for a seated date).
func loadSeatedTickets(tiers []openapi.TicketTierItem) DraftTickets {
	sort.SliceStable(tiers, func(i, j int) bool { return tiers[i].SortOrder < tiers[j].SortOrder })
	out := DraftTickets{Mode: ModeParallel}
	for _, t := range tiers {
		c := DraftCategory{TierID: t.Id.String(), Name: t.Name, PriceMinor: t.PriceAmount, GA: t.Kind == nil || *t.Kind != "seated", Addon: t.IsAddon != nil && *t.IsAddon}
		loadAdmits(&c, t)
		if t.Capacity != nil {
			c.Places = int(*t.Capacity)
		}
		out.Categories = append(out.Categories, c)
	}
	return out
}

// CopyDraft turns a loaded event into a fresh ModeCreate draft: the ids are
// stripped, the dates cleared, and the wizard resumes at the first date —
// "repeat as new", the organizer's most frequent operation.
func CopyDraft(src *Draft) *Draft {
	d := *src
	d.Mode = ModeCreate
	d.Key, d.Untouched, d.Created, d.Old, d.OldRefs = newDraftKey(), true, false, false, nil
	d.Step = stSDate
	d.History = nil
	d.Event.EventID, d.Event.UpdatedAt = "", ""
	d.Sessions = nil
	d.Cur = 0
	d.External = src.External.clone() // a copy keeps who sells the tickets
	// A copy sells one set of categories on every date: the first date's.
	d.Tickets = DraftTickets{}
	if copied, _, ok := copyOfTickets(src.Tickets); ok && !src.copyAsksTickets() {
		d.Tickets = copied
	}
	d.Changed = nil
	d.Loaded = nil
	d.Channels = nil
	d.Publish = true
	// The tickets and the rest are already there: once the dates are in, the
	// wizard shows the summary, where any part can still be changed.
	d.Scratch = DraftScratch{ReturnToSummary: !src.copyAsksTickets()}
	d.Saved = DraftSaved{}
	return &d
}

// copyAsksTickets reports an event whose copy is asked for its tickets anew:
// the categories of a seating plan belong to the plan, and a set the bot would
// copy in part is entered anew (copyOfTickets).
func (d *Draft) copyAsksTickets() bool {
	if d.anySeated() {
		return true
	}
	_, _, ok := copyOfTickets(d.Tickets)
	return hasCategories(d.Tickets) && !ok
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
