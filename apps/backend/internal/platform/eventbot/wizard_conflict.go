package eventbot

// wizard_conflict.go — the «changed elsewhere» check of an edited event.
//
// An edit draft keeps the updated_at of the event as it was loaded. Somebody
// else may change the event meanwhile (the web event center, another manager
// in the bot, a site). The event's own parts are compared here; the dates and
// their categories are read again by wizard_fresh.go. Both run twice:
//
//  1. When the preview of «Publish changes» opens. The preview is where the
//     organizer decides, so a change made elsewhere is said THERE, with what
//     changed.
//  2. When the save starts (wizardSave), because a change may land between the
//     preview and the press. Anything new brings the preview back.
//
// «Save anyway» answers the version the preview showed (Draft.ShownStamp); it
// never skips the read, and a later version is asked about again. Of the
// event it writes only the parts the person changed (Draft.adoptEvent).
//
// A failed read never lets the save through: the person is told the check did
// not work and may retry. On the preview a failed read is only a note, because
// the save checks again.

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/richtext"
)

// editCheck is the outcome of the «changed elsewhere» check.
type editCheck int

const (
	// editUnchanged: updated_at is as loaded, or there is nothing to compare.
	editUnchanged editCheck = iota
	// editChangedElsewhere: the event was saved by somebody else since loading.
	editChangedElsewhere
	// editCheckFailed: the event could not be read, so nothing is known.
	editCheckFailed
)

// checkEditedElsewhere reads the event an edit draft changes and compares its
// updated_at with the one the draft loaded. A new event has nothing to read; a
// draft without a mark is compared by the event's parts.
func (b *Bot) checkEditedElsewhere(ctx context.Context, ws WizSession, d *Draft) (openapi.EventItem, editCheck) {
	if d.Mode != ModeEdit {
		return openapi.EventItem{}, editUnchanged
	}
	eventID, err := uuid.Parse(d.Event.EventID)
	if err != nil {
		return openapi.EventItem{}, editCheckFailed
	}
	ev, err := b.arena.GetEvent(ctx, ws.JWT, eventID)
	if err != nil {
		b.logger.Warn("eventbot: the changed-elsewhere check could not read the event",
			slog.String("event_id", eventID.String()), slog.String("error", routeOnly(err)))
		return openapi.EventItem{}, editCheckFailed
	}
	if d.Event.UpdatedAt != "" && !sameEditStamp(ev.UpdatedAt, d.Event.UpdatedAt) {
		return ev, editChangedElsewhere
	}
	return ev, editUnchanged
}

// elsewhereChanges names the parts of the event that differ from what the
// draft loaded, in the order of the edit card. Only the parts the event itself
// carries are compared: the dates are wizard_fresh.go's.
func elsewhereChanges(ev openapi.EventItem, l DraftEvent) []string {
	var out []string
	if ev.Name != l.Name {
		out = append(out, "name")
	}
	format := richtext.FormatText
	if l.DescriptionFormat == richtext.FormatART {
		format = richtext.FormatART
	}
	if descriptionART(ev) != normalizedART(l.Description, format, richtext.ProfileDescription) {
		out = append(out, "description")
	}
	poster, promoter := "", ""
	if ev.PosterMediaId != nil {
		poster = ev.PosterMediaId.String()
	}
	if ev.PromoterId != nil {
		promoter = ev.PromoterId.String()
	}
	if poster != l.PosterMediaID {
		out = append(out, "poster")
	}
	if deref(ev.AgeRating) != l.Age {
		out = append(out, "age")
	}
	if promoter != l.PromoterID {
		out = append(out, "promoter")
	}
	return out
}

// elsewhereText says what was changed elsewhere since the draft was loaded.
// The name and the age are shown with both values; the other parts by name.
func (b *Bot) elsewhereText(loc string, ev openapi.EventItem, d *Draft) string {
	t := func(key string, data map[string]any) string { return b.texts.T(loc, key, data) }
	loaded := d.Event
	if d.Loaded != nil {
		loaded = d.Loaded.Event
	}
	parts := elsewhereChanges(ev, loaded)
	if len(parts) == 0 {
		return t("bot.wz.elsewhere_unknown", nil)
	}
	lines := make([]string, 0, len(parts))
	for _, p := range parts {
		var line string
		switch p {
		case "name":
			line = t("bot.wz.edit_chg_name", map[string]any{"Old": Esc(loaded.Name), "New": Esc(ev.Name)})
		case "age":
			was, now := loaded.Age, deref(ev.AgeRating)
			if strings.TrimSpace(was) == "" {
				was = t("bot.wz.edit_chg_none", nil)
			}
			if strings.TrimSpace(now) == "" {
				now = t("bot.wz.edit_chg_none", nil)
			}
			line = t("bot.wz.edit_chg_field", map[string]any{"What": t("bot.wz.edit_field_age", nil), "Old": Esc(was), "New": Esc(now)})
		default:
			line = t("bot.wz.elsewhere_part", map[string]any{"What": t("bot.wz.edit_field_"+p, nil)})
		}
		lines = append(lines, "• "+line)
	}
	return t("bot.wz.elsewhere_list", map[string]any{"List": strings.Join(lines, "\n")})
}

// conflictPreviewText is the preview of «Publish changes» when something the
// person is about to save was changed elsewhere: the warning, what changed
// there, then what the draft would send, and a footer that names the buttons
// below it. eventChanged is false when only categories of a date did.
func (b *Bot) conflictPreviewText(ws WizSession, d *Draft, ev openapi.EventItem, eventChanged bool, note string) string {
	loc := ws.Locale
	parts := []string{}
	if note != "" {
		parts = append(parts, note)
	}
	parts = append(parts, b.texts.T(loc, "bot.wz.edit_changed_meanwhile", map[string]any{"Name": Esc(d.Event.Name)}))
	if eventChanged {
		parts = append(parts, b.elsewhereText(loc, ev, d))
	}
	parts = append(parts, b.wizard.clashLines(loc, d)...)
	parts = append(parts, b.wizard.previewBody(loc, ws.OrgName, d), b.texts.T(loc, "bot.wz.preview_conflict_footer", nil))
	return clipMessage(strings.Join(parts, "\n\n"), maxMessageRunes)
}

// conflictKeyboard is the choice after a change made elsewhere: save what the
// person changed over it, go back to the card, or cancel.
func (b *Bot) conflictKeyboard(loc string) *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{{Text: b.texts.T(loc, "bot.wz.force_btn", nil), CallbackData: "wz:publish:force"}},
		{{Text: b.texts.T(loc, "bot.wz.preview_back_btn", nil), CallbackData: "wz:e:home"}},
		{{Text: b.texts.T(loc, "bot.wz.cancel_btn", nil), CallbackData: "wz:cancel"}},
	}}
}

// checkFailedKeyboard follows a check that could not read the event or its
// dates: retry the save (which checks again), or cancel.
func (b *Bot) checkFailedKeyboard(loc string) *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{{Text: b.texts.T(loc, "bot.wz.retry_btn", nil), CallbackData: "wz:retry"}},
		{{Text: b.texts.T(loc, "bot.wz.cancel_btn", nil), CallbackData: "wz:cancel"}},
	}}
}

// joinNotes puts notes above each other, empty ones aside.
func joinNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "\n\n")
}

// newsNote is the news of the dates as one note.
func newsNote(news []string) string {
	if len(news) == 0 {
		return ""
	}
	return "⚠ " + strings.Join(news, "\n⚠ ")
}

// keepDraft stores a draft the bot itself brought up to the site. A failed
// store is only logged: the next read finds the same again.
func (b *Bot) keepDraft(ctx context.Context, tgID int64, ws WizSession, d *Draft) {
	if _, err := b.storeDraft(ctx, tgID, ws, d); err != nil {
		b.logger.Warn("eventbot: refreshed draft not stored", slog.Int64("telegram_user_id", tgID), slog.String("error", err.Error()))
	}
}

// renderCheckedPreview reads the event and its dates again and draws the
// preview of an edited event when something was changed elsewhere. It reports
// whether it drew the screen; when it did not, the caller draws the screen of
// d.Step with the returned note: the usual preview, or the card when the dates
// left nothing to publish.
func (b *Bot) renderCheckedPreview(ctx context.Context, chatID int64, editMsgID *int, ws WizSession, d *Draft, note string) (string, bool) {
	ev, res := b.checkEditedElsewhere(ctx, ws, d)
	found, err := b.wizard.refreshDates(ctx, b.arena, ws, d, freshScreen)
	if err != nil {
		b.logger.Warn("eventbot: the dates of an edited event could not be read again", slog.String("error", routeOnly(err)))
		res = editCheckFailed
	}
	if ev.Id != uuid.Nil {
		d.followStatus(ev)
	}
	b.keepDraft(ctx, chatID, ws, d)
	note = joinNotes(note, newsNote(found.news))
	if !d.publishable() {
		d.Step = stEditMenu
		b.keepDraft(ctx, chatID, ws, d)
		return note, false
	}
	if refused := b.wizard.refusals(ws.Locale, d); len(refused) > 0 {
		// Nothing to publish as it stands: the card is where it is put right.
		d.Step = stEditMenu
		b.keepDraft(ctx, chatID, ws, d)
		return joinNotes(note, newsNote(refused)), false
	}
	if res == editChangedElsewhere || d.anyClash() {
		d.ShownStamp = ""
		if res == editChangedElsewhere {
			d.ShownStamp = editStamp(ev.UpdatedAt)
		}
		b.keepDraft(ctx, chatID, ws, d)
		b.reply(ctx, chatID, editMsgID, b.conflictPreviewText(ws, d, ev, res == editChangedElsewhere, note), b.conflictKeyboard(ws.Locale))
		return note, true
	}
	if res == editCheckFailed {
		note = joinNotes(note, b.texts.T(ws.Locale, "bot.wz.preview_check_failed", nil))
	}
	return note, false
}

// publishable reports whether the draft has anything to save.
func (d *Draft) publishable() bool { return len(d.changes()) > 0 || d.unsent() }

// saveGate runs the check before a save. It reports whether the save may go
// on; when it may not, the person has been told why and what to press. force
// answers what the preview already said; anything new still stops the save.
func (b *Bot) saveGate(ctx context.Context, chatID int64, editMsgID *int, tgID int64, ws WizSession, d *Draft, force bool) bool {
	if d.Mode != ModeEdit {
		return true
	}
	loc := ws.Locale
	ev, res := b.checkEditedElsewhere(ctx, ws, d)
	var found freshFound
	var err error
	if res != editCheckFailed {
		if found, err = b.wizard.refreshDates(ctx, b.arena, ws, d, freshPlan); err != nil {
			b.logger.Warn("eventbot: the dates of an edited event could not be read before the save", slog.String("error", routeOnly(err)))
		}
	}
	if res == editCheckFailed || err != nil {
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.wz.edit_check_failed", map[string]any{"Name": Esc(d.Event.Name)}), b.checkFailedKeyboard(loc))
		return false
	}
	// "Save anyway" answers the version of the event the person was shown.
	later := res == editChangedElsewhere && !sameEditStamp(ev.UpdatedAt, d.ShownStamp)
	ask := later || (!force && (res == editChangedElsewhere || d.anyClash()))
	// The preview said nothing of a new date going on sale at once.
	turned := d.followStatus(ev) && len(d.datesToAdd()) > 0
	if ask || turned || found.anything() || !d.publishable() || len(b.wizard.refusals(loc, d)) > 0 {
		d.Step = stPreview
		b.keepDraft(ctx, tgID, ws, d)
		b.wizardRender(ctx, chatID, editMsgID, ws, d, newsNote(found.news))
		return false
	}
	d.clearClashes()
	d.adoptEvent(ev)
	return true
}

// recordSavedStamp takes the event's updated_at the import answered after one
// date of an edit was written. That write is the bot's own, so the "changed
// elsewhere" check compares later reads with it instead of with the mark the
// draft was loaded with. A server that does not send the mark leaves the old
// one: the check then errs on the side of asking.
func (d *Draft) recordSavedStamp(t *time.Time) {
	if d.Mode != ModeEdit || t == nil || t.IsZero() {
		return
	}
	stamp := editStamp(*t)
	d.Event.UpdatedAt = stamp
	if d.Loaded != nil {
		d.Loaded.Event.UpdatedAt = stamp
	}
}

// editStamp is the form an edit draft keeps an event's updated_at in: UTC,
// whole seconds. GET /v1/events/{id} prints updated_at to the second while the
// import answers it to the microsecond, so every mark is cut to the second
// before it is stored or compared; a change inside the same second as the
// mark stays invisible, as it always was.
func editStamp(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// sameEditStamp reports whether the event's updated_at is the draft's mark, at
// the precision of editStamp. A mark the draft cannot read is never the same.
func sameEditStamp(t time.Time, mark string) bool {
	m, err := time.Parse(time.RFC3339Nano, mark)
	if err != nil {
		return false
	}
	return t.UTC().Truncate(time.Second).Equal(m.UTC().Truncate(time.Second))
}
