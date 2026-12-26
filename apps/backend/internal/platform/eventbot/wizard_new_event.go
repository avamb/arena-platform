package eventbot

// wizard_new_event.go — the life of a NEW event's draft between its first
// answer and the moment everything of it is on the site.
//
//   - Every draft has a random key of its own (Draft.Key), and every date it
//     adds is saved under "tg:<org>:<key>:<key of the date>"
//     (wizard_unknown.go), so a repeated save of one draft writes the same
//     dates and another draft never does.
//   - A save of a new event that stopped after its first date turns the draft
//     into an edit of the event it created (followCreated). From there the
//     rules of an edit apply: a correction reaches the dates that are on the
//     site, their time is left alone and they are read again before a write.
//   - An unfinished draft is never replaced without a question
//     (wizardOpenEvent).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/richtext"
)

// newDraftKey is the key of one draft: random, so no two drafts share it.
func newDraftKey() string { return uuid.NewString() }

// createdPartly reports a new event that is on the site only in part.
func (d *Draft) createdPartly() bool {
	return d.Saved.EventID != "" && (d.Mode != ModeEdit || d.Created)
}

// holdsWork reports whether replacing the draft would lose something the
// person entered.
func (d *Draft) holdsWork() bool {
	switch {
	case d.Step == stDone:
		return false
	case d.Mode == ModeEdit:
		if d.Scratch.Edit != "" {
			// A date or categories being entered are work too.
			return len(d.History) > 0 || len(d.changes()) > 0
		}
		return d.publishable()
	}
	return !d.Untouched
}

// followCreated turns the draft of a new event that is on the site in part
// into an edit of that event. The dates keep their positions. On an error the
// draft is as it was. The notes are what the person has to know: a date that
// is at another time on the site, an event that is not there any more.
//
// The draft is not changed while an answer is missing (wizard_unknown.go), so
// what is on the site is what it said. A draft of an older version (Old) may
// hold corrections the site does not have: they become changes of the edit.
// The time and the place of a date are the site's either way.
func (w *Wizard) followCreated(ctx context.Context, io EditIO, ws WizSession, d *Draft) ([]string, error) {
	if d.Mode == ModeEdit || d.Saved.EventID == "" {
		return nil, nil
	}
	eventID, err := uuid.Parse(d.Saved.EventID)
	if err != nil {
		return nil, err
	}
	_, err = io.GetEvent(ctx, ws.JWT, eventID)
	if eventGone(err) {
		// The event was deleted: what the draft holds is a new event again.
		d.Saved, d.Key = DraftSaved{}, newDraftKey()
		for i := range d.Sessions {
			d.Sessions[i].Ref = ""
		}
		return []string{w.texts.T(ws.Locale, "bot.wz.created_deleted", nil)}, nil
	}
	if err != nil {
		return nil, err
	}
	site, err := w.loadCreated(ctx, io, ws, eventID)
	if err != nil {
		return nil, err
	}
	corrected := d.Old
	var notes []string
	at := map[string]int{}
	for i, s := range site.Sessions {
		at[s.SessionID] = i
	}
	used := map[int]bool{}
	// onSite is a date of the draft as the site has it.
	onSite := func(mine *DraftSession, i int) DraftSession {
		used[i] = true
		out := site.Sessions[i]
		if mine == nil {
			return out
		}
		out.CountryID, out.CountryName, out.CityName = mine.CountryID, mine.CountryName, mine.CityName
		out.PlanName, out.Ref = mine.PlanName, mine.Ref
		if mine.VenueID != out.VenueID || mine.Date != out.Date || mine.Time != out.Time {
			was, now := w.dateWords(ws.Locale, *mine, out)
			notes = append(notes, w.texts.T(ws.Locale, "bot.wz.fresh_moved", map[string]any{"Old": was, "Now": now}))
		}
		tk := mine.Tickets
		if tk == nil {
			tk = &d.Tickets
		}
		if !corrected || out.External != nil || out.seated() || out.Tickets.WebOnly || !hasCategories(*tk) || sameSiteTickets(*tk, *out.Tickets) {
			return out
		}
		t := cloneTickets(*tk)
		if t.Mode == ModeSingle && len(t.Categories) == 1 && len(out.Tickets.Categories) == 1 {
			t.Categories[0].TierID = out.Tickets.Categories[0].TierID
		} else {
			bindTierIDs(&t, *out.Tickets)
		}
		if n := placesOf(t); t.Mode == ModeParallel && n > 0 {
			out.Capacity = n
		}
		out.Tickets, out.Dirty = &t, true
		return out
	}

	var dates []DraftSession
	var saved []SavedSession
	for i := 0; i < len(d.Sessions) || i < len(d.Saved.Sessions); i++ {
		var mine *DraftSession
		if i < len(d.Sessions) && d.Sessions[i].VenueID != "" {
			s := d.Sessions[i]
			if s.Tickets == nil {
				t := cloneTickets(d.Tickets)
				s.Tickets = &t
			}
			mine = &s
		}
		if i < len(d.Saved.Sessions) && d.Saved.Sessions[i].SessionID != "" {
			rec := d.Saved.Sessions[i]
			p, live := at[rec.SessionID]
			switch {
			case live:
				dates = append(dates, onSite(mine, p))
			default:
				// Cancelled or deleted elsewhere: it only keeps its place.
				gone := DraftSession{SessionID: rec.SessionID, Gone: true}
				if mine != nil {
					gone = *mine
					gone.SessionID, gone.Gone = rec.SessionID, true
				}
				dates = append(dates, gone)
			}
			rec.Done = !dates[len(dates)-1].Dirty
			saved = append(saved, rec)
			continue
		}
		if mine == nil {
			dates, saved = append(dates, DraftSession{Gone: true}), append(saved, SavedSession{})
			continue
		}
		dates, saved = append(dates, *mine), append(saved, SavedSession{})
	}
	for i, s := range site.Sessions {
		if !used[i] {
			dates, saved = append(dates, s), append(saved, SavedSession{SessionID: s.SessionID})
		}
	}

	event := site.Event
	if corrected {
		mine := d.Event
		if mine.Name != "" {
			event.Name = mine.Name
		}
		if mine.Age != "" {
			event.Age = mine.Age
		}
		event.PromoterID, event.PromoterName = mine.PromoterID, mine.PromoterName
		if mine.PosterMediaID != "" {
			event.PosterMediaID, event.PosterW, event.PosterH = mine.PosterMediaID, mine.PosterW, mine.PosterH
		}
		if draftART(mine) != draftART(event) {
			event.Description, event.DescriptionFormat = mine.Description, mine.DescriptionFormat
		}
	}
	event.SeriesID, event.SeriesName = d.Event.SeriesID, d.Event.SeriesName

	d.Mode, d.Created, d.Old = ModeEdit, true, false
	d.Event, d.Loaded, d.Publish = event, site.Loaded, site.Publish
	d.Sessions, d.Saved.Sessions = dates, saved
	switch {
	case site.Currency == "":
		d.Loaded.Currency = d.Currency // no date of it sells anything
	case !corrected || d.Currency == "":
		d.Currency = site.Currency
	}
	d.Tickets = cloneTickets(*d.ticketsOf(d.firstLive()))
	d.Cur = len(d.Sessions) - 1
	d.Scratch, d.History, d.Step = DraftScratch{}, nil, stEditMenu
	d.refreshChanged()
	return notes, nil
}

// loadCreated is LoadEventDraft that also reads an event none of whose dates
// is left: the draft then has no date on the site, and the person adds one or
// opens the event.
func (w *Wizard) loadCreated(ctx context.Context, io EditIO, ws WizSession, eventID uuid.UUID) (*Draft, error) {
	site, _, err := w.LoadEventDraft(ctx, io, ws, eventID)
	if !errors.Is(err, ErrNotEditable) {
		return site, err
	}
	ev, gErr := io.GetEvent(ctx, ws.JWT, eventID)
	if gErr != nil {
		return nil, gErr
	}
	sessions, sErr := io.ListSessions(ctx, ws.JWT, ws.OrgID, eventID)
	if sErr != nil {
		return nil, sErr
	}
	for _, s := range sessions {
		if string(s.Status) != "cancelled" {
			return nil, err
		}
	}
	if ev.OrgId != ws.OrgID {
		return nil, err
	}
	e := draftEventOf(ev)
	return &Draft{Event: e, Publish: string(ev.Status) == "published", Loaded: &DraftLoaded{Event: e, Dates: map[string]DraftLoadedDate{}}}, nil
}

func draftART(e DraftEvent) string {
	format := richtext.FormatText
	if e.DescriptionFormat == richtext.FormatART {
		format = richtext.FormatART
	}
	return normalizedART(e.Description, format, richtext.ProfileDescription)
}

// changesSite reports a change of what is on the site already: something other
// than a date still to be written.
func (d *Draft) changesSite() bool {
	for _, c := range d.changes() {
		if c.Field != "dates" {
			return true
		}
	}
	return false
}

// dropUnsent takes a date that is not on the site out of an event created in
// part. Its key goes with it.
func (d *Draft) dropUnsent(i int) bool {
	if !d.Created || i < 0 || i >= len(d.Sessions) || d.Sessions[i].SessionID != "" || d.Sessions[i].Gone {
		return false
	}
	d.removeDate(i)
	d.refreshChanged()
	return true
}

// ─── what a category and a price step need ────────────────────────────────────

// unfilled is the text key of what a ticket part still lacks, "" for nothing.
func (t DraftTickets) unfilled() string {
	if t.WebOnly {
		return ""
	}
	for _, c := range t.Categories {
		if strings.TrimSpace(c.Name) == "" {
			return "err_cat_unnamed"
		}
	}
	for _, s := range t.Schedule {
		if s.From == "" {
			return "err_step_undated"
		}
	}
	return ""
}

// unfilledRefusal is why date i cannot be sent for what its tickets lack.
func (w *Wizard) unfilledRefusal(loc string, d *Draft, i int) string {
	if s := d.Sessions[i]; (s.SessionID != "" && !s.Dirty) || d.extOf(i) != nil {
		return ""
	}
	if key := d.ticketsOf(i).unfilled(); key != "" {
		return w.texts.T(loc, "bot.wz."+key, nil)
	}
	return ""
}

// EnsureTickets sends a new event whose categories lack a name, or whose price
// change lacks its day, back to the ticket questions. It returns the note to
// show, "" when the event may be saved.
func (w *Wizard) EnsureTickets(loc string, d *Draft) string {
	if d.Mode == ModeEdit {
		return "" // refusals (wizard_places.go)
	}
	for i := range d.Sessions {
		if d.extOf(i) != nil {
			continue
		}
		if key := d.ticketsOf(i).unfilled(); key != "" {
			d.History = nil
			d.Scratch = DraftScratch{ReturnToSummary: true}
			d.Step = stTMode
			if key == "err_step_undated" {
				// The categories are whole: only the price change is asked again.
				dated := make([]DraftPriceStep, 0, len(d.Tickets.Schedule))
				for _, s := range d.Tickets.Schedule {
					if s.From != "" {
						dated = append(dated, s)
					}
				}
				d.Tickets.Schedule, d.Step = dated, stTChangeDate
			}
			return w.texts.T(loc, "bot.wz."+key, nil)
		}
	}
	return ""
}

// takeBack puts the last category (or price change) back into the questions
// that filled it, when "back" returns to the question that had closed it: it
// is then corrected, not entered a second time.
func (d *Draft) takeBack(from, to string) {
	switch to {
	case stTCatPlaces:
		d.reopenCategory()
	case stTCatLast:
		if from != stTCatUntil { // "another one follows" had closed nothing
			d.reopenCategory()
		}
	case stTCatUntil:
		d.reopenCategory()
	case stTChangePrice:
		d.reopenPriceStep()
	}
}

func (d *Draft) reopenCategory() {
	if tk := d.tk(); len(tk.Categories) > 0 {
		n := len(tk.Categories) - 1
		d.Scratch.Cat, tk.Categories = tk.Categories[n], tk.Categories[:n:n]
	}
}

func (d *Draft) reopenPriceStep() {
	if tk := d.tk(); len(tk.Schedule) > 0 {
		n := len(tk.Schedule) - 1
		d.Scratch.Step, tk.Schedule = tk.Schedule[n], tk.Schedule[:n:n]
	}
}

// catInHand reports whether the category being asked about has a name. A
// draft stored before "back" took the category along gets it back here.
func (d *Draft) catInHand() bool {
	if d.Scratch.Cat.Name == "" {
		d.reopenCategory()
	}
	return d.Scratch.Cat.Name != ""
}

func (d *Draft) stepInHand() bool {
	if d.Scratch.Step.From == "" {
		d.reopenPriceStep()
	}
	return d.Scratch.Step.From != ""
}

// closeCategory adds the category in hand to the list.
func (d *Draft) closeCategory() {
	c := d.Scratch.Cat
	if c.TierID == "" {
		d.carryTierID(&c)
	}
	tk := d.tk()
	tk.Categories = append(tk.Categories, c)
	d.Scratch.Cat = DraftCategory{}
}

// priceText is a category's price; no price is said in words.
func (w *Wizard) priceText(loc string, minor int64, cur string) string {
	if minor == 0 {
		return w.texts.T(loc, "bot.wz.price_free", nil)
	}
	return FormatMoney(minor, cur, loc)
}

// ─── the bot's side ───────────────────────────────────────────────────────────

// askBeforeOpening asks what to do with a draft that still holds something
// before "Edit" or "Repeat as new" takes its place. It reports whether it
// asked.
func (b *Bot) askBeforeOpening(ctx context.Context, chatID int64, msgID *int, from *models.User, ws WizSession, eventID uuid.UUID, copy, force bool) (bool, error) {
	d, _, err := b.loadDraft(ctx, from.ID, ws)
	if err != nil {
		return false, err
	}
	closed, found := b.settleBefore(ctx, chatID, from, ws, d)
	left := b.wizard.unknownLeft(ws.Locale, d)
	if force && left != "" && !closed && !found {
		b.send(ctx, chatID, left, nil)
	}
	// force is the answer to this question; what was found since is news.
	if d == nil || closed || !d.holdsWork() || (force && !found) {
		return false, nil
	}
	key := "bot.wz.open_ask"
	switch {
	case d.createdPartly():
		key = "bot.wz.open_ask_partly"
	case d.Mode == ModeEdit:
		key = "bot.wz.open_ask_edit"
	case d.Event.Name == "":
		key = "bot.wz.open_ask_noname"
	}
	verb := "edit"
	if copy {
		verb = "copy"
	}
	loc := ws.Locale
	b.reply(ctx, chatID, msgID, joinNotes(left, b.texts.T(loc, key, map[string]any{"Name": Esc(d.Event.Name)})),
		&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
			{{Text: b.texts.T(loc, "bot.wz.resume_btn", nil), CallbackData: "wz:resume"}},
			{{Text: b.texts.T(loc, "bot.wz.open_drop_btn", nil), CallbackData: fmt.Sprintf("wz:%s!:%s", verb, eventID)}},
		}})
	return true, nil
}

// openEventData starts the press that opens an event's card.
const openEventData = "event:"
