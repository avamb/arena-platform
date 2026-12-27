package eventbot

// menu_sections.go — the main menu in sections (2026-11-12). The home screen
// keeps nine buttons and the "First steps" block; the rest of the functions
// sit one level down on the screens of the "mn:" prefix. Every old callback
// of the flat menu still works: only the screen that carries its button moved.
//
// The section screens are stateless: a title, buttons, and the way home. No
// dialog kind belongs to "mn:", so a press of it ends every open dialog like
// any press that is not a dialog's own (dialog_owners.go).

import (
	"context"
	"log/slog"
	"strings"

	"github.com/go-telegram/bot/models"
)

// menuSectionPrefix is the callback prefix of the section screens.
const menuSectionPrefix = "mn"

// stepButtonData maps each first step the bot knows to the press of its button.
var stepButtonData = map[string]string{
	"org_data":   "og:h",
	"payments":   "mn:pay",
	"event":      "wz:new",
	"sales_link": "ql:menu",
}

type button = models.InlineKeyboardButton

func (b *Bot) mnBtn(loc, key, data string) []button {
	return []button{{Text: b.texts.T(loc, key, nil), CallbackData: data}}
}

func (b *Bot) mnHomeRow(loc string) []button {
	return b.mnBtn(loc, "bot.btn_home", "home")
}

// ─── first steps ──────────────────────────────────────────────────────────────

// firstSteps reads the person's first steps. It answers nil when there is
// nothing to show: the platform operator, a failed call, a complete list, a
// list without a step the bot knows, or an organization that started working
// and filled in its data. A failure never changes the menu.
func (b *Bot) firstSteps(ctx context.Context, id *Identity, jwt string) *GettingStarted {
	if b.arena == nil || id == nil || id.Current == nil || id.Superadmin || jwt == "" {
		return nil
	}
	gs, err := b.arena.GettingStarted(ctx, jwt, id.Current.OrgID)
	if err != nil {
		b.logger.Warn("eventbot: getting started read failed", slog.String("error", err.Error()))
		return nil
	}
	if gs.Complete {
		return nil
	}
	known := make([]GettingStartedStep, 0, len(gs.Steps))
	for _, s := range gs.Steps {
		if _, ok := stepButtonData[s.Key]; ok {
			known = append(known, s)
		}
	}
	if len(known) == 0 || (startedWorking(known) && !orgDataOpen(known)) {
		return nil
	}
	gs.Steps = known
	return &gs
}

// startedWorking says the organization added an event and connected payments
// (or the person has no payments step, like a manager). Such an organization
// sees no "First steps" block any more, an open sales link does not bring it
// back, and only missing organization data is still worth a short reminder
// (owner, 2026-12-27).
func startedWorking(steps []GettingStartedStep) bool {
	event, unpaid := false, false
	for _, s := range steps {
		switch s.Key {
		case "event":
			event = s.Done
		case "payments":
			unpaid = !s.Done
		}
	}
	return event && !unpaid
}

// orgDataOpen says the list has the organization data step and it is not done.
func orgDataOpen(steps []GettingStartedStep) bool {
	for _, s := range steps {
		if s.Key == "org_data" {
			return !s.Done
		}
	}
	return false
}

// firstStepsText is the block under the menu title: the list of steps, or one
// reminder line for an organization that started working.
func (b *Bot) firstStepsText(loc string, gs *GettingStarted) string {
	if gs == nil {
		return ""
	}
	if startedWorking(gs.Steps) {
		return "\n\n" + b.texts.T(loc, "bot.mn.org_data_reminder", nil)
	}
	done := 0
	var lines strings.Builder
	for _, s := range gs.Steps {
		mark := "▫️ "
		if s.Done {
			done++
			mark = "✅ "
		}
		lines.WriteString("\n" + mark + b.texts.T(loc, "bot.mn.step_"+s.Key, nil))
	}
	return "\n\n" + b.texts.T(loc, "bot.mn.steps_title", map[string]any{"Done": done, "Total": len(gs.Steps)}) + lines.String()
}

// firstStepRows is one button per undone step; under the reminder only the
// organization data button.
func (b *Bot) firstStepRows(loc string, gs *GettingStarted) [][]button {
	if gs == nil {
		return nil
	}
	if startedWorking(gs.Steps) {
		return [][]button{b.mnBtn(loc, "bot.mn.step_org_data_btn", stepButtonData["org_data"])}
	}
	var rows [][]button
	for _, s := range gs.Steps {
		if !s.Done {
			rows = append(rows, b.mnBtn(loc, "bot.mn.step_"+s.Key+"_btn", stepButtonData[s.Key]))
		}
	}
	return rows
}

// ─── the home menu ────────────────────────────────────────────────────────────

// homeKeyboard is the main menu with the first steps read from the server.
func (b *Bot) homeKeyboard(ctx context.Context, id *Identity, jwt string) *models.InlineKeyboardMarkup {
	return b.homeKeyboardFor(id, b.firstSteps(ctx, id, jwt))
}

// homeKeyboardFor is the main menu: one button per row, the open first steps
// above. The sections hold the rest.
func (b *Bot) homeKeyboardFor(id *Identity, gs *GettingStarted) *models.InlineKeyboardMarkup {
	loc := id.Locale()
	rows := b.firstStepRows(loc, gs)
	rows = append(rows, b.mnBtn(loc, "bot.wz.new_event_btn", "wz:new"), b.mnBtn(loc, "bot.btn_events", "el:new"))
	if canViewSales(id) {
		rows = append(rows, b.mnBtn(loc, "bot.mn.orders_btn", "mn:ord"))
		rows = append(rows, b.mnBtn(loc, "bot.mn.ads_btn", funnelSectionData))
	}
	if len(b.promoSectionRows(loc, id)) > 0 {
		rows = append(rows, b.mnBtn(loc, "bot.mn.promo_btn", "mn:pro"))
	}
	rows = append(rows, b.mnBtn(loc, "bot.mn.door_btn", "mn:door"))
	if row := b.shopMenuRow(loc, id); row != nil { // the shop (spec 61, stage M3)
		rows = append(rows, row)
	}
	rows = append(rows, b.mnBtn(loc, "bot.mn.settings_btn", "mn:set"))
	if row := b.webMenuRow(loc, id); row != nil { // the web event center (spec 37 §4.3)
		rows = append(rows, row)
	}
	rows = append(rows, b.mnBtn(loc, "bot.btn_help", "help"))
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// ─── the section screens ──────────────────────────────────────────────────────

// menuSectionCallback handles every "mn:<data>" press.
func (b *Bot) menuSectionCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	loc := id.Locale()
	noRights := func() {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ec.no_rights", nil), b.backKeyboard(loc, "home"))
	}
	var text string
	var rows [][]button
	helpScreen := "" // the sections that have a help (screen_help.go)
	switch data {
	case "ord":
		if !canViewSales(id) {
			noRights()
			return
		}
		text, rows = b.texts.T(loc, "bot.mn.orders_title", nil), b.ordersSectionRows(ctx, loc, id, jwt)
		helpScreen = hpOrders
	case "ads":
		if !canViewSales(id) {
			noRights()
			return
		}
		text, rows = b.texts.T(loc, "bot.mn.ads_title", nil), b.adsSectionItems(ctx, loc, id, jwt).rows()
		helpScreen = hpAds
	case "pro":
		rows = b.promoSectionRows(loc, id)
		if len(rows) == 0 {
			noRights()
			return
		}
		text = b.texts.T(loc, "bot.mn.promo_title", nil)
		helpScreen = hpPromoSec
	case "door":
		text, rows = b.texts.T(loc, "bot.mn.door_title", nil), b.doorSectionRows(loc, id)
		helpScreen = hpDoor
	case "set":
		text, rows = b.texts.T(loc, "bot.mn.settings_title", nil), b.settingsSectionRows(ctx, loc, id, jwt)
		if line, row := b.metaSettingsBlock(ctx, loc, id, jwt); line != "" {
			text += "\n\n" + line
			rows = append(rows, row)
		}
		helpScreen = hpSettings
	case "mail":
		if !canViewSales(id) {
			noRights()
			return
		}
		text, rows = b.webSectionText(loc, id, "bot.mn.mail_text")
	case "ven":
		text, rows = b.webSectionText(loc, id, "bot.mn.venues_text")
	case "gl":
		if !canViewSales(id) {
			noRights()
			return
		}
		text, rows = b.guestListSection(ctx, chatID, loc, id, jwt)
	case "pay":
		if !isOwner(id) && !id.Superadmin {
			noRights()
			return
		}
		text = b.paymentsSectionText(ctx, loc, id, jwt)
	default:
		return
	}
	if helpScreen != "" {
		rows = append(rows, b.helpRow(loc, helpScreen, ""))
	}
	rows = append(rows, b.mnHomeRow(loc))
	b.reply(ctx, chatID, &msgID, text, &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// webSectionText is a section whose work is done in the browser: its text and
// the "Open in browser" button. A platform superadmin has no link (webMenuRow),
// so he gets his own variant of the text (<key>_super), which does not send him
// to the browser, and no button.
func (b *Bot) webSectionText(loc string, id *Identity, textKey string) (string, [][]button) {
	if row := b.webMenuRow(loc, id); row != nil {
		return b.texts.T(loc, textKey, nil), [][]button{row}
	}
	return b.texts.T(loc, textKey+"_super", nil), nil
}

// ordersSectionRows: Orders, Refunds, and Payment disputes when the
// organization has any.
func (b *Bot) ordersSectionRows(ctx context.Context, loc string, id *Identity, jwt string) [][]button {
	return b.ordersSectionItems(ctx, loc, id, jwt).rows()
}

func (b *Bot) ordersSectionItems(ctx context.Context, loc string, id *Identity, jwt string) screenItems {
	var items screenItems
	items.add("so.orders", b.mnBtn(loc, "bot.ord.btn", "or:new"))
	items.add("so.refunds", b.queueMenuRow(loc, id))
	items.add("so.disputes", b.disputeSectionRow(ctx, loc, id, jwt))
	return items
}

// adsSectionItems: the funnel of the organization and of one event, and the ad
// account (ads_screens.go).
func (b *Bot) adsSectionItems(ctx context.Context, loc string, id *Identity, jwt string) screenItems {
	var items screenItems
	items.add("sa.org", b.mnBtn(loc, "bot.fn.org_btn", funnelData(nil)))
	items.add("sa.events", b.mnBtn(loc, "bot.fn.events_btn", funnelPrefix+":e:1"))
	items.add("sa.ads", b.adsHubRow(ctx, loc, id, jwt))
	return items
}

// disputeSectionRow is the disputes button: hidden while the organization has
// no dispute at all, otherwise always with the number that wait for the
// organizer (0 when only finished ones are left), plain only when the server
// does not answer (a failure never hides a function).
func (b *Bot) disputeSectionRow(ctx context.Context, loc string, id *Identity, jwt string) []button {
	row := b.disputeMenuRow(loc, id)
	if row == nil || b.arena == nil || jwt == "" {
		return row
	}
	list, err := b.arena.DisputeList(ctx, jwt, id.Current.OrgID, "", 1, 0)
	if err != nil {
		return row
	}
	if list.Total == 0 && list.OpenCount == 0 {
		return nil
	}
	row[0].Text = b.texts.T(loc, "bot.mn.disputes_count_btn", map[string]any{"Count": list.OpenCount})
	return row
}

// promoSectionRows are the rows of the Promotion section for this role; none
// means the section is not shown.
func (b *Bot) promoSectionRows(loc string, id *Identity) [][]button {
	return b.promoSectionItems(loc, id).rows()
}

func (b *Bot) promoSectionItems(loc string, id *Identity) screenItems {
	var items screenItems
	items.add("sp.promo", b.promoMenuRow(loc, id))
	if canInvite(id) {
		items.add("sp.invite", b.mnBtn(loc, "bot.inv.btn", "iv:new"))
	}
	items.add("sp.link", b.salesLinkMenuRow(loc, id))
	if canViewSales(id) && !id.Superadmin { // a superadmin gets no web link, and the screen has no other action
		items.add("sp.mail", b.mnBtn(loc, "bot.mn.mail_btn", "mn:mail"))
	}
	return items
}

func (b *Bot) doorSectionRows(loc string, id *Identity) [][]button {
	return b.doorSectionItems(loc, id).rows()
}

func (b *Bot) doorSectionItems(loc string, id *Identity) screenItems {
	var items screenItems
	if canScannerPasses(id) {
		items.add("sd.controllers", b.mnBtn(loc, "bot.scan.ctrl_btn", "sp:h"))
	}
	items.add("sd.scanner", b.scannerRow(loc))
	if canViewSales(id) {
		items.add("sd.guests", b.mnBtn(loc, "bot.mn.guests_btn", "mn:gl"))
	}
	return items
}

// settingsSectionRows: the owner's own tools, the team, and the person's own
// settings.
func (b *Bot) settingsSectionRows(ctx context.Context, loc string, id *Identity, jwt string) [][]button {
	return b.settingsSectionItems(ctx, loc, id, jwt).rows()
}

func (b *Bot) settingsSectionItems(ctx context.Context, loc string, id *Identity, jwt string) screenItems {
	var items screenItems
	items.add("ss.org", b.orgDataMenuRow(loc, id))
	if isOwner(id) || id.Superadmin {
		items.add("ss.pay", b.mnBtn(loc, "bot.mn.pay_btn", "mn:pay"))
	}
	if isOwner(id) {
		// An owner who is still alone goes straight into the invite dialog: a
		// Team screen would list only themselves.
		if b.ownerIsAlone(ctx, id, jwt) {
			items.add("ss.team_add", b.mnBtn(loc, "bot.btn_team_add", "team:invite"))
		} else {
			items.add("ss.team", b.mnBtn(loc, "bot.btn_team", "team"))
		}
	} else if isTeamReader(id) { // the manager reads the team, never changes it (V-11)
		items.add("ss.team", b.mnBtn(loc, "bot.btn_team", "team"))
	}
	items.add("ss.promoter", b.promoterMenuRow(loc, id))
	if !id.Superadmin { // a superadmin gets no web link, and the screen has no other action
		items.add("ss.venues", b.mnBtn(loc, "bot.mn.venues_btn", "mn:ven"))
	}
	items.add("ss.notif", b.mnBtn(loc, "bot.ec.notif_btn", "ec:nt"))
	items.add("ss.lang", b.mnBtn(loc, "bot.btn_lang", "lang"))
	if len(id.Memberships) > 1 {
		items.add("ss.switch", b.mnBtn(loc, "bot.btn_org", "org"))
	}
	return items
}

// paymentsSectionText says whether the organization can take money.
func (b *Bot) paymentsSectionText(ctx context.Context, loc string, id *Identity, jwt string) string {
	key := "bot.mn.pay_unknown"
	if b.arena != nil && jwt != "" {
		if connected, known := b.arena.PaymentsConnected(ctx, jwt, id.Current.OrgID); known {
			key = "bot.mn.pay_off"
			if connected {
				key = "bot.mn.pay_ok"
			}
		}
	}
	return b.texts.T(loc, key, nil)
}

// guestListSection explains where a session's guest list is and carries the
// toggle of the automatic one (guest_list.go). The toggle's presses end with
// ":mn" so the screen redraws itself.
func (b *Bot) guestListSection(ctx context.Context, chatID int64, loc string, id *Identity, jwt string) (string, [][]button) {
	text := b.texts.T(loc, "bot.mn.guests_text", nil)
	var rows [][]button
	if glText, glRow := b.guestListRow(ctx, chatID, jwt, id); glRow != nil {
		text += "\n\n" + glText
		for i := range glRow {
			glRow[i].CallbackData += ":" + menuSectionPrefix
		}
		rows = append(rows, glRow)
	}
	rows = append(rows, b.mnBtn(loc, "bot.btn_events", "el:new"))
	return text, rows
}
