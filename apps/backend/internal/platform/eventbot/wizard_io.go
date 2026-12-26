package eventbot

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat/money"
)

// SaveIO is what the save needs from arena-api.
type SaveIO interface {
	MediaSignedURL(ctx context.Context, jwt, mediaID string) (string, error)
	ImportEventBundle(ctx context.Context, jwt string, orgID uuid.UUID, req bil24compat.ImportSessionRequest) (ImportResult, error)
	EventWriter
}

// BuildBundle maps one date of the draft onto an event-bundle request
// (logic doc §4). actionID is the event's compat id from the first date's
// response (0 for the first date); posterURL is the poster's download URL
// ("" when there is no poster); externalRef is the date's idempotency key.
//
// The categories are the date's own (DraftSession.Tickets) when it has them,
// else the draft's. A date that exists is existingDateBundle; a date added to
// an existing event joins it by its arena id and never carries the event's
// description, poster, age or brand (wizard_event_save.go writes those).
func BuildBundle(d *Draft, idx int, actionID int64, posterURL, externalRef string) bil24compat.ImportSessionRequest {
	s := d.Sessions[idx]
	if s.SessionID != "" {
		return existingDateBundle(d, idx)
	}
	tk := withoutTierIDs(*d.ticketsOf(idx))
	loc, zoned := zoneOf(VenueRef{Timezone: s.Timezone})
	req := bil24compat.ImportSessionRequest{
		Source:      bil24compat.SourceArena,
		ExternalRef: externalRef,
		Action: bil24compat.ImportSessionAction{
			ActionID:     actionID,
			ArenaEventID: d.Event.EventID,
			ActionName:   d.Event.Name,
		},
		ActionEvent: bil24compat.ImportSessionActionEvent{
			Day:      DisplayDate(s.Date),
			Time:     s.Time,
			Currency: d.currencyOrGuess(),
		},
		Venue:   bil24compat.ImportSessionVenue{ArenaVenueID: s.VenueID, VenueName: s.VenueName},
		Publish: d.Publish,
	}
	if d.Mode != ModeEdit {
		promoter := d.Event.PromoterID // "" = the organization itself
		req.Action.Age, req.Action.BigPosterURL, req.Action.PromoterID = d.Event.Age, posterURL, &promoter
		req.Action.Description, req.Action.DescriptionFormat = d.bundleDescription()
	}
	// Sales end and doors open (migration 0128): offsets from the start,
	// sent as instants in the venue's zone.
	// Without the zone they stay out and the import takes the start.
	if day, err := time.ParseInLocation("2006-01-02 15:04", s.Date+" "+s.Time, loc); err == nil && zoned {
		req.ActionEvent.SellEndTime, req.ActionEvent.DoorsOpenTime = saleTimesOnWire(day, s)
	}
	for _, c := range d.Channels {
		req.ChannelIDs = append(req.ChannelIDs, c.ID)
	}
	if ext := d.extOf(idx); ext != nil {
		// A partner box office sells this date: the bundle carries the block and
		// no categories.
		req.ActionEvent.ExternalSale = externalWire(ext, d.currencyOrGuess())
		return req
	}
	if s.seated() {
		// A date sold by a seating plan: the plan binds the places, the bundle
		// only prices the categories (S1b). Nothing else of the ticket part
		// applies: no chain, no schedule, no quantities.
		req.ActionEvent.ArenaSeatingPlanVersionID = s.PlanVersionID
		req.CategoryList = seatedCategories(tk)
		return req
	}
	req.CategoryList = saleCategories(tk, s.Capacity, loc)
	return req
}

// existingDateBundle changes the categories, the partner box office or the
// currency of a date that exists, and nothing else: the bundle names the
// date by its arena id and leaves out its day, time, venue, sales end and
// doors, which the import then keeps. The date keeps the key it was created
// under, so no externalRef is sent.
//
// A category is addressed by the date's own arenaTierId: the import refuses
// an id of another date (422 import.invalid_category).
func existingDateBundle(d *Draft, idx int) bil24compat.ImportSessionRequest {
	s := d.Sessions[idx]
	currency := d.dateCurrency(idx)
	req := bil24compat.ImportSessionRequest{
		Source: bil24compat.SourceArena,
		// The import wants a name: the one the event has.
		Action:      bil24compat.ImportSessionAction{ArenaEventID: d.Event.EventID, ActionName: d.Event.Name},
		ActionEvent: bil24compat.ImportSessionActionEvent{ArenaSessionID: s.SessionID, Currency: currency},
	}
	tk := cloneTickets(*d.ticketsOf(idx))
	switch {
	case s.External != nil:
		req.ActionEvent.ExternalSale = externalWire(s.External, currency)
	case !s.Dirty:
		req.CategoryList = keptCategories(tk, s.seated())
	case s.seated():
		req.CategoryList = seatedCategories(tk)
	default:
		loc, _ := zoneOf(VenueRef{Timezone: s.Timezone}) // known: a date without a zone is not Dirty
		req.CategoryList = storedSale(tk, d.siteTickets(idx), s.Capacity, loc)
		if sw, closes := d.placeSwapOf(idx); closes {
			for i := range req.CategoryList {
				req.CategoryList[i].Availability = i32(sw.Places[i])
			}
		}
	}
	return req
}

// storedSale is saleCategories for a date that has these categories already.
func storedSale(tk, site DraftTickets, capacity int, loc *time.Location) []bil24compat.ImportSessionCategory {
	list := saleCategories(tk, capacity, loc)
	if tk.Mode != ModeParallel && len(list) > 0 && tk.Categories[0].TierID != "" {
		// The person is not asked for the places of the date: they stay.
		list[0].Availability = 0
		for i := 0; tk.Mode == ModeSequence && i <= site.Selling && i < len(list); i++ {
			list[i].SellStartTime = "" // on sale already, or has been
		}
	}
	return list
}

// keptCategories repeats a date's categories without changing any of them,
// for a bundle that changes only the currency: the id, the name and the base
// price. The import keeps what a category does not name: its price windows,
// its place in a line, its limit, its sale window, its places and its flags.
func keptCategories(tk DraftTickets, seated bool) []bil24compat.ImportSessionCategory {
	var out []bil24compat.ImportSessionCategory
	for _, c := range tk.Categories {
		out = append(out, bil24compat.ImportSessionCategory{
			ArenaTierID:       c.TierID,
			CategoryPriceName: c.Name,
			Price:             money.Major(c.PriceMinor),
			Placement:         seated && !c.GA,
		})
	}
	return out
}

// saleCategories is the categories of a date without a seating plan, in full.
// capacity is the places of the date, for one category and for categories
// sold in turn.
func saleCategories(tk DraftTickets, capacity int, loc *time.Location) []bil24compat.ImportSessionCategory {
	startOfDay := func(iso string) time.Time {
		t, _ := time.Parse(isoLayout, iso)
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	}
	var list []bil24compat.ImportSessionCategory
	minusOne := -1
	zero := int32(0)
	empty := []bil24compat.ImportPriceWindow{}
	switch tk.Mode {
	case ModeSingle:
		if len(tk.Categories) == 0 {
			break
		}
		c := tk.Categories[0]
		windows := []bil24compat.ImportPriceWindow{}
		for i, step := range tk.Schedule {
			w := bil24compat.ImportPriceWindow{ValidFrom: startOfDay(step.From).Format(time.RFC3339), Price: money.Major(step.PriceMinor)}
			if i+1 < len(tk.Schedule) {
				w.ValidTo = startOfDay(tk.Schedule[i+1].From).Format(time.RFC3339)
			}
			windows = append(windows, w)
		}
		list = []bil24compat.ImportSessionCategory{{
			ArenaTierID:       c.TierID,
			CategoryPriceName: c.Name,
			Price:             money.Major(c.PriceMinor),
			Availability:      i32(capacity),
			NextCategoryIndex: &minusOne,
			PriceSchedule:     &windows,
		}}
	case ModeParallel:
		for _, c := range tk.Categories {
			list = append(list, bil24compat.ImportSessionCategory{
				ArenaTierID:       c.TierID,
				CategoryPriceName: c.Name,
				Price:             money.Major(c.PriceMinor),
				Availability:      i32(c.Places),
				NextCategoryIndex: &minusOne,
				PriceSchedule:     &empty,
				IsAddon:           addonFlag(c),
				Admits:            admitsFlag(c),
			})
		}
	case ModeSequence:
		n := len(tk.Categories)
		for i, c := range tk.Categories {
			cat := bil24compat.ImportSessionCategory{
				ArenaTierID:       c.TierID,
				CategoryPriceName: c.Name,
				Price:             money.Major(c.PriceMinor),
				PriceSchedule:     &empty,
			}
			if i == 0 {
				cat.Availability = i32(capacity)
			}
			if i+1 < n {
				next := i + 1
				cat.NextCategoryIndex = &next
				if c.SellLimit > 0 {
					limit := i32(c.SellLimit)
					cat.SellLimit = &limit
				} else {
					cat.SellLimit = &zero
				}
				if c.SellUntil != "" {
					// Inclusive day: the step ends when the next day begins.
					end := startOfDay(c.SellUntil).AddDate(0, 0, 1)
					cat.SellEndTime = end.Format(time.RFC3339)
					// The next category opens at that instant only when this
					// one has no count limit; with a limit it may open earlier.
					if c.SellLimit == 0 {
						list = append(list, cat)
						continue
					}
				}
			} else {
				cat.NextCategoryIndex = &minusOne
				cat.SellLimit = &zero
			}
			list = append(list, cat)
		}
		// Second pass: a category that follows a date-only step starts at
		// that step's end.
		for i := 1; i < len(list); i++ {
			prev := tk.Categories[i-1]
			if prev.SellUntil != "" && prev.SellLimit == 0 {
				list[i].SellStartTime = list[i-1].SellEndTime
			}
		}
	}
	return list
}

// seatedCategories prices the categories of a date sold by a seating plan. A
// new date names each plan category by its index; an existing one by the
// arena id of its category. A schedule and a chain are left as stored (nil), and
// only a standing zone carries a quantity: seats belong to the plan.
func seatedCategories(tk DraftTickets) []bil24compat.ImportSessionCategory {
	var out []bil24compat.ImportSessionCategory
	for _, c := range tk.Categories {
		cat := bil24compat.ImportSessionCategory{
			ArenaTierID:       c.TierID,
			CategoryPriceName: c.Name,
			Price:             money.Major(c.PriceMinor),
			Placement:         !c.GA,
		}
		if c.GA && c.TierID == "" {
			// The places of an existing category are not changed here.
			cat.Availability = i32(c.Places)
		}
		if c.TierID == "" && c.PlanIndex > 0 {
			idx := c.PlanIndex
			cat.PlanCategoryIndex = &idx
		}
		if c.TierID == "" && c.Extra {
			// A price category added over the plan's own: no places until
			// the organizer paints seats into it.
			cat.PlanExtra, cat.Placement = true, true
		}
		cat.Color = c.Color
		cat.IsAddon = addonFlag(c)
		cat.Admits = admitsFlag(c)
		out = append(out, cat)
	}
	return out
}

// addonFlag is the add-on flag of a parallel category on the wire: set when
// it is an add-on, and an explicit false for an existing category (the draft
// read it back on "Edit", so a cleared mark must reach the server); a new
// main category sends nothing, as before migration 0197.
func addonFlag(c DraftCategory) *bool {
	if !c.Addon && c.TierID == "" {
		return nil
	}
	v := c.Addon
	return &v
}

// admitsFlag is whether a category's tickets admit, on the wire (migration
// 0238): false for goods, an explicit true for an existing category (so a
// cleared mark reaches the server), nothing for a new entry category.
func admitsFlag(c DraftCategory) *bool {
	if !c.Goods && c.TierID == "" {
		return nil
	}
	v := !c.Goods
	return &v
}

// allAddon reports a list of categories that are all add-ons: a date needs
// at least one main category to sell them with.
func allAddon(cats []DraftCategory) bool {
	for _, c := range cats {
		if !c.Addon {
			return false
		}
	}
	return len(cats) > 0
}

// i32 narrows a place count for the wire; ParseCount already caps counts
// at maxCount, so this can never overflow.
func i32(n int) int32 {
	if n > maxCount {
		return maxCount
	}
	if n < 0 {
		return 0
	}
	return int32(n) // #nosec G115 -- bounded above by maxCount
}

// SaveOutcome is what happened when the draft was saved.
type SaveOutcome struct {
	Done bool
	// FailedIdx is the date that was refused, eventFailed for the event itself.
	FailedIdx int
	// Unknown: no answer came, so the date may be on the site.
	Unknown  bool
	Reason   string
	Warnings []string
}

// eventFailed is SaveOutcome.FailedIdx when the event's own parts were refused.
const eventFailed = -1

// Save posts every date of the draft that is not saved yet, in order, and
// records progress in d.Saved so a retry sends only what is missing. The
// first date of a new event creates it; the others join it through its
// actionId. An edited event (ModeEdit) is addressed by its arena ids: its own
// parts are written first (wizard_event_save.go), then the dates sendPlan names.
//
// A date is stored in the draft with its key before it is sent, and a date
// without an answer is settled before anything else is
// (wizard_unknown.go). draftID is the draft's part of the keys.
func (w *Wizard) Save(ctx context.Context, io SaveIO, ws WizSession, d *Draft, draftID string) SaveOutcome {
	if p := d.Saved.Pending; p != nil {
		i := d.dateOfRef(p.Ref)
		if res := w.settle(ctx, io, ws, d, true); res.Open || res.Refused+res.Stopped != "" {
			return SaveOutcome{FailedIdx: i, Unknown: res.Open, Reason: res.Refused + res.Stopped}
		}
	}
	if len(d.Saved.Sessions) < len(d.Sessions) {
		d.Saved.Sessions = append(d.Saved.Sessions, make([]SavedSession, len(d.Sessions)-len(d.Saved.Sessions))...)
	}
	if err := w.saveEventParts(ctx, io, ws, d); err != nil {
		d.Saved.LastReason = w.saveReason(ws.Locale, err)
		d.refreshChanged()
		return SaveOutcome{FailedIdx: eventFailed, Reason: d.Saved.LastReason}
	}
	plan := d.sendPlan()
	posterURL := w.posterURL(ctx, io, ws, d)
	for i := range d.Sessions {
		if d.Saved.Sessions[i].Done || !plan[i] {
			continue
		}
		if why := w.refusal(ws.Locale, d, i); why != "" {
			d.Saved.LastReason = why
			d.refreshChanged()
			return SaveOutcome{FailedIdx: i, Reason: why}
		}
		ref := ""
		if d.Sessions[i].SessionID == "" {
			ref = d.refOf(ws.OrgID, draftID, i)
			turned, err := w.readStatus(ctx, io, ws, d)
			if err != nil || turned {
				d.Saved.LastReason = w.texts.T(ws.Locale, "bot.wz.published_meanwhile", nil)
				if err != nil {
					d.Saved.LastReason = w.saveReason(ws.Locale, err)
				}
				d.refreshChanged()
				return SaveOutcome{FailedIdx: i, Reason: d.Saved.LastReason}
			}
		}
		req := BuildBundle(d, i, d.Saved.ActionID, posterURL, ref)
		if ref != "" {
			d.Saved.Pending = &PendingSend{Ref: ref, Bundle: req}
			if ws.keep != nil {
				if err := ws.keep(ctx, d); err != nil {
					d.Saved.Pending = nil
					return SaveOutcome{FailedIdx: i, Reason: w.texts.T(ws.Locale, "bot.error_generic", nil)}
				}
			}
		}
		res, err := send(ctx, io, ws, req)
		if err != nil {
			d.Saved.LastReason = w.saveReason(ws.Locale, err)
			unknown := !refusedByServer(err)
			if unknown && ref != "" {
				if found := w.settle(ctx, io, ws, d, false); found.Found && !found.Open {
					return w.Save(ctx, io, ws, d, draftID) // the date is there: on with the rest
				}
			} else if ref != "" {
				d.Saved.Pending = nil
				_ = w.settle(ctx, io, ws, d, false) // an event created in part goes on as an edit
			}
			// What did go out is now what the site has: the card lists only
			// what is still to send.
			d.refreshChanged()
			return SaveOutcome{FailedIdx: i, Unknown: unknown, Reason: d.Saved.LastReason}
		}
		if ref != "" {
			w.recordAnswer(ws, d, ref, res)
		} else {
			d.Saved.Sessions[i] = SavedSession{SessionID: res.SessionID, Done: true}
			if d.Saved.EventID == "" {
				d.Saved.ActionID, d.Saved.EventID = res.CompatIDs.ActionID, res.EventID
			}
			d.recordSaved(i)
			d.recordSavedStamp(res.EventUpdatedAt)
			w.keepWarnings(ws.Locale, d, res)
		}
		w.linkNewEventSeries(ctx, io, ws, d) // the tour of a new event (L-2)
	}
	d.foldCurrency()
	d.Saved.LastReason = ""
	return SaveOutcome{Done: true, Warnings: d.Saved.Warnings}
}

func (w *Wizard) saveReason(loc string, err error) string {
	if IsAPIError(err, http.StatusForbidden) {
		return w.texts.T(loc, "bot.wz.err_forbidden", nil)
	}
	var ae *APIError
	if errors.As(err, &ae) && (ae.Code == "import.invalid_description" || ae.Code == "event.invalid_description") {
		// A refused description: the organizer reads a text of the bot, by the
		// reason, never the English message of the API.
		return w.texts.T(loc, descriptionRefusalKey(ae.Reason), nil)
	}
	if errors.As(err, &ae) && ae.Code == "import.duplicate_category" {
		return w.texts.T(loc, "bot.wz.err_cat_same_name", nil)
	}
	if errors.As(err, &ae) && ae.Message != "" {
		return Esc(ae.Message)
	}
	return w.texts.T(loc, "bot.error_generic", nil)
}

// warningText maps an import warning code onto an organizer-facing line;
// codes that mean nothing to an operator ("" ) are dropped.
func (w *Wizard) warningText(loc, code string) string {
	switch strings.TrimPrefix(code, "import.") {
	case "channel_publication_skipped":
		return w.texts.T(loc, "bot.wz.warn_channel_publication_skipped", nil)
	case "hosted_page_enabled":
		return w.texts.T(loc, "bot.wz.warn_hosted_page_enabled", nil)
	case "venue_timezone_kept":
		return w.texts.T(loc, "bot.wz.warn_venue_timezone_kept", nil)
	case "category_sold_out":
		return w.texts.T(loc, "bot.wz.warn_category_sold_out", nil)
	case "session_left_draft":
		return w.texts.T(loc, "bot.wz.warn_session_left_draft", nil)
	case "category_repeated":
		return w.texts.T(loc, "bot.wz.warn_category_repeated", nil)
	case "publish_skipped":
		return w.texts.T(loc, "bot.wz.warn_publish_skipped", nil)
	case "poster_skipped":
		return w.texts.T(loc, "bot.wz.warn_poster_skipped", nil)
	case "currency_locked":
		return w.texts.T(loc, "bot.wz.warn_currency_locked", nil)
	case "tier_not_in_payload":
		return w.texts.T(loc, "bot.wz.warn_tier_not_in_payload", nil)
	}
	return ""
}

// EnsureChannels guards a NEW event that is about to be published against
// having no sales channel, which makes it "published" with no public page and
// no word to the organizer (a copy of an event starts with no channels, and
// with two or more to choose from and nothing remembered it went straight to
// the summary, 2026-10-07). A single channel is taken on its own; with several
// the draft is sent to the channel question and askChannels is true.
func (w *Wizard) EnsureChannels(ctx context.Context, ws WizSession, d *Draft) (askChannels bool, err error) {
	if d.Mode == ModeEdit || !d.Publish || len(d.Channels) > 0 {
		return false, nil
	}
	channels, err := w.refs.Channels(ctx, ws.JWT, ws.OrgID)
	if err != nil {
		return false, err
	}
	switch {
	case len(channels) == 1:
		d.Channels = channels
	case len(channels) > 1:
		d.History = nil
		d.Scratch.ReturnToSummary = false
		d.Step = stXChannels
		return true, nil
	}
	return false, nil
}

// RememberDefaults folds the draft's answers into the account's defaults.
func RememberDefaults(def Defaults, d *Draft) Defaults {
	def.Age = d.Event.Age
	def.PromoterID, def.PromoterName = d.Event.PromoterID, d.Event.PromoterName
	if len(d.Sessions) > 0 {
		s := d.Sessions[len(d.Sessions)-1]
		def.CountryID, def.CountryName, def.CountryISO2 = s.CountryID, s.CountryName, s.CountryISO2
		def.CityID, def.CityName = s.CityID, s.CityName
		def.VenueID, def.VenueName, def.Timezone, def.Capacity = s.VenueID, s.VenueName, s.Timezone, s.Capacity
	}
	def.Currency = d.Currency
	if len(d.Channels) > 0 {
		def.Channels = d.Channels
	}
	return def
}

// DecodeDefaults reads the stored defaults; an unreadable blob is empty.
func DecodeDefaults(raw json.RawMessage) Defaults {
	var def Defaults
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &def)
	}
	return def
}

func decodeJSON(raw []byte, out any) error {
	return json.Unmarshal(raw, out)
}
