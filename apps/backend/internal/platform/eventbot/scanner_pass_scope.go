package eventbot

// scanner_pass_scope.go — the entrance limit of a controller pass (spec 69,
// MA-19): which categories, or which sectors, the pass lets in. The organizer
// marks NAMES; the marks apply to every date of the pass.
//
// The API reads an empty list as "every category". So a date that has none of
// the marked names is never sent at all: spPassDatesBody refuses the whole
// choice and names the date.
//
// Presses, all of the "scanner_pass" dialog (spWizardPress):
//
//	sp:cg           open the choice from the phones screen
//	sp:c:<i>        a name on or off              sp:ca   all categories
//	sp:sm / sp:cm   by sectors / by categories    sp:ok   done
//	sp:bk           back to the phones screen     sp:en:<pass>  change a pass

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const spStepEntrance = "entrance" // the choice of the entrance is on screen

const (
	spMaxChoices    = 90  // switches on the screen (Telegram takes 100 buttons)
	spMaxNamesRunes = 600 // the marked names in a text line
)

var scannerEntranceKeys = []string{
	"bot.scan.entry_all", "bot.scan.entry_tiers", "bot.scan.entry_sectors", "bot.scan.entry_mixed",
	"bot.scan.entry_nothing", "bot.scan.entry_limited", "bot.scan.entry_empty",
	"bot.scan.entry_btn", "bot.scan.entry_limit_btn", "bot.scan.advice",
	"bot.scan.entry_q_tiers", "bot.scan.entry_q_sectors",
	"bot.scan.entry_all_btn", "bot.scan.entry_by_sectors_btn", "bot.scan.entry_by_tiers_btn", "bot.scan.entry_done_btn",
	"bot.scan.entry_mixed_note", "bot.scan.entry_hidden_note", "bot.scan.entry_gone_note", "bot.scan.entry_saved",
	"bot.scan.err_entry_date_tiers", "bot.scan.err_entry_date_sectors", "bot.scan.err_entry_pick",
	"bot.scan.err_entry_again", "bot.scan.err_entry_changed", "bot.scan.err_tier", "bot.scan.err_invalid",
}

func init() { MessageKeys = append(MessageKeys, scannerEntranceKeys...) }

// spItem is a category (Ref is its id) or a section (Ref is its key) of a date.
type spItem struct {
	Name string `json:"n"`
	Ref  string `json:"r"`
}

// spDate is one date of a pass with what it can be limited to. PlanID and
// Sectors are set only when the bound seating plan was read.
type spDate struct {
	ID      uuid.UUID  `json:"id"`
	Label   string     `json:"label"`
	Tiers   []spItem   `json:"tiers,omitempty"`
	PlanID  *uuid.UUID `json:"plan,omitempty"`
	Sectors []spItem   `json:"sectors,omitempty"`
}

func (d spDate) items(sectors bool) []spItem {
	if sectors {
		return d.Sectors
	}
	return d.Tiers
}

// spLimit is the marked names. No name means no limit.
type spLimit struct {
	Sectors bool     `json:"sectors,omitempty"`
	Names   []string `json:"names,omitempty"`
}

// spEntrance is the choice of the entrance inside the scanner_pass dialog.
type spEntrance struct {
	Dates     []spDate `json:"dates"`
	SectorsOK bool     `json:"sectors_ok,omitempty"`
	Limit     spLimit  `json:"limit"` // what the new pass gets
	Draft     spLimit  `json:"draft"` // the marks on the open screen
	// MustPick: an empty screen must not become "every category" by "Done"
	// alone; the person marks a name or presses "All categories".
	MustPick bool `json:"must_pick,omitempty"`
	Mixed    bool `json:"mixed,omitempty"`  // the dates have different limits
	Hidden   bool `json:"hidden,omitempty"` // a stored sector limit cannot be shown
	Gone     bool `json:"gone,omitempty"`   // the stored categories no longer exist
	Taken    bool `json:"taken,omitempty"`  // another pass already covers a date
}

// spNames are the distinct names over the dates, in the order of first sight.
func spNames(dates []spDate, sectors bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, d := range dates {
		for _, it := range d.items(sectors) {
			if it.Name != "" && !seen[it.Name] {
				seen[it.Name] = true
				out = append(out, it.Name)
			}
		}
	}
	return out
}

// spSectorChoice reports whether the dates may be limited by sectors.
func spSectorChoice(enabled bool, dates []spDate) bool {
	if !enabled || len(dates) == 0 {
		return false
	}
	for _, d := range dates {
		if d.PlanID == nil {
			return false
		}
	}
	return len(spNames(dates, true)) >= 2
}

// spHasChoice reports whether limiting the entrance means anything.
func spHasChoice(dates []spDate, sectorsOK bool) bool {
	return sectorsOK || len(spNames(dates, false)) >= 2
}

// spRefs are the ids (or section keys) of the marked names on one date.
func spRefs(d spDate, names []string, sectors bool) []string {
	marked := map[string]bool{}
	for _, n := range names {
		marked[n] = true
	}
	var out []string
	seen := map[string]bool{}
	for _, it := range d.items(sectors) {
		if marked[it.Name] && !seen[it.Ref] {
			seen[it.Ref] = true
			out = append(out, it.Ref)
		}
	}
	return out
}

// spPassDatesBody is the "sessions" of a request. bad is -1 when the body is
// good; otherwise it is the date that has none of the marked names, and there
// is NO body: an empty list would open that date to everybody.
func spPassDatesBody(dates []spDate, l spLimit) (body []ScannerPassDate, bad int) {
	body = make([]ScannerPassDate, 0, len(dates))
	for i, d := range dates {
		out := ScannerPassDate{SessionID: d.ID}
		if len(l.Names) > 0 {
			refs := spRefs(d, l.Names, l.Sectors)
			if len(refs) == 0 {
				return nil, i
			}
			if l.Sectors {
				if d.PlanID == nil {
					return nil, i
				}
				out.PlanVersionID, out.SectorKeys = d.PlanID, refs
			} else {
				for _, ref := range refs {
					id, err := uuid.Parse(ref)
					if err != nil {
						return nil, i
					}
					out.TierIDs = append(out.TierIDs, id)
				}
			}
		}
		body = append(body, out)
	}
	return body, -1
}

// spOffered keeps the names that some date still has, in the order on screen.
func spOffered(dates []spDate, l spLimit) []string {
	marked := map[string]bool{}
	for _, n := range l.Names {
		marked[n] = true
	}
	var out []string
	for _, n := range spNames(dates, l.Sectors) {
		if marked[n] {
			out = append(out, n)
		}
	}
	return out
}

// spToggle marks or unmarks the i-th name of the screen.
func spToggle(dates []spDate, l spLimit, arg string) spLimit {
	names := spNames(dates, l.Sectors)
	i, err := strconv.Atoi(arg)
	if err != nil || i < 0 || i >= len(names) || i >= spMaxChoices {
		return l
	}
	out := spLimit{Sectors: l.Sectors}
	was := false
	for _, n := range l.Names {
		if n == names[i] {
			was = true
			continue
		}
		out.Names = append(out.Names, n)
	}
	if !was {
		out.Names = append(out.Names, names[i])
	}
	out.Names = spOffered(dates, out)
	return out
}

// spDateLimited reports whether the stored date of a pass has any limit.
func spDateLimited(s openapi.ScannerAppPassSession) bool {
	return !s.AllTiers || spDateBySector(s)
}

func spDateBySector(s openapi.ScannerAppPassSession) bool {
	return s.PlanVersionId != nil || (s.SectorKeys != nil && len(*s.SectorKeys) > 0)
}

// spStoredRefs are the ids (or section keys) a stored date of a pass holds.
func spStoredRefs(s openapi.ScannerAppPassSession, sectors bool) []string {
	var out []string
	if sectors {
		if s.SectorKeys != nil {
			out = append(out, *s.SectorKeys...)
		}
		return out
	}
	for _, id := range s.TierIds {
		out = append(out, id.String())
	}
	return out
}

func spSameSet(a, b []string) bool {
	in := map[string]bool{}
	for _, v := range a {
		in[v] = true
	}
	other := map[string]bool{}
	for _, v := range b {
		if !in[v] {
			return false
		}
		other[v] = true
	}
	return len(in) == len(other)
}

// spStored reads the stored limit of a pass as marks over its dates.
//
//	mustPick  the pass is limited, and there is nothing to mark
//	mixed     marks cannot say the limit exactly (the dates differ)
//	hidden    a date is limited by sectors that cannot be shown
func spStored(dates []spDate, stored []openapi.ScannerAppPassSession, sectorsOK bool) (l spLimit, mustPick, mixed, hidden bool) {
	byID := map[uuid.UUID]spDate{}
	for _, d := range dates {
		byID[d.ID] = d
	}
	limited, bySector := false, false
	for _, s := range stored {
		limited = limited || spDateLimited(s)
		bySector = bySector || spDateBySector(s)
	}
	if !limited {
		return spLimit{}, false, false, false
	}
	l.Sectors = bySector && sectorsOK
	hidden = bySector && !l.Sectors
	marked := map[string]bool{}
	for _, s := range stored {
		if !spDateLimited(s) || spDateBySector(s) != l.Sectors {
			continue
		}
		d := byID[s.SessionId]
		if l.Sectors && (s.PlanVersionId == nil || d.PlanID == nil || *s.PlanVersionId != *d.PlanID) {
			hidden = true // the date was bound to another plan since
			continue
		}
		refs := map[string]bool{}
		for _, r := range spStoredRefs(s, l.Sectors) {
			refs[r] = true
		}
		for _, it := range d.items(l.Sectors) {
			if refs[it.Ref] {
				marked[it.Name] = true
			}
		}
	}
	for _, n := range spNames(dates, l.Sectors) {
		if marked[n] {
			l.Names = append(l.Names, n)
		}
	}
	for _, s := range stored {
		if !spDateLimited(s) || spDateBySector(s) != l.Sectors ||
			!spSameSet(spStoredRefs(s, l.Sectors), spRefs(byID[s.SessionId], l.Names, l.Sectors)) {
			mixed = true
		}
	}
	return l, len(l.Names) == 0, mixed, hidden
}

// spCovered reports whether a pass that is on already covers one of the dates.
func spCovered(passes []ScannerPass, dates []spDate, now time.Time) bool {
	chosen := map[uuid.UUID]bool{}
	for _, d := range dates {
		chosen[d.ID] = true
	}
	for _, p := range passes {
		if spStatus(p, now) != "on" {
			continue
		}
		for _, s := range p.Sessions {
			if chosen[s.SessionId] {
				return true
			}
		}
	}
	return false
}

// ─── reading ──────────────────────────────────────────────────────────────────

// spReadDates reads the categories of each date and, when withSectors, the
// sections of its bound plan. A plan that cannot be read leaves the date
// without sectors.
func (b *Bot) spReadDates(ctx context.Context, jwt string, orgID uuid.UUID, items []openapi.SessionItem, labels []string, withSectors bool) ([]spDate, error) {
	plans := map[uuid.UUID][]spItem{}
	out := make([]spDate, 0, len(items))
	for i, s := range items {
		tiers, err := b.arena.ListTiers(ctx, jwt, orgID, s.EventId, s.Id)
		if err != nil {
			return nil, err
		}
		d := spDate{ID: s.Id, Label: labels[i]}
		for _, t := range tiers {
			d.Tiers = append(d.Tiers, spItem{Name: strings.TrimSpace(t.Name), Ref: t.Id.String()})
		}
		if withSectors && s.SeatingPlanVersionId != nil {
			version := *s.SeatingPlanVersionId
			sectors, read := plans[version]
			if !read {
				sections, found, err := b.arena.PlanSections(ctx, jwt, s.VenueId, version)
				if err != nil {
					b.logger.Warn("eventbot: plan sections not read", slog.String("session_id", s.Id.String()), slog.String("error", err.Error()))
				} else if found {
					sectors = []spItem{}
					for _, sec := range sections {
						name := strings.TrimSpace(sec.Name)
						if name == "" {
							name = strings.TrimSpace(sec.Key)
						}
						if name != "" {
							sectors = append(sectors, spItem{Name: name, Ref: sec.Key})
						}
					}
				}
				plans[version] = sectors
			}
			if sectors != nil {
				d.PlanID, d.Sectors = &version, sectors
			}
		}
		out = append(out, d)
	}
	return out, nil
}

// spSessionItems reads the dates of the events and returns the wanted ones in
// the wanted order. A date that is not there any more is a 404.
func (b *Bot) spSessionItems(ctx context.Context, jwt string, orgID uuid.UUID, ids, eventIDs []uuid.UUID) ([]openapi.SessionItem, error) {
	known := map[uuid.UUID]openapi.SessionItem{}
	read := map[uuid.UUID]bool{}
	for _, ev := range eventIDs {
		if read[ev] {
			continue
		}
		read[ev] = true
		sessions, err := b.arena.ListSessions(ctx, jwt, orgID, ev)
		if err != nil {
			return nil, err
		}
		for _, s := range sessions {
			known[s.Id] = s
		}
	}
	out := make([]openapi.SessionItem, 0, len(ids))
	for _, id := range ids {
		s, ok := known[id]
		if !ok {
			return nil, &APIError{Status: 404, Code: "session.not_found"}
		}
		out = append(out, s)
	}
	return out, nil
}

// spPassDates reads the dates of an existing pass.
func (b *Bot) spPassDates(ctx context.Context, jwt string, id *Identity, p ScannerPass) ([]spDate, error) {
	if len(p.Sessions) == 0 {
		return nil, &APIError{Status: 404, Code: "session.not_found"}
	}
	ids := make([]uuid.UUID, 0, len(p.Sessions))
	events := make([]uuid.UUID, 0, len(p.Sessions))
	for _, s := range p.Sessions {
		ids, events = append(ids, s.SessionId), append(events, s.EventId)
	}
	items, err := b.spSessionItems(ctx, jwt, id.Current.OrgID, ids, events)
	if err != nil {
		return nil, err
	}
	tz := b.spTimezone(ctx, jwt, id, p)
	labels := make([]string, len(items))
	for i, s := range items {
		labels[i] = FormatWhen(s.StartAt, tz)
	}
	return b.spReadDates(ctx, jwt, id.Current.OrgID, items, labels, true)
}

// spNewEntrance reads what the chosen dates of a new pass can be limited to.
// The marks made before are carried over.
func (b *Bot) spNewEntrance(ctx context.Context, jwt string, id *Identity, st scannerPassDialog) (*spEntrance, error) {
	orgID := id.Current.OrgID
	var ids []uuid.UUID
	var labels []string
	for _, s := range st.Sessions {
		if s.On {
			ids, labels = append(ids, s.ID), append(labels, s.Label)
		}
	}
	items, err := b.spSessionItems(ctx, jwt, orgID, ids, []uuid.UUID{st.EventID})
	if err != nil {
		return nil, err
	}
	passes, enabled, err := b.arena.ScannerPassPage(ctx, jwt, orgID, &st.EventID)
	if err != nil {
		return nil, err
	}
	for _, s := range items {
		if s.SeatingPlanVersionId == nil {
			enabled = false
		}
	}
	dates, err := b.spReadDates(ctx, jwt, orgID, items, labels, enabled)
	if err != nil {
		return nil, err
	}
	ent := &spEntrance{Dates: dates, SectorsOK: spSectorChoice(enabled, dates), Taken: spCovered(passes, dates, time.Now())}
	if st.Entrance != nil {
		ent.Limit = st.Entrance.Limit
	}
	return ent, nil
}

// ─── the texts ────────────────────────────────────────────────────────────────

// spEntranceText is "Entrance: …" for the marks.
func (b *Bot) spEntranceText(loc string, l spLimit) string {
	if len(l.Names) == 0 {
		return b.texts.T(loc, "bot.scan.entry_all", nil)
	}
	key := "bot.scan.entry_tiers"
	if l.Sectors {
		key = "bot.scan.entry_sectors"
	}
	return b.texts.T(loc, key, map[string]any{"List": Esc(truncate(strings.Join(l.Names, ", "), spMaxNamesRunes))})
}

// spCardEntrance is the entrance line of a pass card. A limit that cannot be
// read is never shown as "all categories".
func (b *Bot) spCardEntrance(ctx context.Context, jwt string, id *Identity, p ScannerPass) string {
	loc := id.Locale()
	limited := false
	for _, s := range p.Sessions {
		limited = limited || spDateLimited(s)
	}
	if !limited {
		return b.texts.T(loc, "bot.scan.entry_all", nil)
	}
	dates, err := b.spPassDates(ctx, jwt, id, p)
	if err != nil {
		b.logger.Warn("eventbot: pass entrance not read", slog.String("pass_id", p.Id.String()), slog.String("error", err.Error()))
		return b.texts.T(loc, "bot.scan.entry_limited", nil)
	}
	l, nothing, mixed, hidden := spStored(dates, p.Sessions, true)
	switch {
	case hidden:
		return b.texts.T(loc, "bot.scan.entry_limited", nil)
	case mixed:
		return b.texts.T(loc, "bot.scan.entry_mixed", nil)
	case nothing:
		return b.texts.T(loc, "bot.scan.entry_nothing", nil)
	}
	return b.spEntranceText(loc, l)
}

// spDateRefusal says which date has none of the marked names.
func (b *Bot) spDateRefusal(loc string, d spDate, sectors bool) string {
	key := "bot.scan.err_entry_date_tiers"
	if sectors {
		key = "bot.scan.err_entry_date_sectors"
	}
	return b.texts.T(loc, key, map[string]any{"Date": Esc(d.Label)})
}

// ─── the screens ──────────────────────────────────────────────────────────────

// spRenderPhones draws the phone-count step with the entrance of the new pass.
func (b *Bot) spRenderPhones(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog) {
	loc := id.Locale()
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepDevices)
	var numbers []models.InlineKeyboardButton
	for _, n := range spDeviceChoices {
		numbers = append(numbers, models.InlineKeyboardButton{Text: strconv.Itoa(n), CallbackData: "sp:d:" + strconv.Itoa(n)})
	}
	text := b.texts.T(loc, "bot.scan.devices_q", nil)
	rows := [][]models.InlineKeyboardButton{numbers}
	// A limit that is set is always on screen, also when the dates chosen now
	// give no other choice: no pass is made with a limit nobody sees.
	if ent := st.Entrance; ent != nil && (len(ent.Limit.Names) > 0 || spHasChoice(ent.Dates, ent.SectorsOK)) {
		text += "\n\n" + b.spEntranceText(loc, ent.Limit)
		limit := spBtn(b.texts.T(loc, "bot.scan.entry_limit_btn", nil), "sp:cg")
		if ent.Taken && len(ent.Limit.Names) == 0 {
			// A second door without a limit: the advice, and the way there first.
			text += "\n\n" + b.texts.T(loc, "bot.scan.advice", nil)
			rows = [][]models.InlineKeyboardButton{limit, numbers}
		} else {
			rows = append(rows, limit)
		}
	}
	rows = append(rows, spBtn("« "+b.texts.T(loc, "bot.btn_back", nil), "sp:t:-1"), b.spCancelRow(loc, st.EventID))
	b.reply(ctx, chatID, editMsgID, text, &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// spRenderEntrance draws the choice of categories or sectors.
func (b *Bot) spRenderEntrance(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog, note string) {
	loc := id.Locale()
	ent := st.Entrance
	if editMsgID != nil {
		st.MsgID = *editMsgID
	}
	b.saveScannerPassState(ctx, id.Link.TelegramUserID, st, spStepEntrance)
	key := "bot.scan.entry_q_tiers"
	if ent.Draft.Sectors {
		key = "bot.scan.entry_q_sectors"
	}
	text := note + b.texts.T(loc, key, map[string]any{"Label": Esc(st.Label)})
	if st.PassID != nil {
		switch {
		case ent.Hidden:
			text += "\n\n" + b.texts.T(loc, "bot.scan.entry_hidden_note", nil)
		case ent.Mixed:
			text += "\n\n" + b.texts.T(loc, "bot.scan.entry_mixed_note", nil)
		case ent.Gone:
			text += "\n\n" + b.texts.T(loc, "bot.scan.entry_gone_note", nil)
		}
	}
	if ent.MustPick && len(ent.Draft.Names) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.scan.entry_empty", nil)
	} else {
		text += "\n\n" + b.spEntranceText(loc, ent.Draft)
	}

	marked := map[string]bool{}
	for _, n := range ent.Draft.Names {
		marked[n] = true
	}
	var rows [][]models.InlineKeyboardButton
	for i, n := range spNames(ent.Dates, ent.Draft.Sectors) {
		if i >= spMaxChoices {
			break
		}
		mark := "⬜ "
		if marked[n] {
			mark = "✅ "
		}
		rows = append(rows, spBtn(mark+truncate(n, 40), "sp:c:"+strconv.Itoa(i)))
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.entry_all_btn", nil), "sp:ca"))
	switch {
	case ent.Draft.Sectors:
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.entry_by_tiers_btn", nil), "sp:cm"))
	case ent.SectorsOK:
		rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.entry_by_sectors_btn", nil), "sp:sm"))
	}
	rows = append(rows, spBtn(b.texts.T(loc, "bot.scan.entry_done_btn", nil), "sp:ok"))
	if st.PassID != nil {
		rows = append(rows, spBtn("« "+b.texts.T(loc, "bot.scan.back_card_btn", nil), "sp:v:"+st.PassID.String()), b.spHomeRow(loc))
	} else {
		rows = append(rows, spBtn("« "+b.texts.T(loc, "bot.btn_back", nil), "sp:bk"), b.spCancelRow(loc, st.EventID))
	}
	b.reply(ctx, chatID, editMsgID, text, &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// spToPhones shows the phones step, or the choice again when the marks made
// before do not fit the dates chosen now. The marks are never dropped silently.
func (b *Bot) spToPhones(ctx context.Context, chatID int64, editMsgID *int, id *Identity, st scannerPassDialog) {
	loc := id.Locale()
	ent := st.Entrance
	if len(ent.Limit.Names) == 0 {
		ent.Limit = spLimit{}
		b.spRenderPhones(ctx, chatID, editMsgID, id, st)
		return
	}
	note := ""
	if ent.Limit.Sectors && !ent.SectorsOK {
		ent.Draft = spLimit{}
		note = b.texts.T(loc, "bot.scan.err_entry_again", nil)
	} else if _, bad := spPassDatesBody(ent.Dates, ent.Limit); bad >= 0 {
		ent.Draft = spLimit{Sectors: ent.Limit.Sectors, Names: spOffered(ent.Dates, ent.Limit)}
		note = b.spDateRefusal(loc, ent.Dates[bad], ent.Limit.Sectors)
	} else {
		ent.Limit.Names = spOffered(ent.Dates, ent.Limit)
		b.spRenderPhones(ctx, chatID, editMsgID, id, st)
		return
	}
	ent.MustPick = len(ent.Draft.Names) == 0
	b.spRenderEntrance(ctx, chatID, editMsgID, id, st, note+"\n\n")
}

// spEntrancePress handles the presses of the choice; the caller holds the
// person's lock and has loaded the state.
func (b *Bot) spEntrancePress(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, st scannerPassDialog, kind, arg string) {
	loc := id.Locale()
	ent := st.Entrance
	switch kind {
	case "cg":
		ent.Draft = ent.Limit
		if len(ent.Draft.Names) == 0 {
			ent.Draft = spLimit{Sectors: ent.SectorsOK && len(spNames(ent.Dates, false)) < 2}
		}
		ent.MustPick = false
	case "c":
		ent.Draft = spToggle(ent.Dates, ent.Draft, arg)
	case "ca":
		ent.Draft.Names, ent.MustPick = nil, false
	case "sm":
		if ent.SectorsOK && !ent.Draft.Sectors {
			// Dropped marks: "Done" alone must not open the entrance to all.
			ent.MustPick = ent.MustPick || len(ent.Draft.Names) > 0
			ent.Draft = spLimit{Sectors: true}
		}
	case "cm":
		if ent.Draft.Sectors {
			ent.MustPick = ent.MustPick || len(ent.Draft.Names) > 0
			ent.Draft = spLimit{}
		}
	case "bk":
		// Back without "Done": the marks of the screen are dropped.
		if _, bad := spPassDatesBody(ent.Dates, ent.Limit); bad >= 0 || (ent.Limit.Sectors && len(ent.Limit.Names) > 0 && !ent.SectorsOK) {
			b.spRenderDates(ctx, chatID, editMsgID, id, st, "")
			return
		}
		b.spRenderPhones(ctx, chatID, editMsgID, id, st)
		return
	case "ok":
		if len(ent.Draft.Names) == 0 && ent.MustPick {
			b.spRenderEntrance(ctx, chatID, editMsgID, id, st, b.texts.T(loc, "bot.scan.err_entry_pick", nil)+"\n\n")
			return
		}
		body, bad := spPassDatesBody(ent.Dates, ent.Draft)
		if bad >= 0 {
			b.spRenderEntrance(ctx, chatID, editMsgID, id, st, b.spDateRefusal(loc, ent.Dates[bad], ent.Draft.Sectors)+"\n\n")
			return
		}
		if st.PassID != nil {
			b.spSaveEntrance(ctx, chatID, editMsgID, id, jwt, st, body)
			return
		}
		ent.Limit, ent.MustPick = ent.Draft, false
		b.spRenderPhones(ctx, chatID, editMsgID, id, st)
		return
	}
	b.spRenderEntrance(ctx, chatID, editMsgID, id, st, "")
}

// spOpenEntrance opens the choice for an existing pass, marked as it is now.
func (b *Bot) spOpenEntrance(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, passID uuid.UUID, note string) {
	back := "sp:v:" + passID.String()
	pass, err := b.arena.GetScannerPass(ctx, jwt, id.Current.OrgID, passID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	if spStatus(pass, time.Now()) == "off" {
		b.spReplyCard(ctx, chatID, editMsgID, id, jwt, pass, "")
		return
	}
	dates, err := b.spPassDates(ctx, jwt, id, pass)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, back)
		return
	}
	event, _ := spPassEvent(pass)
	_, enabled, err := b.arena.ScannerPassPage(ctx, jwt, id.Current.OrgID, &event)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, back)
		return
	}
	ent := &spEntrance{Dates: dates, SectorsOK: spSectorChoice(enabled, dates)}
	ent.Draft, ent.MustPick, ent.Mixed, ent.Hidden = spStored(dates, pass.Sessions, ent.SectorsOK)
	ent.Gone = ent.MustPick
	if len(ent.Draft.Names) == 0 && !ent.MustPick {
		ent.Draft.Sectors = ent.SectorsOK && len(spNames(dates, false)) < 2
	}
	st := scannerPassDialog{OrgID: id.Current.OrgID, EventID: event, Label: pass.Label, PassID: &passID, Entrance: ent}
	b.spRenderEntrance(ctx, chatID, editMsgID, id, st, note)
}

// spSaveEntrance writes the limit of an existing pass. The API replaces the
// dates as a whole, so a pass whose dates changed meanwhile is shown again.
func (b *Bot) spSaveEntrance(ctx context.Context, chatID int64, editMsgID *int, id *Identity, jwt string, st scannerPassDialog, body []ScannerPassDate) {
	loc := id.Locale()
	orgID, passID := id.Current.OrgID, *st.PassID
	back := "sp:v:" + passID.String()
	pass, err := b.arena.GetScannerPass(ctx, jwt, orgID, passID)
	if err != nil {
		b.leaveScannerPass(ctx, id.Link.TelegramUserID)
		b.spError(ctx, chatID, editMsgID, id, err, "home")
		return
	}
	if spStatus(pass, time.Now()) == "off" {
		b.leaveScannerPass(ctx, id.Link.TelegramUserID)
		b.spReplyCard(ctx, chatID, editMsgID, id, jwt, pass, b.texts.T(loc, "bot.scan.err_revoked", nil)+"\n\n")
		return
	}
	var now, shown []string
	for _, s := range pass.Sessions {
		now = append(now, s.SessionId.String())
	}
	for _, d := range body {
		shown = append(shown, d.SessionID.String())
	}
	if !spSameSet(now, shown) {
		b.leaveScannerPass(ctx, id.Link.TelegramUserID)
		b.spOpenEntrance(ctx, chatID, editMsgID, id, jwt, passID, b.texts.T(loc, "bot.scan.err_entry_changed", nil)+"\n\n")
		return
	}
	updated, err := b.arena.SetScannerPassDates(ctx, jwt, orgID, passID, body)
	b.leaveScannerPass(ctx, id.Link.TelegramUserID)
	if err != nil {
		b.spError(ctx, chatID, editMsgID, id, err, back)
		return
	}
	b.spReplyCard(ctx, chatID, editMsgID, id, jwt, updated, b.texts.T(loc, "bot.scan.entry_saved", nil)+"\n\n")
}
