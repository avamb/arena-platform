package eventbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg" // poster dimensions
	_ "image/png"  // poster dimensions
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/publicurl"
)

// wizard_bot.go — how the wizard lives inside the Telegram bot: drafts are
// loaded and stored per (account, organization) in bot_drafts, every answer
// is applied and rendered, the poster is downloaded, checked and uploaded
// before the wizard sees it, and "Publish" runs the save.

const (
	posterMaxBytes = 5 << 20
	// posterMinWidth admits a photo Telegram has compressed: a 1080×1350
	// poster sent as a photo arrives as 1024×1280 (the longest side is
	// capped at 1280). Owner decision 2026-09-29: an organizer who sends a
	// photo must not be bounced — the file path keeps full quality, the
	// photo path keeps the sale.
	posterMinWidth = 1000
	posterTolerant = 0.02
)

// wizardSession builds the wizard's view of the caller.
func (b *Bot) wizardSession(id *Identity, jwt string) WizSession {
	ws := WizSession{JWT: jwt, OrgID: id.Current.OrgID, OrgName: id.Current.OrgName, Locale: id.Locale(), Defaults: DecodeDefaults(id.Link.Defaults), Superadmin: id.Superadmin}
	ws.keep = func(ctx context.Context, d *Draft) error {
		_, err := b.storeDraft(ctx, id.Link.TelegramUserID, ws, d)
		return err
	}
	return ws
}

func (b *Bot) loadDraft(ctx context.Context, tgID int64, ws WizSession) (*Draft, *gen.BotDraftRow, error) {
	row, err := b.queries.GetBotDraft(ctx, tgID, ws.OrgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var d Draft
	if err := json.Unmarshal(row.State, &d); err != nil || d.Version != draftSchemaVersion || (row.Mode != ModeCreate && row.Mode != ModeEdit) {
		return nil, &row, nil // unreadable or foreign: treated as absent
	}
	if d.Mode == "" {
		d.Mode = row.Mode
	}
	d.adoptRow(ws.OrgID, row.ID.String())
	return &d, &row, nil
}

func (b *Bot) storeDraft(ctx context.Context, tgID int64, ws WizSession, d *Draft) (string, error) {
	if d.StepSince == 0 {
		d.StepSince = b.clock().Unix() // the draft reaches its first step now
	}
	state, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	saved, _ := json.Marshal(d.Saved)
	mode := d.Mode
	if mode == "" {
		mode = ModeCreate
	}
	var eventID *uuid.UUID
	if id, err := uuid.Parse(d.Event.EventID); err == nil && d.Mode == ModeEdit {
		eventID = &id
	}
	row, err := b.queries.UpsertBotDraft(ctx, tgID, ws.OrgID, mode, eventID, d.Step, int32(draftSchemaVersion), state, saved)
	if err != nil {
		return "", err
	}
	b.an.noteDraft(tgID, d.Step)
	return row.ID.String(), nil
}

// wizardOpenEvent starts "Edit" (copy=false) or "Repeat as new" (copy=true)
// on an existing event: the event is read back from arena and becomes the
// person's draft for this organization. A draft they had is replaced: at once
// when nothing would be lost, else after a question (force is its answer).
func (b *Bot) wizardOpenEvent(ctx context.Context, chatID int64, editMsgID *int, from *models.User, eventID uuid.UUID, copy, force bool) {
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.replyIdentityError(ctx, chatID, from, err)
		return
	}
	if id.Current == nil {
		b.showOrgChooserFor(ctx, chatID, editMsgID, id)
		return
	}
	ws := b.wizardSession(id, jwt)
	loc := ws.Locale
	if asked, err := b.askBeforeOpening(ctx, chatID, editMsgID, from, ws, eventID, copy, force); err != nil {
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	} else if asked {
		return
	}
	d, notes, err := b.wizard.LoadEventDraft(ctx, b.arena, ws, eventID)
	if err != nil {
		if errors.Is(err, ErrNotEditable) {
			b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.wz.edit_seated", nil), b.backKeyboard(loc, "event:"+eventID.String()+":1"))
			return
		}
		b.logger.Warn("eventbot: load event for edit failed", slog.String("event_id", eventID.String()), slog.String("error", err.Error()))
		b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.wz.edit_load_failed", nil), b.backKeyboard(loc, "event:"+eventID.String()+":1"))
		return
	}
	note := b.texts.T(loc, "bot.wz.edit_intro", map[string]any{"Name": Esc(d.Event.Name)})
	if copy {
		copyKey := "bot.wz.copy_intro"
		if d.copyAsksTickets() {
			copyKey, notes = "bot.wz.copy_intro_no_tickets", nil
		} else if _, skipped, ok := copyOfTickets(d.Tickets); ok && len(skipped) > 0 {
			notes = append(notes, b.wizard.skippedNote(loc, skipped))
		}
		d = CopyDraft(d)
		// The remembered channels belong to the Telegram account, not to this
		// organization: only those the organization has are kept.
		if channels, err := b.arena.Channels(ctx, jwt, ws.OrgID); err == nil {
			if subset(ws.Defaults.Channels, channels) {
				d.Channels = ws.Defaults.Channels
			}
			if len(d.Channels) == 0 && len(channels) == 1 {
				d.Channels = channels
			}
		}
		note = b.texts.T(loc, copyKey, map[string]any{"Name": Esc(d.Event.Name)})
	}
	if len(notes) > 0 {
		note += "\n\n⚠ " + strings.Join(notes, "\n⚠ ")
	}
	if _, err := b.storeDraft(ctx, from.ID, ws, d); err != nil {
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	}
	b.wizardRender(ctx, chatID, editMsgID, ws, d, note)
}

// wizardStart handles the "+ Event" button: resume an unfinished draft or
// start a fresh one.
func (b *Bot) wizardStart(ctx context.Context, chatID int64, editMsgID *int, from *models.User, force bool) {
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.replyIdentityError(ctx, chatID, from, err)
		return
	}
	if id.Current == nil {
		b.showOrgChooserFor(ctx, chatID, editMsgID, id)
		return
	}
	ws := b.wizardSession(id, jwt)
	loc := ws.Locale
	d, _, err := b.loadDraft(ctx, from.ID, ws)
	if err != nil {
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	}
	closed, found := b.settleBefore(ctx, chatID, from, ws, d)
	if closed {
		d, editMsgID = nil, nil // its last message says it is saved
	}
	if !force || found { // what was found is news to the person
		if d != nil && d.Step != stDone {
			resumeKey := "bot.wz.resume"
			switch {
			case d.createdPartly():
				resumeKey = "bot.wz.resume_partly"
			case d.Event.Name == "":
				resumeKey = "bot.wz.resume_noname"
			}
			b.reply(ctx, chatID, editMsgID, joinNotes(b.wizard.unknownLeft(loc, d), b.texts.T(loc, resumeKey, map[string]any{"Name": Esc(d.Event.Name)})),
				&models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{
					{Text: b.texts.T(loc, "bot.wz.resume_btn", nil), CallbackData: "wz:resume"},
					{Text: b.texts.T(loc, "bot.wz.restart_btn", nil), CallbackData: "wz:restart"},
				}}})
			return
		}
	}
	if left := b.wizard.unknownLeft(loc, d); left != "" {
		b.send(ctx, chatID, left, nil)
		editMsgID = nil
	}
	d = NewDraft()
	if _, err := b.storeDraft(ctx, from.ID, ws, d); err != nil {
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	}
	b.wizardRender(ctx, chatID, editMsgID, ws, d, "")
}

// wizardCallback handles every "wz:<data>" button.
func (b *Bot) wizardCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	switch {
	case data == "new":
		b.wizardStart(ctx, chatID, &msgID, from, false)
		return
	case data == "restart":
		b.wizardStart(ctx, chatID, &msgID, from, true)
		return
	case strings.HasPrefix(data, "edit:") || strings.HasPrefix(data, "copy:"),
		strings.HasPrefix(data, "edit!:") || strings.HasPrefix(data, "copy!:"):
		// "!" is the answer that the unfinished draft may go.
		verb, raw, _ := strings.Cut(data, ":")
		if eventID, err := uuid.Parse(raw); err == nil {
			b.wizardOpenEvent(ctx, chatID, &msgID, from, eventID, strings.HasPrefix(verb, "copy"), strings.HasSuffix(verb, "!"))
			return
		}
	}
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil {
		b.replyIdentityError(ctx, chatID, from, err)
		return
	}
	if id.Current == nil {
		b.showOrgChooserFor(ctx, chatID, &msgID, id)
		return
	}
	ws := b.wizardSession(id, jwt)
	d, _, err := b.loadDraft(ctx, from.ID, ws)
	if err != nil {
		b.wizardFail(ctx, chatID, &msgID, ws.Locale, err)
		return
	}
	if d == nil {
		b.showHome(ctx, chatID, &msgID, from, "")
		return
	}
	if d.Paused {
		// A wizard button continues a draft the menu paused.
		d.Paused = false
		if _, err := b.storeDraft(ctx, from.ID, ws, d); err != nil {
			b.wizardFail(ctx, chatID, &msgID, ws.Locale, err)
			return
		}
	}
	if !b.settleDraft(ctx, chatID, &msgID, from, ws, d, data) {
		return
	}
	if data == "e:sessions" && d.Mode == ModeEdit && d.Event.EventID != "" {
		// Moving or cancelling a date is not part of the draft: it leaves
		// the draft as it is and opens the sessions of the event itself.
		if eventID, perr := uuid.Parse(d.Event.EventID); perr == nil {
			b.sessionsOpen(ctx, chatID, &msgID, from, eventID)
			return
		}
	}
	if editorSyncData(d, data) {
		// The mini app editor may have saved the description since the event was
		// loaded (wizard_editor_sync.go).
		b.syncEditorDescription(ctx, from.ID, ws, d)
	}
	if d.Mode == ModeEdit && data != "resume" && d.unreadDates() {
		// A draft of an older version of the bot: its dates are read once.
		b.refreshAll(ctx, from.ID, ws, d)
	}
	switch data {
	case "resume":
		b.wizardRender(ctx, chatID, &msgID, ws, d, b.refreshOnResume(ctx, from.ID, ws, d))
	case "publish":
		if d.Mode == ModeEdit {
			// An edited event first shows what goes to the site; the
			// preview's own "Publish" button (publish:go) saves.
			b.wizardApply(ctx, chatID, &msgID, from, ws, d, WizInput{Data: data})
			return
		}
		b.wizardSave(ctx, chatID, &msgID, from, ws, d, d.Key, false)
	case "publish:go":
		if d.Mode != ModeEdit || d.Step != stPreview {
			// A button of an older preview: the draft has moved on.
			b.wizardRender(ctx, chatID, &msgID, ws, d, "")
			return
		}
		b.wizardSave(ctx, chatID, &msgID, from, ws, d, d.Key, false)
	case "retry":
		b.wizardSave(ctx, chatID, &msgID, from, ws, d, d.Key, false)
	case "publish:force":
		b.wizardSave(ctx, chatID, &msgID, from, ws, d, d.Key, true)
	case "plan:skip":
		if d.Step == stSPlanFile && d.PlanIntakeID != "" {
			// An open request is asked about once before the draft goes on.
			b.planSkipAsk(ctx, chatID, &msgID, from, ws, d)
			return
		}
		b.wizardApply(ctx, chatID, &msgID, from, ws, d, WizInput{Data: data})
	default:
		b.wizardApply(ctx, chatID, &msgID, from, ws, d, WizInput{Data: data})
	}
}

// wizardText routes a typed message to an open draft. It reports whether
// a draft consumed the text.
func (b *Bot) wizardText(ctx context.Context, chatID int64, from *models.User, text string) bool {
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil || id.Current == nil {
		return false
	}
	ws := b.wizardSession(id, jwt)
	d, _, err := b.loadDraft(ctx, from.ID, ws)
	if err != nil || d == nil || d.Paused || d.Step == stDone || d.Step == stSummary || d.Step == stEditMenu || d.Step == stCancel ||
		d.Step == stPreview || d.Step == stSConfirm {
		return false
	}
	// "Fill in from a link" (spec 59): the address on its own question, or
	// pasted as the name of a new event — nobody names an event https://….
	if d.Mode == ModeCreate && (d.Step == stEvLinkAsk || (d.Step == stEvName && looksLikePageURL(text))) {
		if b.readPageHints(ctx, chatID, ws.Locale, jwt, ws.OrgID, text, d) {
			b.wizardApply(ctx, chatID, nil, from, ws, d, WizInput{PageRead: true})
		}
		return true
	}
	if d.Step == stXDescription {
		// The description is formatted and shown first; the wizard gets it
		// only when the organizer presses a button under the preview
		// (textfmt_dialog.go, RT-05).
		eventID := ""
		if d.Mode == ModeEdit {
			eventID = d.Event.EventID
		}
		b.descriptionTyped(ctx, chatID, from, id, jwt, text, eventID)
		return true
	}
	b.wizardApply(ctx, chatID, nil, from, ws, d, WizInput{Text: text})
	return true
}

// wizardPoster routes a document or photo to an open draft waiting for the
// poster. It reports whether a draft consumed the message.
func (b *Bot) wizardPoster(ctx context.Context, chatID int64, from *models.User, m *models.Message) bool {
	id, jwt, err := b.resolveIdentity(ctx, from.ID)
	if err != nil || id.Current == nil {
		return false
	}
	ws := b.wizardSession(id, jwt)
	d, _, err := b.loadDraft(ctx, from.ID, ws)
	if err != nil || d == nil || d.Paused || !waitsForPoster(d) {
		return false
	}
	loc := ws.Locale
	// A document keeps the file as it was; a photo is what Telegram made of
	// it (JPEG, longest side 1280) — the largest size it offers is taken.
	var fileID, fileName string
	var fileSize int64
	switch {
	case m.Document != nil:
		fileID, fileName, fileSize = m.Document.FileID, m.Document.FileName, m.Document.FileSize
	case len(m.Photo) > 0:
		largest := m.Photo[0]
		for _, p := range m.Photo[1:] {
			if p.Width > largest.Width {
				largest = p
			}
		}
		fileID, fileName, fileSize = largest.FileID, "poster.jpg", int64(largest.FileSize)
	default:
		return false
	}
	if fileSize > posterMaxBytes {
		b.trackPosterRefusal(ctx, from.ID, ws.OrgID, d, "poster_too_big")
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_too_big", nil), nil)
		return true
	}
	data, err := b.downloadTelegramFile(ctx, fileID)
	if err != nil {
		b.logger.Warn("eventbot: poster download failed", slog.String("error", err.Error()))
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_failed", nil), nil)
		return true
	}
	if len(data) > posterMaxBytes {
		b.trackPosterRefusal(ctx, from.ID, ws.OrgID, d, "poster_too_big")
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_too_big", nil), nil)
		return true
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg") {
		key := "bot.wz.poster_bad_type"
		if bytes.HasPrefix(data, []byte("%PDF-")) {
			key = "bot.wz.poster_is_pdf"
		}
		b.trackPosterRefusal(ctx, from.ID, ws.OrgID, d, key)
		b.send(ctx, chatID, b.texts.T(loc, key, nil), nil)
		return true
	}
	if key := PosterCheck(cfg.Width, cfg.Height); key != "" {
		b.trackPosterRefusal(ctx, from.ID, ws.OrgID, d, key)
		b.send(ctx, chatID, b.texts.T(loc, key, map[string]any{"W": cfg.Width, "H": cfg.Height}), nil)
		return true
	}
	contentType := "image/png"
	if format == "jpeg" {
		contentType = "image/jpeg"
	}
	name := fileName
	if name == "" {
		name = "poster." + format
	}
	up, err := b.arena.UploadPoster(ctx, jwt, ws.OrgID, name, contentType, data)
	if err != nil {
		b.logger.Warn("eventbot: poster upload failed", slog.String("error", err.Error()))
		if posterUploadTooBig(err) {
			b.trackPosterRefusal(ctx, from.ID, ws.OrgID, d, "poster_too_big")
			b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_too_big", nil), nil)
			return true
		}
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_failed", nil), nil)
		return true
	}
	if d.Mode != ModeEdit { // a replaced poster of an existing event has nothing to prefill
		b.readPosterHints(ctx, chatID, loc, jwt, ws.OrgID, up.ID, d)
	}
	b.wizardApply(ctx, chatID, nil, from, ws, d, WizInput{Poster: &PosterAccepted{MediaID: up.ID, W: cfg.Width, H: cfg.Height}})
	return true
}

// posterUploadTooBig reports whether the API refused the poster upload for
// its size (413): the person is told the file is too big, not that it failed.
func posterUploadTooBig(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusRequestEntityTooLarge
}

// waitsForPoster reports whether the draft can take a poster right now: the
// poster question, and — for a new event only — the name question and the
// "fill it in from the poster" screen. While an existing event's name or
// description is being changed, a stray picture must not replace its poster.
func waitsForPoster(d *Draft) bool {
	switch d.Step {
	case stEvPoster:
		return true
	case stEvName, stEvPosterAsk:
		return d.Mode != ModeEdit
	}
	return false
}

// posterReadingDelay is how long a poster reading runs before the person is
// told "reading…": an API without a model key answers at once and then nothing
// is said at all.
const posterReadingDelay = 1500 * time.Millisecond

// posterOffFor is how long the bot stops asking after the API said it cannot
// read posters (no model key), so every poster is not one more wasted call.
const posterOffFor = 10 * time.Minute

// readPosterHints asks arena-api what the uploaded poster says and keeps the
// answer in the draft as hints (wizard_hints.go). The model key is on the API
// (POST .../media/{id}/poster-facts); when the API has none, or the reading
// fails, the wizard simply asks everything as before.
func (b *Bot) readPosterHints(ctx context.Context, chatID int64, loc, jwt string, orgID uuid.UUID, mediaID string, d *Draft) {
	if time.Now().Unix() < b.posterOffUntil.Load() {
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_read_off", nil), nil)
		return
	}
	done := make(chan struct{})
	notice := time.AfterFunc(posterReadingDelay, func() {
		defer close(done)
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_reading", nil), nil)
	})
	facts, err := b.arena.PosterFacts(ctx, jwt, orgID, mediaID)
	if !notice.Stop() {
		<-done // the notice is already on its way: let it finish first
	}
	if err != nil {
		if posterReaderOff(err) {
			b.posterOffUntil.Store(time.Now().Add(posterOffFor).Unix())
			b.logger.Info("eventbot: poster reading is off on arena-api")
			b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_read_off", nil), nil)
			return
		}
		b.logger.Warn("eventbot: poster reading failed", slog.String("error", err.Error()))
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.poster_read_none", nil), nil)
		return
	}
	d.Hints = HintsFromFacts(facts)
	b.send(ctx, chatID, b.wizard.hintsNote(loc, d.Hints), nil)
}

// PosterCheck applies the site's poster rules (4:5 or square within 2 %,
// width ≥ 1080) and returns the message key of the first broken rule.
func PosterCheck(w, h int) string {
	if w <= 0 || h <= 0 {
		return "bot.wz.poster_bad_type"
	}
	ratio := float64(w) / float64(h)
	ok := func(want float64) bool { return ratio > want*(1-posterTolerant) && ratio < want*(1+posterTolerant) }
	if !ok(0.8) && !ok(1.0) {
		return "bot.wz.poster_bad_ratio"
	}
	if w < posterMinWidth {
		return "bot.wz.poster_too_small"
	}
	return ""
}

func (b *Bot) downloadTelegramFile(ctx context.Context, fileID string) ([]byte, error) {
	return b.downloadTelegramFileMax(ctx, fileID, posterMaxBytes)
}

// downloadTelegramFileMax reads a Telegram file; a longer file comes back one
// byte past limit, so the caller can tell it is too big.
func (b *Bot) downloadTelegramFileMax(ctx context.Context, fileID string, limit int64) ([]byte, error) {
	f, err := b.tg.GetFile(ctx, &tgbot.GetFileParams{FileID: fileID})
	if err != nil {
		return nil, err
	}
	// The file link carries the bot token in its path, and net/http repeats
	// the whole URL inside its errors: they reach the log, so the token is
	// dropped with the URL (unwrapURLError).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.tg.FileDownloadLink(f), nil)
	if err != nil {
		return nil, unwrapURLError(err)
	}
	client := b.fileClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, unwrapURLError(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("telegram file download: " + res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, limit+1))
}

// wizardApply feeds one answer, stores the draft and shows the next screen.
func (b *Bot) wizardApply(ctx context.Context, chatID int64, editMsgID *int, from *models.User, ws WizSession, d *Draft, in WizInput) {
	loc := ws.Locale
	turn := newWizardTurn(d)
	note, err := b.wizard.Apply(ctx, ws, d, in)
	b.trackWizard(ctx, from.ID, ws.OrgID, turn, d, err)
	if err != nil {
		if errors.Is(err, ErrCancelled) {
			_ = b.queries.DeleteBotDraft(ctx, from.ID, ws.OrgID)
			b.an.clearDraft(from.ID)
			key, left := "bot.wz.cancelled", b.wizard.unknownLeft(loc, d)
			if d.partlySaved() || left != "" {
				key = "bot.wz.cancelled_partly"
			}
			b.reply(ctx, chatID, editMsgID, joinNotes(b.texts.T(loc, key, nil), left), nil)
			b.showHome(ctx, chatID, nil, from, "")
			return
		}
		if errors.Is(err, ErrSavedExit) {
			if _, serr := b.storeDraft(ctx, from.ID, ws, d); serr != nil {
				b.wizardFail(ctx, chatID, editMsgID, loc, serr)
				return
			}
			b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.wz.draft_kept", nil), nil)
			b.showHome(ctx, chatID, nil, from, "")
			return
		}
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	}
	if _, err := b.storeDraft(ctx, from.ID, ws, d); err != nil {
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	}
	b.wizardRender(ctx, chatID, editMsgID, ws, d, note)
}

func (b *Bot) wizardRender(ctx context.Context, chatID int64, editMsgID *int, ws WizSession, d *Draft, note string) {
	if d.Mode == ModeEdit && d.Step == stPreview {
		// The preview is where the organizer decides: a change made elsewhere
		// is said here, not only after «Publish» (wizard_conflict.go).
		var drawn bool
		if note, drawn = b.renderCheckedPreview(ctx, chatID, editMsgID, ws, d, note); drawn {
			return
		}
	}
	if d.Step == stSPlanFile && d.PlanIntakeID != "" {
		// The draft shows the waiting screen only while the intake is open; a
		// stale id (final or gone) is forgotten and the plan question is asked.
		b.syncDraftIntake(ctx, chatID, ws, d)
	}
	screen, err := b.wizard.Render(ctx, ws, d)
	if err != nil {
		b.wizardFail(ctx, chatID, editMsgID, ws.Locale, err)
		return
	}
	text := screen.Text
	if note != "" {
		text = note + "\n\n" + text
	}
	b.reply(ctx, chatID, editMsgID, text, b.withDescriptionEditor(chatID, ws, d, wizardKeyboard(screen)))
}

// withDescriptionEditor puts the «Править в редакторе» button on the
// description question of an EXISTING event (RT-12: the mini app editor opens
// on the text the event holds now). The create wizard has no event yet, so it
// gets none; the row goes above the navigation row, like on the letter screen.
func (b *Bot) withDescriptionEditor(chatID int64, ws WizSession, d *Draft, kb *models.InlineKeyboardMarkup) *models.InlineKeyboardMarkup {
	if d.Mode != ModeEdit || d.Step != stXDescription {
		return kb
	}
	row := b.miniappDescriptionRow(chatID, ws.Superadmin, ws.Locale, d.Event.EventID)
	if row == nil {
		return kb
	}
	if kb == nil || len(kb.InlineKeyboard) == 0 {
		return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}}
	}
	rows := kb.InlineKeyboard
	last := len(rows) - 1
	out := make([][]models.InlineKeyboardButton, 0, len(rows)+1)
	out = append(out, rows[:last]...)
	out = append(out, row, rows[last])
	return &models.InlineKeyboardMarkup{InlineKeyboard: out}
}

// refreshAll reads every date of an edited event again and stores what it
// found. A failed read changes nothing: the preview and the save read again.
func (b *Bot) refreshAll(ctx context.Context, tgID int64, ws WizSession, d *Draft) string {
	found, err := b.wizard.refreshDates(ctx, b.arena, ws, d, freshAll)
	if err != nil {
		b.logger.Warn("eventbot: the dates of an edited event could not be read again", slog.String("error", routeOnly(err)))
		return ""
	}
	b.keepDraft(ctx, tgID, ws, d)
	return newsNote(found.news)
}

// refreshOnResume brings an edited event's dates up to the site when the
// person comes back to the draft, for example from the "Sessions" button. The
// preview does its own read when it is drawn.
func (b *Bot) refreshOnResume(ctx context.Context, tgID int64, ws WizSession, d *Draft) string {
	if d.Mode != ModeEdit || d.Step == stPreview {
		return ""
	}
	return b.refreshAll(ctx, tgID, ws, d)
}

// unreadDates reports existing dates this version of the bot has not read yet.
func (d *Draft) unreadDates() bool {
	for _, s := range d.Sessions {
		if s.SessionID != "" && !s.Gone && s.SaleCurrency == "" {
			return true
		}
	}
	return false
}

func wizardKeyboard(s Screen) *models.InlineKeyboardMarkup {
	if len(s.Buttons) == 0 {
		return nil
	}
	rows := make([][]models.InlineKeyboardButton, 0, len(s.Buttons))
	for _, r := range s.Buttons {
		row := make([]models.InlineKeyboardButton, 0, len(r))
		for _, btn := range r {
			data := "wz:" + btn.Data
			if strings.HasPrefix(btn.Data, planDataPrefix) || strings.HasPrefix(btn.Data, openEventData) {
				data = btn.Data // a press of the plan intake or of the event card, not of the wizard
			}
			if btn.URL != "" {
				row = append(row, models.InlineKeyboardButton{Text: btn.Label, URL: btn.URL})
				continue
			}
			row = append(row, models.InlineKeyboardButton{Text: btn.Label, CallbackData: data})
		}
		rows = append(rows, row)
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// wizardSave runs the save and reports the outcome. For an edited event it
// first reads the event and the dates it is about to send again, and does not
// save when something changed there or cannot be read; force ("save anyway")
// answers what the preview said, it does not skip the read.
func (b *Bot) wizardSave(ctx context.Context, chatID int64, editMsgID *int, from *models.User, ws WizSession, d *Draft, draftID string, force bool) {
	loc := ws.Locale
	if !b.saveGate(ctx, chatID, editMsgID, from.ID, ws, d, force) {
		// Changed elsewhere, or the check could not read the event or its
		// dates: nothing is saved until the person decides (wizard_conflict.go).
		return
	}
	if ask, err := b.wizard.EnsureChannels(ctx, ws, d); err != nil {
		b.wizardFail(ctx, chatID, editMsgID, loc, err)
		return
	} else if ask {
		_, _ = b.storeDraft(ctx, from.ID, ws, d)
		b.wizardRender(ctx, chatID, editMsgID, ws, d, b.texts.T(loc, "bot.wz.err_channels_empty", nil))
		return
	}
	if note := b.wizard.EnsureTickets(loc, d); note != "" {
		_, _ = b.storeDraft(ctx, from.ID, ws, d)
		b.wizardRender(ctx, chatID, editMsgID, ws, d, note)
		return
	}
	b.reply(ctx, chatID, editMsgID, b.texts.T(loc, "bot.wz.saving", nil), nil)
	dates := append([]DraftSession(nil), d.Sessions...)
	out := b.wizard.Save(ctx, b.arena, ws, d, draftID)
	if !out.Done {
		_, _ = b.storeDraft(ctx, from.ID, ws, d)
		when := ""
		if out.FailedIdx >= 0 && out.FailedIdx < len(dates) {
			when = dateLabel(dates[out.FailedIdx])
		}
		if out.Unknown {
			b.showUnknown(ctx, chatID, nil, ws, d, when)
			return
		}
		b.showNotSaved(ctx, chatID, ws, d, when, out.Reason)
		return
	}
	b.wizardDone(ctx, chatID, from, ws, d, true)
}

// wizardDone closes a draft that is on the site in full and says so. next
// shows the screen that follows; without it the caller goes on.
func (b *Bot) wizardDone(ctx context.Context, chatID int64, from *models.User, ws WizSession, d *Draft, next bool) {
	loc := ws.Locale
	_ = b.queries.DeleteBotDraft(ctx, from.ID, ws.OrgID)
	b.an.clearDraft(from.ID)
	b.an.track(ctx, from.ID, &ws.OrgID, "wizard_exit", map[string]any{"step": d.Step, "how": "done"})
	if raw, err := json.Marshal(RememberDefaults(ws.Defaults, d)); err == nil {
		_ = b.queries.UpdateBotTelegramLinkDefaults(ctx, from.ID, raw)
	}
	link := "\n\n" + b.texts.T(loc, "bot.wz.link_none", nil)
	if url := b.salesLink(ctx, ws, d); url != "" {
		link = "\n\n" + b.texts.T(loc, "bot.wz.link_line", map[string]any{"URL": url})
	}
	published := ""
	if d.Publish {
		published = b.texts.T(loc, "bot.wz.saved_published", nil)
	}
	warnings := ""
	if len(d.Saved.Warnings) > 0 {
		warnings = "\n\n⚠ " + strings.Join(d.Saved.Warnings, "\n⚠ ")
	}
	if d.Mode == ModeEdit && !d.Created {
		// An edited event shows where buyers find it, the same line as after
		// creating it; nothing is added for an event that is not published.
		editLink := ""
		if eventID, err := uuid.Parse(d.Event.EventID); err == nil {
			editLink = b.eventLinkLine(ctx, ws.JWT, ws.OrgID, loc, eventID)
		}
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.edit_saved", map[string]any{"Name": Esc(d.Event.Name), "Link": editLink, "Warnings": warnings}), nil)
		if !next {
			return
		}
		if eventID, err := uuid.Parse(d.Event.EventID); err == nil {
			b.showEvent(ctx, chatID, nil, from, eventID, 1)
			return
		}
		b.showHome(ctx, chatID, nil, from, "")
		return
	}
	b.send(ctx, chatID, b.texts.T(loc, "bot.wz.saved", map[string]any{
		"Name": Esc(d.Event.Name), "Published": published, "Link": link, "Warnings": warnings,
	}), nil)
	// A published event comes with the buyer's e-ticket as a PDF — the
	// first date's sample, stamped SAMPLE, with a real code the gate
	// recognises (migration 0119).
	if d.Publish && len(d.Saved.Sessions) > 0 {
		if sessionID, err := uuid.Parse(d.Saved.Sessions[0].SessionID); err == nil {
			b.sendSampleTicket(ctx, chatID, ws.JWT, ws.OrgID, sessionID, loc, d.Event.Name)
		}
	}
	b.sendPaintHint(ctx, chatID, loc, ws, d)
	if next {
		b.showHome(ctx, chatID, nil, from, "")
	}
}

// sendPaintHint follows a new event sold by a seating plan: its seats still
// carry the plan's categories, so the organizer is shown where to paint them
// into the price categories — the seat map (when the bot offers it) and the
// dates of the event, whose card has "Seat layout".
func (b *Bot) sendPaintHint(ctx context.Context, chatID int64, loc string, ws WizSession, d *Draft) {
	eventID, err := uuid.Parse(d.Saved.EventID)
	if err != nil {
		return
	}
	for i, s := range d.Sessions {
		if !s.seated() || i >= len(d.Saved.Sessions) {
			continue
		}
		sessionID, err := uuid.Parse(d.Saved.Sessions[i].SessionID)
		if err != nil {
			continue
		}
		var row []models.InlineKeyboardButton
		if bt, ok := b.schemeButton(chatID, loc, ws.OrgID, eventID, sessionID); ok {
			kb := models.InlineKeyboardButton{Text: bt.Label, URL: bt.URL}
			if bt.WebApp {
				kb = models.InlineKeyboardButton{Text: bt.Label, WebApp: &models.WebAppInfo{URL: bt.URL}}
			}
			row = append(row, kb)
		}
		row = append(row, models.InlineKeyboardButton{Text: b.texts.T(loc, "bot.wz.saved_dates_btn", nil), CallbackData: "ses:list:" + eventID.String()})
		b.send(ctx, chatID, b.texts.T(loc, "bot.wz.saved_paint_hint", nil),
			&models.InlineKeyboardMarkup{InlineKeyboard: append([][]models.InlineKeyboardButton{row}, b.intakeSplitRows(loc, d)...)})
		return
	}
}

// salesLink is the storefront page of the event: <tickets base>/<promoter
// slug>/<event slug> when the event has a promoter with a page (owner
// decision 2026-09-29: the link is the promoter's, the organization's slug
// is a technical detail), otherwise <tickets base>/<org slug>/<event slug>;
// just the landing page when the event slug is not known yet.
func (b *Bot) salesLink(ctx context.Context, ws WizSession, d *Draft) string {
	if b.ticketsBaseURL == "" || !d.Publish {
		return ""
	}
	slug := ""
	if d.Saved.EventID != "" {
		if events, err := b.arena.ListEvents(ctx, ws.JWT, ws.OrgID); err == nil {
			for _, e := range events {
				if e.Id.String() == d.Saved.EventID && e.Slug != nil {
					slug = *e.Slug
				}
			}
		}
	}
	return b.storefrontLink(ctx, ws.JWT, ws.OrgID, d.Event.PromoterID, slug)
}

// storefrontLink builds the buyers' page from the promoter (when it has a
// page of its own) or the organization, plus the event slug when it is known.
func (b *Bot) storefrontLink(ctx context.Context, jwt string, orgID uuid.UUID, promoterID, eventSlug string) string {
	if b.ticketsBaseURL == "" {
		return ""
	}
	promoterSlug := ""
	if promoterID != "" {
		if promoters, err := b.arena.Promoters(ctx, jwt, orgID); err == nil {
			for _, p := range promoters {
				if p.ID == promoterID && p.Slug != "" {
					promoterSlug = p.Slug
				}
			}
		}
	}
	// The organization's slug is only read when the promoter has no page of
	// its own, as before. The address shape itself lives in publicurl.Page,
	// shared with the event card's public_url.
	orgSlug := ""
	if promoterSlug == "" {
		slug, err := b.arena.OrganizationSlug(ctx, jwt, orgID)
		if err != nil || slug == "" {
			return ""
		}
		orgSlug = slug
	}
	return publicurl.Page(b.ticketsBaseURL, orgSlug, promoterSlug, eventSlug)
}

// eventLink is the buyers' page of a PUBLISHED event that already has its
// slug; "" for a draft, an archived event or an event without a page yet.
func (b *Bot) eventLink(ctx context.Context, jwt string, orgID uuid.UUID, ev openapi.EventItem) string {
	if ev.Status != openapi.EventItemStatusPublished || ev.Slug == nil || *ev.Slug == "" {
		return ""
	}
	promoter := ""
	if ev.PromoterId != nil {
		promoter = ev.PromoterId.String()
	}
	return b.storefrontLink(ctx, jwt, orgID, promoter, *ev.Slug)
}

// eventLinkLine is that link as a message paragraph ("\n\n🔗 …"), or "" when
// the event has none to show.
func (b *Bot) eventLinkLine(ctx context.Context, jwt string, orgID uuid.UUID, loc string, eventID uuid.UUID) string {
	ev, err := b.arena.GetEvent(ctx, jwt, eventID)
	if err != nil {
		return ""
	}
	url := b.eventLink(ctx, jwt, orgID, ev)
	if url == "" {
		return ""
	}
	return "\n\n" + b.texts.T(loc, "bot.wz.link_line", map[string]any{"URL": url})
}

func (b *Bot) wizardFail(ctx context.Context, chatID int64, editMsgID *int, loc string, err error) {
	b.logger.Error("eventbot: wizard failed", slog.String("error", err.Error()))
	key := "bot.error_generic"
	if IsAPIError(err, http.StatusForbidden) {
		key = "bot.wz.err_forbidden"
	}
	b.reply(ctx, chatID, editMsgID, b.texts.T(loc, key, nil), b.backKeyboard(loc, "home"))
}
