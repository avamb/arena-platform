package eventbot

// wizard_new_event.go — the life of a NEW event's draft between its first
// answer and the moment everything of it is on the site.
//
//   - Every draft has a random key of its own (Draft.Key). The dates of a save
//     are addressed by "tg:<org>:<key>:<n>", so a repeated save of one draft
//     writes the same dates and another draft never does. A draft stored
//     before the key existed goes on under the id of its row.
//   - A save of a new event that stopped after its first date turns the draft
//     into an edit of the event it created (followCreated). From there the
//     rules of an edit apply: a correction reaches the dates that are on the
//     site, their time is left alone and they are read again before a write.
//   - An unfinished draft is never replaced without a question
//     (wizardOpenEvent).

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/richtext"
)

// newDraftKey is the key of one draft: random, so no two drafts share it.
func newDraftKey() string { return uuid.NewString() }

// saveKey is the key the dates of the draft are saved under; rowID is the id
// of the stored row, the key of a draft that has none of its own.
func (d *Draft) saveKey(rowID string) string {
	if d.Key != "" {
		return d.Key
	}
	return rowID
}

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
		return d.publishable()
	}
	return !d.Untouched
}

// followCreated turns the draft of a new event that is on the site in part
// into an edit of that event. The dates keep their positions, because the
// keys of the save count them. A date the site has and the draft counts as not
// saved (its answer never came) is recognised by its start and its venue. On
// an error the draft is as it was.
//
// A draft with a key of its own could not be changed since the save, so what
// is on the site is what it said. An older draft may hold corrections the
// site does not have yet: they become changes of the edit.
func (w *Wizard) followCreated(ctx context.Context, io EditIO, ws WizSession, d *Draft) error {
	if d.Mode == ModeEdit || d.Saved.EventID == "" {
		return nil
	}
	eventID, err := uuid.Parse(d.Saved.EventID)
	if err != nil {
		return err
	}
	site, _, err := w.LoadEventDraft(ctx, io, ws, eventID)
	if err != nil {
		return err
	}
	corrected := d.Key == ""
	at := map[string]int{}
	for i, s := range site.Sessions {
		at[s.SessionID] = i
	}
	used := map[int]bool{}
	same := func(a, b DraftSession) bool {
		return a.VenueID == b.VenueID && a.Date == b.Date && a.Time == b.Time
	}
	find := func(s DraftSession) (int, bool) {
		for i, x := range site.Sessions {
			if !used[i] && same(s, x) && !d.savedSession(x.SessionID) {
				return i, true
			}
		}
		return 0, false
	}
	// onSite is a date of the draft as the site has it.
	onSite := func(mine *DraftSession, i int) DraftSession {
		used[i] = true
		out := site.Sessions[i]
		if mine == nil {
			return out
		}
		out.CountryID, out.CountryName, out.CityName = mine.CountryID, mine.CountryName, mine.CityName
		out.PlanName = mine.PlanName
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

	var dates, late []DraftSession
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
			case live && mine != nil && same(*mine, site.Sessions[p]):
				dates = append(dates, onSite(mine, p))
			case live:
				// The dates were entered again since: this one stays.
				dates = append(dates, onSite(nil, p))
				if mine != nil {
					late = append(late, *mine)
				}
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
		if p, ok := find(*mine); ok {
			s := onSite(mine, p)
			dates, saved = append(dates, s), append(saved, SavedSession{SessionID: s.SessionID, Done: !s.Dirty})
			continue
		}
		dates, saved = append(dates, *mine), append(saved, SavedSession{})
	}
	for _, s := range late {
		if p, ok := find(s); ok {
			s = onSite(&s, p)
		}
		dates, saved = append(dates, s), append(saved, SavedSession{SessionID: s.SessionID, Done: s.SessionID != "" && !s.Dirty})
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

	d.Mode, d.Created = ModeEdit, true
	d.Event, d.Loaded, d.Publish = event, site.Loaded, site.Publish
	d.Sessions, d.Saved.Sessions = dates, saved
	if !corrected || d.Currency == "" {
		d.Currency = site.Currency
	}
	d.Tickets = cloneTickets(*d.ticketsOf(d.firstLive()))
	d.Cur = len(d.Sessions) - 1
	d.Scratch, d.History, d.Step = DraftScratch{}, nil, stEditMenu
	d.refreshChanged()
	return nil
}

// afterStoppedSave follows a save that stopped: once the new event exists, what
// is left goes on as an edit of it. When the event cannot be read now, the next
// press reads it (continueCreated).
func (w *Wizard) afterStoppedSave(ctx context.Context, io SaveIO, ws WizSession, d *Draft) {
	if site, ok := io.(EditIO); ok {
		_ = w.followCreated(ctx, site, ws, d)
	}
}

func draftART(e DraftEvent) string {
	format := richtext.FormatText
	if e.DescriptionFormat == richtext.FormatART {
		format = richtext.FormatART
	}
	return normalizedART(e.Description, format, richtext.ProfileDescription)
}

func (d *Draft) savedSession(id string) bool {
	for _, s := range d.Saved.Sessions {
		if s.SessionID == id {
			return true
		}
	}
	return false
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
// part. The date keeps its place in the list, so no other date moves onto its
// key.
func (d *Draft) dropUnsent(i int) bool {
	if !d.Created || i < 0 || i >= len(d.Sessions) || d.Sessions[i].SessionID != "" || d.Sessions[i].Gone {
		return false
	}
	d.Sessions[i].Gone = true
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

// continueCreated turns a new event saved in part into an edit before the
// person goes on with it. It reports whether the press may be handled as
// usual; when it may not, the person has been shown what to do next.
func (b *Bot) continueCreated(ctx context.Context, chatID int64, msgID *int, tgID int64, ws WizSession, d *Draft, data string) bool {
	if d.Mode == ModeEdit || d.Saved.EventID == "" || d.Step != stSummary || data == "cancel" {
		return true
	}
	if err := b.wizard.followCreated(ctx, b.arena, ws, d); err != nil {
		b.logger.Warn("eventbot: an event created in part could not be read", slog.String("error", routeOnly(err)))
		b.reply(ctx, chatID, msgID, b.texts.T(ws.Locale, "bot.wz.edit_check_failed", map[string]any{"Name": Esc(d.Event.Name)}), b.checkFailedKeyboard(ws.Locale))
		return false
	}
	b.keepDraft(ctx, tgID, ws, d)
	if data == "retry" && !d.changesSite() {
		return true
	}
	b.wizardRender(ctx, chatID, msgID, ws, d, "")
	return false
}

// askBeforeOpening asks what to do with a draft that still holds something
// before "Edit" or "Repeat as new" takes its place. It reports whether it
// asked.
func (b *Bot) askBeforeOpening(ctx context.Context, chatID int64, msgID *int, tgID int64, ws WizSession, eventID uuid.UUID, copy bool) (bool, error) {
	d, _, err := b.loadDraft(ctx, tgID, ws)
	if err != nil || d == nil || !d.holdsWork() {
		return false, err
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
	b.reply(ctx, chatID, msgID, b.texts.T(loc, key, map[string]any{"Name": Esc(d.Event.Name)}),
		&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
			{{Text: b.texts.T(loc, "bot.wz.resume_btn", nil), CallbackData: "wz:resume"}},
			{{Text: b.texts.T(loc, "bot.wz.open_drop_btn", nil), CallbackData: fmt.Sprintf("wz:%s!:%s", verb, eventID)}},
		}})
	return true, nil
}
