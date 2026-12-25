package eventbot

// wizard_unknown.go — a date whose save got no answer.
//
// Every date the draft adds is saved under a key of its own
// (DraftSession.Ref), given when it is first sent and never used for another
// date. Before a date is sent, the bundle and its key are stored in the draft
// (DraftSaved.Pending). An answer clears that mark: a success, or a refusal
// the server decided on (4xx). No answer, a timeout and a 5xx leave it: the
// date may be on the site.
//
// While the mark stands nothing of the draft changes. The bot first finds out
// (settle): the site is asked for the session of the key, writing nothing
// (LookUpImport). A session that is there is recorded, and a new event goes on
// as an edit of it (followCreated). When there is none, the stored bundle is
// sent once more by the buttons that save and by no other, and only while the
// event is on sale or not as the bundle says (checkPending). A question that
// stays open is asked again by "Retry".
//
// A draft stored before the keys has the ones its save would have built from
// the row id and the place of the date (OldRefs). They are looked up before
// its first save, because the row may have sent them already.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

// PendingSend is a date that was sent and not answered yet.
type PendingSend struct {
	Ref    string                           `json:"ref"`
	Bundle bil24compat.ImportSessionRequest `json:"bundle"`
}

// ImportLookup is what the site knows about a key of the save.
type ImportLookup struct {
	EventID   string
	SessionID string // "" when nothing was saved under the key
	// Deleted reports a session that was saved and deleted since.
	Deleted bool
}

// ImportFinder looks a key up; SaveIO implementations offer it.
type ImportFinder interface {
	LookUpImport(ctx context.Context, jwt string, orgID uuid.UUID, ref string) (ImportLookup, error)
}

// LookUpImport asks for the session of a key with a dry run of an import that
// says nothing but the key. The key is looked up inside the organization of the
// request only, a dry run is rolled back whatever it finds, and a bundle this
// empty is refused by any import, so the call cannot write.
func (c *ArenaClient) LookUpImport(ctx context.Context, jwt string, orgID uuid.UUID, ref string) (ImportLookup, error) {
	var out struct {
		DryRun    bool    `json:"dry_run"`
		EventID   *string `json:"event_id"`
		SessionID *string `json:"session_id"`
		Errors    []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	req := bil24compat.ImportSessionRequest{Source: bil24compat.SourceArena, ExternalRef: ref}
	if err := c.do(ctx, http.MethodPost, "/v1/organizations/"+orgID.String()+"/imports/event-bundle?dry_run=true", jwt, req, &out); err != nil {
		return ImportLookup{}, err
	}
	if !out.DryRun {
		return ImportLookup{}, errors.New("the import did not answer a dry run")
	}
	found := ImportLookup{EventID: deref(out.EventID), SessionID: deref(out.SessionID)}
	for _, e := range out.Errors {
		found.Deleted = found.Deleted || e.Code == "import.session_deleted"
	}
	return found, nil
}

// eventGone reports the answer of a read of the event itself that says it does
// not exist. Any other 404, one without the server's own code or one about a
// part of the event, says nothing of the event.
func eventGone(err error) bool {
	return IsAPIError(err, http.StatusNotFound) && APIErrorCode(err) == "event.not_found"
}

// errNoIDs is an answer that calls the import a success and names nothing.
var errNoIDs = errors.New("eventbot: the import did not say what it saved")

// send posts a bundle. A success without the ids of the event and the date is
// no answer: what it did is not known.
func send(ctx context.Context, io SaveIO, ws WizSession, req bil24compat.ImportSessionRequest) (ImportResult, error) {
	res, err := io.ImportEventBundle(ctx, ws.JWT, ws.OrgID, req)
	if err == nil && (res.EventID == "" || res.SessionID == "") {
		return ImportResult{}, errNoIDs
	}
	return res, err
}

// refusedByServer reports an answer that says nothing was saved. A key bound
// to another session may be the bot's own earlier request still at work, and a
// 404 without a code is not the import's.
func refusedByServer(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 &&
		ae.Status != http.StatusRequestTimeout && ae.Code != "import.external_ref_conflict" && !foreignCode(ae.Code)
}

// foreignCode reports an answer the API did not give: it has no code, or the
// one the client puts in its place (ArenaClient.do).
func foreignCode(code string) bool { return code == "" || strings.HasPrefix(code, "http.") }

// refOf is the key date i is saved under.
func (d *Draft) refOf(org uuid.UUID, draftID string, i int) string {
	s := &d.Sessions[i]
	if s.Ref == "" {
		s.Ref = fmt.Sprintf("tg:%s:%s:%s", org, draftID, uuid.NewString())
	}
	return s.Ref
}

// adoptRow gives a draft stored before the keys the ones its save would have
// used, and a key of its own for what it adds from now on.
func (d *Draft) adoptRow(org uuid.UUID, rowID string) {
	if d.Key != "" {
		return
	}
	d.Key, d.Old = newDraftKey(), true
	for i := 0; i < len(d.Sessions) || i < len(d.Saved.Sessions); i++ {
		if i < len(d.Saved.Sessions) && d.Saved.Sessions[i].SessionID != "" {
			continue
		}
		ref := fmt.Sprintf("tg:%s:%s:%d", org, rowID, i+1)
		if i < len(d.Sessions) {
			if d.Sessions[i].SessionID != "" {
				continue
			}
			d.Sessions[i].Ref = ref
		}
		d.OldRefs = append(d.OldRefs, ref)
	}
}

// atRest reports a draft that stands on its summary or card: nothing is half
// entered.
func (d *Draft) atRest() bool {
	switch d.Step {
	case stSummary, stEditMenu, stPreview:
		return true
	}
	return false
}

// unsettled reports a draft that has to find out what is on the site before
// anything of it changes.
func (d *Draft) unsettled() bool {
	if d.Saved.Pending != nil {
		return true
	}
	if !d.atRest() {
		return false
	}
	return d.triedOldKeys() || (d.Mode != ModeEdit && d.Saved.EventID != "")
}

// triedOldKeys reports a draft stored before the keys that was saved at least
// once, so its old keys may have dates.
func (d *Draft) triedOldKeys() bool {
	return len(d.OldRefs) > 0 && (d.Saved.LastReason != "" || len(d.Saved.Sessions) > 0)
}

// settled is what settle found out.
type settled struct {
	// Open: it is still not known. When names the date.
	Open bool
	When string
	// Found: a date is on the site that the draft did not know of.
	Found bool
	// Refused: the stored bundle was sent again and refused, with this reason.
	Refused string
	// Stopped is why the stored bundle was not sent again: the event is not
	// published, or taken off sale, as the person was told. The next save sends it.
	Stopped string
	Notes   []string
	// Warned is what the server said about the bundle sent again.
	Warned []string
}

// settle finds out what became of the dates the draft has no answer about.
// again sends a bundle nobody received once more, as it was.
func (w *Wizard) settle(ctx context.Context, io SaveIO, ws WizSession, d *Draft, again bool) settled {
	var out settled
	if len(d.OldRefs) > 0 {
		found, notes, err := w.settleOld(ctx, io, ws, d)
		out.Found, out.Notes = found, notes
		if err != nil {
			out.Open = true
			return out
		}
	}
	if p := d.Saved.Pending; p != nil {
		i := d.dateOfRef(p.Ref)
		if i >= 0 {
			out.When = dateLabel(d.Sessions[i])
		}
		found := ImportLookup{}
		if f, ok := io.(ImportFinder); ok {
			var err error
			if found, err = f.LookUpImport(ctx, ws.JWT, ws.OrgID, p.Ref); err != nil {
				out.Open = true
				return out
			}
		}
		switch {
		case found.SessionID != "":
			if d.Mode == ModeEdit && found.EventID != d.Event.EventID {
				out.Open = true
				return out
			}
			d.recordSent(p.Ref, found.EventID, found.SessionID, 0)
			w.takeStamp(ctx, io, ws, d)
			out.Found = true
		case found.Deleted:
			d.Saved.Pending = nil
			if i >= 0 {
				d.Sessions[i].Ref = "" // the key is spent with its session
			}
			if d.Mode != ModeEdit && d.Saved.EventID == "" {
				out.Notes = append(out.Notes, w.texts.T(ws.Locale, "bot.wz.created_deleted", nil))
			}
		case again:
			stopped, err := w.checkPending(ctx, io, ws, d)
			switch {
			case eventGone(err):
				// There is nothing to add the date to.
				d.Saved.Pending = nil
				if d.Mode == ModeEdit {
					out.Refused = w.saveReason(ws.Locale, err)
					d.Saved.LastReason = out.Refused
					return out
				}
			case err != nil:
				out.Open = true
				return out
			case stopped != "":
				out.Stopped = stopped
				d.Saved.LastReason = stopped
				return out
			}
			if d.Saved.Pending == nil {
				break
			}
			req := p.Bundle
			if req.Action.BigPosterURL != "" {
				req.Action.BigPosterURL = w.posterURL(ctx, io, ws, d) // the link is short-lived
			}
			res, err := send(ctx, io, ws, req)
			switch {
			case err == nil:
				// Time has passed since the save checked the event: a change
				// somebody else made is not taken for this write (takeStamp).
				d.recordSent(p.Ref, res.EventID, res.SessionID, res.CompatIDs.ActionID)
				told := len(d.Saved.Warnings)
				w.keepWarnings(ws.Locale, d, res)
				out.Warned = d.Saved.Warnings[told:]
				w.takeStamp(ctx, io, ws, d)
				out.Found = true
			case refusedByServer(err):
				d.Saved.Pending = nil
				out.Refused = w.saveReason(ws.Locale, err)
				d.Saved.LastReason = out.Refused
			default:
				out.Open = true
				return out
			}
		}
	}
	if site, ok := io.(EditIO); ok && d.Mode != ModeEdit && d.Saved.EventID != "" {
		notes, err := w.followCreated(ctx, site, ws, d)
		if err != nil {
			out.Open = true
			return out
		}
		out.Notes = append(out.Notes, notes...)
	}
	return out
}

// settleOld looks up the keys of a draft stored before the keys. The row may
// have held another draft before this one, so a session counts as this
// draft's only when its event has the draft's name or it is the very date the
// draft has.
func (w *Wizard) settleOld(ctx context.Context, io SaveIO, ws WizSession, d *Draft) (bool, []string, error) {
	finder, ok := io.(ImportFinder)
	site, readable := io.(EditIO)
	if !ok || !readable {
		return false, nil, nil
	}
	type hit struct {
		ref string
		ImportLookup
	}
	var ours []hit
	spent := map[string]bool{}
	event := d.Saved.EventID
	if d.Mode == ModeEdit {
		event = d.Event.EventID
	}
	for _, ref := range d.OldRefs {
		found, err := finder.LookUpImport(ctx, ws.JWT, ws.OrgID, ref)
		if err != nil {
			return false, nil, err
		}
		switch {
		case found.SessionID == "":
			spent[ref] = found.Deleted
			continue
		case event == "":
			mine, err := w.sameEvent(ctx, site, ws, d, ref, found)
			if err != nil {
				return false, nil, err
			}
			if !mine {
				spent[ref] = true
				continue
			}
			event = found.EventID
		case event != found.EventID:
			spent[ref] = true
			continue
		}
		ours = append(ours, hit{ref, found})
	}
	d.OldRefs = nil
	for i := range d.Sessions {
		if spent[d.Sessions[i].Ref] {
			d.Sessions[i].Ref = ""
		}
	}
	for _, h := range ours {
		i := d.dateOfRef(h.ref)
		d.recordSent(h.ref, h.EventID, h.SessionID, 0)
		if d.Mode == ModeEdit && i >= 0 {
			// What the draft says about the date may be newer than what was sent.
			d.Sessions[i].Dirty, d.Saved.Sessions[i].Done = true, false
			if d.Loaded != nil {
				delete(d.Loaded.Dates, h.SessionID)
			}
		}
	}
	if d.Mode != ModeEdit || len(ours) == 0 {
		return len(ours) > 0, nil, nil
	}
	found, err := w.refreshDates(ctx, site, ws, d, freshAll)
	if err != nil {
		return true, nil, nil // the save reads the dates again
	}
	w.takeStamp(ctx, io, ws, d)
	return true, found.news, nil
}

func (w *Wizard) sameEvent(ctx context.Context, io EditIO, ws WizSession, d *Draft, ref string, found ImportLookup) (bool, error) {
	eventID, err := uuid.Parse(found.EventID)
	if err != nil {
		return false, err
	}
	ev, err := io.GetEvent(ctx, ws.JWT, eventID)
	if eventGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if sameName(ev.Name, d.Event.Name) {
		return true, nil
	}
	i := d.dateOfRef(ref)
	if i < 0 {
		return false, nil
	}
	sessions, err := io.ListSessions(ctx, ws.JWT, ws.OrgID, eventID)
	if err != nil {
		return false, err
	}
	mine := d.Sessions[i]
	for _, s := range sessions {
		if s.Id.String() == found.SessionID {
			at := siteDateOf(s, VenueRef{ID: mine.VenueID, Timezone: mine.Timezone})
			return at.VenueID == mine.VenueID && at.Date == mine.Date && at.Time == mine.Time, nil
		}
	}
	return false, nil
}

// dateOfRef is the date a key belongs to, -1 for none of the draft's.
func (d *Draft) dateOfRef(ref string) int {
	for i, s := range d.Sessions {
		if s.Ref == ref {
			return i
		}
	}
	return -1
}

// recordSent notes that the date of a key is on the site. A date the draft
// does not hold any more is kept beside the others, so that the event is
// followed with all its dates.
func (d *Draft) recordSent(ref, eventID, sessionID string, actionID int64) {
	d.Saved.Pending = nil
	if n := len(d.Sessions) - len(d.Saved.Sessions); n > 0 {
		d.Saved.Sessions = append(d.Saved.Sessions, make([]SavedSession, n)...)
	}
	rec := SavedSession{ExternalRef: ref, SessionID: sessionID, Done: true}
	i := d.dateOfRef(ref)
	if i < 0 {
		if d.Mode != ModeEdit {
			d.Saved.Sessions = append(d.Saved.Sessions, rec)
		}
	} else {
		d.Saved.Sessions[i] = rec
	}
	if d.Saved.EventID == "" {
		d.Saved.ActionID, d.Saved.EventID = actionID, eventID
	}
	if d.Mode == ModeEdit && i >= 0 {
		// A date added to an existing event now has an id of its own; a later
		// retry re-sends it by that id, never under a second key.
		d.Sessions[i].SessionID = sessionID
		d.recordSaved(i)
	}
}

// recordAnswer is recordSent for an import that answered.
func (w *Wizard) recordAnswer(ws WizSession, d *Draft, ref string, res ImportResult) {
	d.recordSent(ref, res.EventID, res.SessionID, res.CompatIDs.ActionID)
	// This write moved the event's updated_at. Take the server's own mark of
	// it, so a retry or the preview does not take it for an edit made
	// elsewhere; an edit made after it still differs and is still caught.
	d.recordSavedStamp(res.EventUpdatedAt)
	w.keepWarnings(ws.Locale, d, res)
}

func (w *Wizard) keepWarnings(loc string, d *Draft, res ImportResult) {
	for _, wn := range res.Warnings {
		if text := w.warningText(loc, wn.Code); text != "" && !contains(d.Saved.Warnings, text) {
			d.Saved.Warnings = append(d.Saved.Warnings, text)
		}
	}
}

// takeStamp takes the event's updated_at after a write whose answer was lost.
// An event whose own parts differ from what the draft read was changed by
// somebody else as well: the mark stays, and the save asks.
func (w *Wizard) takeStamp(ctx context.Context, io SaveIO, ws WizSession, d *Draft) {
	site, ok := io.(EditIO)
	eventID, err := uuid.Parse(d.Event.EventID)
	if !ok || err != nil || d.Mode != ModeEdit || d.Loaded == nil {
		return
	}
	if ev, err := site.GetEvent(ctx, ws.JWT, eventID); err == nil && len(elsewhereChanges(ev, d.Loaded.Event)) == 0 {
		d.recordSavedStamp(&ev.UpdatedAt)
	}
}

func (w *Wizard) posterURL(ctx context.Context, io SaveIO, ws WizSession, d *Draft) string {
	if d.Mode == ModeEdit || d.Event.PosterMediaID == "" {
		return ""
	}
	u, err := io.MediaSignedURL(ctx, ws.JWT, d.Event.PosterMediaID)
	if err != nil {
		return ""
	}
	return u
}

// ─── the bot's side ───────────────────────────────────────────────────────────

// leavesDraft reports a press that takes the date or the draft away: nothing is
// sent for it.
func leavesDraft(data string) bool {
	return data == "cancel" || data == "sc:drop" || data == "e:sessions" ||
		strings.HasPrefix(data, "cancel:") || strings.HasPrefix(data, "e:drop:") || strings.HasPrefix(data, "e:undo:")
}

func savePress(d *Draft, data string) bool {
	switch data {
	case "retry", "publish:go", "publish:force":
		return true
	case "publish":
		return d.Mode != ModeEdit
	}
	return false
}

// settleDraft finds out what is on the site before a press changes the draft.
// It reports whether the press may be handled as usual; when it may not, the
// person has been shown where they are.
func (b *Bot) settleDraft(ctx context.Context, chatID int64, msgID *int, from *models.User, ws WizSession, d *Draft, data string) bool {
	saving := savePress(d, data)
	if !d.unsettled() && (!saving || len(d.OldRefs) == 0) {
		return true
	}
	// Only a press that saves sends anything; any other one looks.
	res := b.wizard.settle(ctx, b.arena, ws, d, saving)
	b.keepDraft(ctx, from.ID, ws, d)
	switch {
	case strings.HasPrefix(data, "cancel") && !res.Found:
		// Leaving sends nothing, so it needs no answer: its screen says what is
		// not known (unknownLeft).
		return true
	case res.Open:
		b.showUnknown(ctx, chatID, msgID, ws, d, res.When)
		return false
	case res.Refused != "" || res.Stopped != "":
		b.showNotSaved(ctx, chatID, ws, d, res.When, res.Refused+res.Stopped)
		return false
	case d.Saved.Pending != nil && !leavesDraft(data):
		// Not there, and it may still arrive: the draft stays as it was sent.
		b.showUnknown(ctx, chatID, msgID, ws, d, res.When)
		return false
	case b.allSaved(d):
		b.wizardDone(ctx, chatID, from, ws, d, true)
		return false
	case !res.Found && len(res.Notes) == 0:
		return true
	case data == "cancel":
		return true // its screen says what is on the site
	case saving && d.Mode == ModeEdit && len(d.liveDates()) > 0 && len(res.Notes) == 0 && !d.changesSite():
		// Nothing was corrected since: the save goes on where it stopped.
		b.wizardSave(ctx, chatID, msgID, from, ws, d, d.Key, false)
		return false
	}
	b.wizardRender(ctx, chatID, msgID, ws, d, newsNote(append(res.Notes, res.Warned...)))
	return false
}

// allSaved reports a draft with nothing left to send and at least one date of
// it on the site.
func (b *Bot) allSaved(d *Draft) bool {
	return d.Mode == ModeEdit && d.partlySaved() && !d.publishable() && len(d.liveDates()) > 0
}

// settleBefore is settleDraft for a draft another one is about to replace. It
// reports whether the draft turned out to be saved in full and is closed, and
// whether something of it was found. A draft that is still not settled may be
// replaced: the question before it, and the word after it, say so (unknownLeft).
func (b *Bot) settleBefore(ctx context.Context, chatID int64, from *models.User, ws WizSession, d *Draft) (closed, found bool) {
	if d == nil || !d.unsettled() {
		return false, false
	}
	res := b.wizard.settle(ctx, b.arena, ws, d, false)
	b.keepDraft(ctx, from.ID, ws, d)
	if !res.Open && b.allSaved(d) {
		b.wizardDone(ctx, chatID, from, ws, d, false)
		return true, false
	}
	return false, res.Found
}

// unknownLeft says what a draft leaves behind when nobody could find out what
// is on the site, and where to look; "" when that is known.
func (w *Wizard) unknownLeft(loc string, d *Draft) string {
	if d == nil {
		return ""
	}
	created := d.Mode != ModeEdit && d.Saved.EventID != "" // and not followed yet
	if p := d.Saved.Pending; p != nil {
		if i := d.dateOfRef(p.Ref); i >= 0 {
			return w.texts.T(loc, "bot.wz.unknown_left", map[string]any{"When": dateLabel(d.Sessions[i])})
		}
	} else if !created && !d.triedOldKeys() {
		return ""
	}
	return w.texts.T(loc, "bot.wz.unknown_left_event", map[string]any{"Name": Esc(d.Event.Name)})
}

// showUnknown says that the outcome of a save is not known.
func (b *Bot) showUnknown(ctx context.Context, chatID int64, msgID *int, ws WizSession, d *Draft, when string) {
	loc := ws.Locale
	b.logger.Warn("eventbot: the outcome of a save is not known", slog.String("draft", d.Key))
	key := "bot.wz.save_unknown"
	if when == "" {
		key = "bot.wz.save_unknown_event"
	}
	b.reply(ctx, chatID, msgID, b.texts.T(loc, key, map[string]any{"When": when, "Name": Esc(d.Event.Name)}), b.checkFailedKeyboard(loc))
}

// showNotSaved says which date was refused and what can be done about it.
func (b *Bot) showNotSaved(ctx context.Context, chatID int64, ws WizSession, d *Draft, when, reason string) {
	loc := ws.Locale
	key, kb := "bot.wz.save_failed", b.checkFailedKeyboard(loc)
	switch {
	case when == "":
		key = "bot.wz.save_event_failed"
	case d.createdPartly():
		key = "bot.wz.save_failed_partly"
	}
	if when != "" && d.Saved.Pending == nil {
		kb.InlineKeyboard = append(kb.InlineKeyboard, []models.InlineKeyboardButton{{Text: b.texts.T(loc, "bot.wz.save_fix_btn", nil), CallbackData: "wz:resume"}})
	}
	b.send(ctx, chatID, b.texts.T(loc, key, map[string]any{"When": when, "Reason": reason}), kb)
}
