package eventbot

// funnel_screens.go — "Ads and sales": the sales funnel of an event and of the
// organization, read only. The presses keep no state:
//
//	fn:e:<page>                             pick an event
//	fn:<view>:<days>:<session>:<page>:<tgt> one funnel screen
//
// view is m (main), s (sources), r (sources after reading campaign names
// again), l (sales links), g (sites with the plugin), d (sent to Meta and GA4),
// p (session picker), c (clicks to box offices). days is 1, 7, 30 or 90.
// session is 0 for all sessions, else the last 8 characters of the session id
// (stable when sessions are added; two ids never fit 64 bytes). tgt is an
// event id, or "o" for the organization. The longest press is 57 bytes.

import (
	"context"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const (
	funnelPrefix = "fn"
	funnelOrg    = "o" // the target of the organization's funnel

	fnSourcesPerPage  = 5
	fnLinksPerPage    = 8
	fnPickPerPage     = 8
	fnClickLinesPage  = 30
	fnNameRunes       = 60
	fnDefaultDays     = 30
	funnelSectionData = menuSectionPrefix + ":ads"
)

// fnState is where a funnel screen stands.
type fnState struct {
	View    string
	Days    int
	Session string
	Page    int
	Event   *uuid.UUID // nil: the organization
}

func (s fnState) data(view string, days int, session string, page int) string {
	target := funnelOrg
	if s.Event != nil {
		target = s.Event.String()
	}
	return strings.Join([]string{funnelPrefix, view, strconv.Itoa(days), session, strconv.Itoa(page), target}, ":")
}

func (s fnState) to(view string, page int) string { return s.data(view, s.Days, s.Session, page) }

// funnelData is the press that opens a funnel: all sessions, the last 30 days.
func funnelData(eventID *uuid.UUID) string {
	return fnState{Event: eventID}.data("m", fnDefaultDays, "0", 1)
}

func sessionKey(id uuid.UUID) string {
	s := id.String()
	return s[len(s)-8:]
}

func parseFnState(data string) (fnState, bool) {
	p := strings.Split(data, ":")
	if len(p) != 5 {
		return fnState{}, false
	}
	days, err := strconv.Atoi(p[1])
	if err != nil || (days != 1 && days != 7 && days != 30 && days != 90) || p[2] == "" {
		return fnState{}, false
	}
	s := fnState{View: p[0], Days: days, Session: p[2], Page: ParsePage(p[3])}
	if p[4] != funnelOrg {
		id, err := uuid.Parse(p[4])
		if err != nil {
			return fnState{}, false
		}
		s.Event = &id
	} else if s.Session != "0" {
		return fnState{}, false
	}
	switch s.View {
	case "m", "s", "r", "l", "g", "d":
	case "p", "c": // only an event has sessions and clicks
		if s.Event == nil {
			return fnState{}, false
		}
	default:
		return fnState{}, false
	}
	return s, true
}

// funnelCallback handles every "fn:<data>" press.
func (b *Bot) funnelCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	b.funnelPress(ctx, chatID, msgID, id, jwt, data)
}

// funnelPress draws the screen of a press; the role is checked on each one.
func (b *Bot) funnelPress(ctx context.Context, chatID int64, msgID int, id *Identity, jwt, data string) {
	loc := id.Locale()
	if !canViewSales(id) {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ec.no_rights", nil), b.backKeyboard(loc, "home"))
		return
	}
	if page, ok := strings.CutPrefix(data, "e:"); ok {
		b.funnelEventPicker(ctx, chatID, msgID, id, jwt, ParsePage(page))
		return
	}
	st, ok := parseFnState(data)
	if !ok {
		return
	}
	back := funnelSectionData
	if st.Event != nil {
		back = "ec:g:" + st.Event.String() + ":" + cardGroupSales
	}
	f, window, session, err := b.funnelRead(ctx, jwt, id.Current.OrgID, st)
	if err != nil {
		b.ecError(ctx, chatID, &msgID, id, err, back)
		return
	}
	if session == nil {
		st.Session = "0" // the session of an old button is gone: all sessions
	}
	title := b.texts.T(loc, "bot.fn.title_org", map[string]any{"Org": Esc(truncate(id.Current.OrgName, fnNameRunes))})
	if st.Event != nil {
		event, err := b.cardEvent(ctx, jwt, id.Current.OrgID, *st.Event)
		if err != nil {
			b.ecError(ctx, chatID, &msgID, id, err, "el:b")
			return
		}
		title = b.texts.T(loc, "bot.fn.title_event", map[string]any{"Name": Esc(truncate(event.Name, fnNameRunes))})
	}
	head := title + "\n" + b.texts.T(loc, "bot.fn.window", map[string]any{"From": shownDate(f.From), "To": shownDate(f.To)})
	if session != nil {
		head += "\n" + b.texts.T(loc, "bot.fn.session", map[string]any{"When": Esc(fnSessionWhen(*session))})
	}

	var text string
	var rows [][]button
	switch st.View {
	case "m":
		text, rows = b.funnelMain(ctx, loc, jwt, id.Current.OrgID, st, f, window, session)
	case "s", "r":
		text, rows = b.funnelSources(loc, st, f)
	case "l":
		text, rows = b.funnelLinks(loc, st, f)
	case "g":
		text, rows = b.funnelGateway(loc, f)
	case "d":
		text = b.funnelDeliveries(loc, f)
	case "p":
		text, rows = b.funnelSessionPicker(loc, st, f)
	case "c":
		clicks, err := b.arena.OutboundClicks(ctx, jwt, id.Current.OrgID, *st.Event, window)
		if err != nil {
			b.ecError(ctx, chatID, &msgID, id, err, st.to("m", 1))
			return
		}
		text, rows = b.funnelClicks(loc, st, clicks)
	}
	if st.View != "m" {
		back = st.to("m", 1)
	}
	switch st.View {
	case "m", "s", "r":
		path := "/o/" + id.Current.OrgID.String()
		if st.Event != nil {
			path += "/events/" + st.Event.String()
		}
		rows = append(rows, b.chartsRows(chatID, loc, id, path+"/funnel")...)
	}
	rows = append(rows, []button{
		{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: back},
		{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
	})
	b.reply(ctx, chatID, &msgID, clipMessage(head+"\n\n"+text, maxMessageRunes), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// funnelRead reads the funnel of the state. An event's days are the venue's, so
// the zone (and the sessions) come from a first read of the default window.
// window is the query of the same days, for the clicks.
func (b *Bot) funnelRead(ctx context.Context, jwt string, orgID uuid.UUID, st fnState) (openapi.SalesFunnelResponse, url.Values, *openapi.SalesFunnelSession, error) {
	refresh := st.View == "r"
	window := url.Values{}
	var base openapi.SalesFunnelResponse
	tz := "UTC"
	var session *openapi.SalesFunnelSession
	if st.Event != nil && (st.Days != fnDefaultDays || st.Session != "0") {
		var err error
		if base, err = b.arena.SalesFunnel(ctx, jwt, orgID, st.Event, nil); err != nil {
			return base, nil, nil, err
		}
		if base.Timezone != nil {
			tz = *base.Timezone
		}
		for i := range base.Sessions {
			if sessionKey(base.Sessions[i].Id) == st.Session {
				session = &base.Sessions[i]
			}
		}
	}
	if st.Days != fnDefaultDays {
		from, to := funnelWindow(st.Days, time.Now(), tz)
		window.Set("from", from)
		window.Set("to", to)
	}
	q := url.Values{}
	for k, v := range window {
		q[k] = v
	}
	if session != nil {
		q.Set("session_id", session.Id.String())
	}
	if refresh {
		q.Set("refresh_names", "1")
	}
	f, err := b.arena.SalesFunnel(ctx, jwt, orgID, st.Event, q)
	return f, window, session, err
}

func fnSessionWhen(s openapi.SalesFunnelSession) string {
	start, err := time.Parse(time.RFC3339, s.StartAt)
	if err != nil {
		return s.StartAt
	}
	tz := ""
	if s.Timezone != nil {
		tz = *s.Timezone
	}
	return FormatWhen(start, tz)
}

// chartsRows is the "Charts" button: the web screen of path as a Telegram Mini
// App, signed in through /tg. A web_app button works only in a private chat and
// with an https address; a platform superadmin gets no web link. Who may see the
// screen is checked by the caller.
func (b *Bot) chartsRows(chatID int64, loc string, id *Identity, path string) [][]button {
	base := strings.TrimRight(b.eventCenterURL, "/")
	if chatID <= 0 || id.Superadmin || !strings.HasPrefix(base, "https://") {
		return nil
	}
	return [][]button{{{Text: b.texts.T(loc, "bot.fn.charts_btn", nil), WebApp: &models.WebAppInfo{URL: base + "/tg?next=" + url.QueryEscape(path)}}}}
}

func (b *Bot) fnMoney(loc string, list []openapi.SalesFunnelMoney) string {
	if len(list) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(list))
	for _, m := range list {
		parts = append(parts, Esc(FormatCurrencyMoney(m.AmountMinor, m.Currency, loc)))
	}
	return strings.Join(parts, " + ")
}

// fnName is the text of a step or a conversion kind; an unknown one is shown as
// it came.
func (b *Bot) fnName(loc, keyPrefix, name string) string {
	key := keyPrefix + name
	if text := b.texts.T(loc, key, nil); text != key {
		return text
	}
	return Esc(truncate(name, fnNameRunes))
}

func (b *Bot) fnStepLines(loc string, rows []fnRow) string {
	var sb strings.Builder
	for _, r := range rows {
		if r.Share != nil {
			data := map[string]any{"Share": percentText(*r.Share), "Lost": int((1-*r.Share)*100 + 0.5)}
			sb.WriteString("\n" + b.texts.T(loc, "bot.fn.transition", data))
		}
		count := "—"
		if r.Count != nil {
			count = strconv.FormatInt(*r.Count, 10)
		}
		sb.WriteString("\n" + b.fnName(loc, "bot.fn.step_", r.Step) + ": <b>" + count + "</b>")
		if r.Suspect > 0 {
			sb.WriteString(" (" + b.texts.T(loc, "bot.fn.suspect", map[string]any{"Count": r.Suspect}) + ")")
		}
	}
	return sb.String()
}

func (b *Bot) funnelMain(ctx context.Context, loc, jwt string, orgID uuid.UUID, st fnState, f openapi.SalesFunnelResponse, window url.Values, session *openapi.SalesFunnelSession) (string, [][]button) {
	var rows [][]button
	var periods []button
	for _, d := range []int{1, 7, 30, 90} {
		label := b.texts.T(loc, "bot.fn.today", nil)
		if d > 1 {
			label = b.texts.T(loc, "bot.fn.last_days", map[string]any{"Days": d})
		}
		if d == st.Days {
			label = "✓ " + label
		}
		periods = append(periods, button{Text: label, CallbackData: st.data("m", d, st.Session, 1)})
	}
	rows = append(rows, periods[:2], periods[2:])
	if st.Event != nil && len(f.Sessions) > 0 {
		label := b.texts.T(loc, "bot.fn.all_sessions", nil)
		if session != nil {
			label = fnSessionWhen(*session)
		}
		rows = append(rows, b.fnBtn(b.texts.T(loc, "bot.fn.session_btn", map[string]any{"When": label}), st.to("p", 1)))
	}

	var sb strings.Builder
	empty := isEmptyFunnel(f)
	if empty {
		sb.WriteString(b.texts.T(loc, "bot.fn.empty", nil))
	} else {
		visible, hidden := visibleFunnel(f.Steps)
		sb.WriteString("<b>" + b.texts.T(loc, "bot.fn.steps_title", nil) + "</b>")
		if f.SessionId != nil {
			sb.WriteString("\n" + b.texts.T(loc, "bot.fn.one_session_note", nil))
		}
		if hidden {
			sb.WriteString("\n" + b.texts.T(loc, "bot.fn.no_browser", nil))
		}
		sb.WriteString(b.fnStepLines(loc, visible))
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.fn.revenue", map[string]any{"Money": b.fnMoney(loc, f.Revenue)}))
		if len(f.Sources) > 0 {
			ts := f.TrafficSummary
			sb.WriteString("\n" + b.texts.T(loc, "bot.fn.traffic", map[string]any{"Ad": ts.AdViews, "Meta": ts.MetaUnlabeledViews, "Other": ts.OtherViews}))
			rows = append(rows, b.mnBtn(loc, "bot.fn.sources_btn", st.to("s", 1)))
		}
		if len(f.SalesLinks) > 0 {
			rows = append(rows, b.mnBtn(loc, "bot.fn.links_btn", st.to("l", 1)))
		}
		if f.Gateway != nil {
			rows = append(rows, b.mnBtn(loc, "bot.fn.gateway_btn", st.to("g", 1)))
		}
		if len(f.Deliveries) > 0 {
			rows = append(rows, b.mnBtn(loc, "bot.fn.delivery_btn", st.to("d", 1)))
		}
	}
	if st.Event != nil {
		// The button shows when there are clicks, and when we cannot tell.
		clicks, err := b.arena.OutboundClicks(ctx, jwt, orgID, *st.Event, window)
		if err != nil {
			b.logger.Warn("eventbot: outbound clicks failed", slog.String("event_id", st.Event.String()), slog.String("error", err.Error()))
		}
		if err != nil || clicks.Total > 0 {
			rows = append(rows, b.mnBtn(loc, "bot.fn.outbound_btn", st.to("c", 1)))
		}
	}
	sb.WriteString("\n\n<i>" + b.texts.T(loc, "bot.fn.note", nil) + "</i>")
	return sb.String(), rows
}

func (b *Bot) fnBtn(text, data string) []button {
	return []button{{Text: text, CallbackData: data}}
}

// fnPage clamps the page and answers the bounds of its rows and the pager row.
func (b *Bot) fnPage(loc, prefix string, n, per, page int) (lo, hi int, rows [][]button) {
	pages := max(1, (n+per-1)/per)
	page = min(max(page, 1), pages)
	lo, hi = (page-1)*per, min(page*per, n)
	// The pager adds ":<page>" to its prefix; in "fn:" presses the page sits
	// in the middle, so the row is made here.
	at := func(p int) string { return strings.Replace(prefix, "{page}", strconv.Itoa(p), 1) }
	if pages > 1 {
		var row []button
		if page > 1 {
			row = append(row, button{Text: "‹", CallbackData: at(page - 1)})
		}
		row = append(row, button{Text: strconv.Itoa(page) + "/" + strconv.Itoa(pages), CallbackData: calNoop})
		if page < pages {
			row = append(row, button{Text: "›", CallbackData: at(page + 1)})
		}
		rows = append(rows, row)
	}
	return lo, hi, rows
}

// pagePattern is the press of a view with "{page}" in place of the page.
func (s fnState) pagePattern(view string) string {
	return strings.Replace(s.to(view, 0), ":0:"+s.target(), ":{page}:"+s.target(), 1)
}

func (s fnState) target() string {
	if s.Event != nil {
		return s.Event.String()
	}
	return funnelOrg
}

func (b *Bot) funnelSources(loc string, st fnState, f openapi.SalesFunnelResponse) (string, [][]button) {
	list := sortedSources(f.Sources)
	columns := sourceColumns(list)
	lo, hi, rows := b.fnPage(loc, st.pagePattern("s"), len(list), fnSourcesPerPage, st.Page)
	var sb strings.Builder
	sb.WriteString("<b>" + b.texts.T(loc, "bot.fn.sources_btn", nil) + "</b>")
	unlabeled := false
	for _, s := range list[lo:hi] {
		name := Esc(truncate(sourceDisplayName(s.UtmSource), fnNameRunes))
		if directSource(s) {
			name = b.texts.T(loc, "bot.fn.direct", nil)
		}
		kind := "bot.fn.kind_other"
		switch s.TrafficKind {
		case "ad":
			kind = "bot.fn.kind_ad"
		case "meta_unlabeled":
			kind, unlabeled = "bot.fn.kind_meta", true
		}
		sb.WriteString("\n\n<b>" + name + "</b> · " + b.texts.T(loc, kind, nil))
		campaign := s.UtmCampaign
		if s.UtmCampaignName != nil && *s.UtmCampaignName != "" {
			campaign = *s.UtmCampaignName
		}
		if campaign != "" {
			sb.WriteString("\n" + b.texts.T(loc, "bot.fn.campaign", map[string]any{"Name": Esc(truncate(campaign, fnNameRunes))}))
		}
		for _, step := range columns {
			sb.WriteString("\n" + b.fnName(loc, "bot.fn.step_", step) + ": " + strconv.FormatInt(stepCount(s.Steps, step), 10))
		}
		sb.WriteString("\n" + b.texts.T(loc, "bot.fn.revenue", map[string]any{"Money": b.fnMoney(loc, s.Revenue)}))
	}
	if unlabeled {
		sb.WriteString("\n\n<i>" + b.texts.T(loc, "bot.fn.meta_hint", nil) + "</i>")
	}
	if unnamedCampaign(f.Sources) {
		rows = append(rows, b.mnBtn(loc, "bot.fn.refresh_btn", st.to("r", st.Page)))
	}
	return sb.String(), rows
}

func (b *Bot) funnelLinks(loc string, st fnState, f openapi.SalesFunnelResponse) (string, [][]button) {
	lo, hi, rows := b.fnPage(loc, st.pagePattern("l"), len(f.SalesLinks), fnLinksPerPage, st.Page)
	var sb strings.Builder
	sb.WriteString("<b>" + b.texts.T(loc, "bot.fn.links_btn", nil) + "</b>")
	for _, l := range f.SalesLinks[lo:hi] {
		name := l.SalesLinkId.String()
		if l.Code != nil {
			name = *l.Code
		}
		if l.Label != nil {
			name = *l.Label
		}
		sb.WriteString("\n\n<b>" + Esc(truncate(name, fnNameRunes)) + "</b>")
		sb.WriteString("\n" + b.fnName(loc, "bot.fn.step_", "checkout_start") + ": " + strconv.FormatInt(l.CheckoutStart, 10))
		sb.WriteString("\n" + b.fnName(loc, "bot.fn.step_", "paid") + ": " + strconv.FormatInt(l.Paid, 10))
		sb.WriteString("\n" + b.texts.T(loc, "bot.fn.revenue", map[string]any{"Money": b.fnMoney(loc, l.Revenue)}))
	}
	return sb.String(), rows
}

func (b *Bot) funnelGateway(loc string, f openapi.SalesFunnelResponse) (string, [][]button) {
	text := "<b>" + b.texts.T(loc, "bot.fn.gateway_btn", nil) + "</b>\n" + b.texts.T(loc, "bot.fn.gateway_note", nil)
	if f.Gateway == nil {
		return text, nil
	}
	text += "\n" + b.fnStepLines(loc, funnelRows(f.Gateway.Steps))
	text += "\n\n" + b.texts.T(loc, "bot.fn.revenue", map[string]any{"Money": b.fnMoney(loc, f.Gateway.Revenue)})
	return text, nil
}

// funnelDeliveries lists each conversion kind with Meta and GA4, the known
// kinds in funnel order.
func (b *Bot) funnelDeliveries(loc string, f openapi.SalesFunnelResponse) string {
	var sb strings.Builder
	sb.WriteString("<b>" + b.texts.T(loc, "bot.fn.delivery_btn", nil) + "</b>\n" + b.texts.T(loc, "bot.fn.delivery_note", nil))
	if len(f.Deliveries) == 0 {
		return sb.String()
	}
	kinds := append([]string{}, funnelKinds...)
	seen := map[string]bool{}
	for _, k := range kinds {
		seen[k] = true
	}
	for _, d := range f.Deliveries {
		if !seen[d.Kind] {
			seen[d.Kind] = true
			kinds = append(kinds, d.Kind)
		}
	}
	for _, kind := range kinds {
		var meta, ga4 *openapi.SalesFunnelDelivery
		for i := range f.Deliveries {
			switch d := &f.Deliveries[i]; {
			case d.Kind != kind:
			case d.Provider == "meta":
				meta = d
			default:
				ga4 = d
			}
		}
		if meta == nil && ga4 == nil {
			continue
		}
		sb.WriteString("\n\n<b>" + b.fnName(loc, "bot.fn.conv_", kind) + "</b>")
		sb.WriteString("\n" + b.fnDeliveryLine(loc, "Meta", meta))
		sb.WriteString("\n" + b.fnDeliveryLine(loc, "GA4", ga4))
	}
	return sb.String()
}

func (b *Bot) fnDeliveryLine(loc, provider string, d *openapi.SalesFunnelDelivery) string {
	if d == nil {
		return provider + ": —"
	}
	failed := strconv.FormatInt(d.Failed, 10)
	if d.Failed > 0 {
		failed = "⚠ " + failed
	}
	line := b.texts.T(loc, "bot.fn.delivery_line", map[string]any{"Provider": provider, "Sent": d.Sent, "Failed": failed, "Pending": d.Pending})
	if d.Skipped > 0 {
		line += ", " + b.texts.T(loc, "bot.fn.skipped", map[string]any{"Count": d.Skipped})
	}
	return line
}

func (b *Bot) funnelSessionPicker(loc string, st fnState, f openapi.SalesFunnelResponse) (string, [][]button) {
	lo, hi, pager := b.fnPage(loc, st.pagePattern("p"), len(f.Sessions), fnPickPerPage, st.Page)
	rows := [][]button{b.mnBtn(loc, "bot.fn.all_sessions", st.data("m", st.Days, "0", 1))}
	for _, s := range f.Sessions[lo:hi] {
		rows = append(rows, b.fnBtn(fnSessionWhen(s), st.data("m", st.Days, sessionKey(s.Id), 1)))
	}
	return b.texts.T(loc, "bot.fn.pick_session", nil), append(rows, pager...)
}

// funnelClicks lists the clicks by day, box office and source; the lines of the
// three lists are paged together.
func (b *Bot) funnelClicks(loc string, st fnState, c openapi.OutboundClicksResponse) (string, [][]button) {
	head := "<b>" + b.texts.T(loc, "bot.fn.outbound_btn", nil) + "</b>"
	if c.Total <= 0 {
		return head + "\n" + b.texts.T(loc, "bot.fn.out_empty", nil), nil
	}
	head += "\n" + b.texts.T(loc, "bot.fn.out_total", map[string]any{"N": c.Total})
	if c.ShareOfVisitors != nil {
		head += "\n" + b.texts.T(loc, "bot.fn.out_share", map[string]any{"Share": clickShareText(float64(*c.ShareOfVisitors), loc)})
	}
	var lines []string
	section := func(key string) { lines = append(lines, "\n<b>"+b.texts.T(loc, key, nil)+"</b>") }
	row := func(label string, n int64) { lines = append(lines, label+": "+strconv.FormatInt(n, 10)) }
	section("bot.fn.out_by_day")
	for _, d := range c.ByDay {
		row(Esc(shownDate(d.Day)), d.Clicks)
	}
	section("bot.fn.out_by_seller")
	for _, s := range c.BySeller {
		label := Esc(truncate(s.Seller, 40))
		if label == "" {
			label = "—"
		}
		row(label, s.Clicks)
	}
	section("bot.fn.out_by_source")
	for _, s := range c.BySource {
		label := Esc(truncate(s.UtmSource, 40))
		if label == "" {
			label = b.texts.T(loc, "bot.fn.out_direct", nil)
		}
		row(label, s.Clicks)
	}
	lo, hi, rows := b.fnPage(loc, st.pagePattern("c"), len(lines), fnClickLinesPage, st.Page)
	return head + "\n" + strings.Join(lines[lo:hi], "\n"), rows
}

// funnelEventPicker is "By event": the events, each opens its funnel.
func (b *Bot) funnelEventPicker(ctx context.Context, chatID int64, msgID int, id *Identity, jwt string, page int) {
	loc := id.Locale()
	events, err := b.arena.ListEvents(ctx, jwt, id.Current.OrgID)
	if err != nil {
		b.ecError(ctx, chatID, &msgID, id, err, funnelSectionData)
		return
	}
	lo, hi, pager := b.fnPage(loc, funnelPrefix+":e:{page}", len(events), fnPickPerPage, page)
	var rows [][]button
	for _, e := range events[lo:hi] {
		rows = append(rows, b.fnBtn(truncate(e.Name, 48), funnelData(&e.Id)))
	}
	rows = append(rows, pager...)
	rows = append(rows, []button{
		{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: funnelSectionData},
		{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
	})
	key := "bot.fn.events_title"
	if len(events) == 0 {
		key = "bot.fn.events_empty"
	}
	b.reply(ctx, chatID, &msgID, b.texts.T(loc, key, nil), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}
