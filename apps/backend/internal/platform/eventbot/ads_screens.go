package eventbot

// ads_screens.go — "Ad account": the organization's Meta ads, read only, for the
// owner and the platform operator. The role is checked on every press. The
// presses keep no state:
//
//	ma:h                                             the two screens
//	ma:w:<page>                                      weekly summary
//	ma:c:<days>:<filter>:<page>                      campaigns
//	ma:k:<days>:<filter>:<page>:<campaign>           one campaign
//	ma:s:<days>:<filter>:<page>:<campaign>:<page>    its ad sets
//	ma:a:<days>:<filter>:<page>:<campaign>:<adset>:<page>  the ads of an ad set
//
// filter is r (running), n (not running) or a (all). A campaign and an ad set
// are the last 12 characters of their Meta id. The longest press is under 64
// bytes.

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

const (
	adsPrefix          = "ma"
	adsHubData         = adsPrefix + ":h"
	adsMetaTimeout     = 45 * time.Second
	adsFindingsPerPage = 8
	adsCampsPerPage    = 8
	adsSetsPerPage     = 8
	adsAdsPerPage      = 10
)

// canViewAds: what an ad spends is for the owner and the platform operator
// (the server asks org.update). A manager never sees it.
func canViewAds(id *Identity) bool {
	return id != nil && id.Current != nil && (isOwner(id) || id.Superadmin)
}

// adsHubRow is the button of the section: only for a role that may open the
// screens and an organization with a Meta connection. When the connection cannot
// be read the button stays: its screens say what is wrong.
func (b *Bot) adsHubRow(ctx context.Context, loc string, id *Identity, jwt string) []button {
	if !canViewAds(id) || b.arena == nil || jwt == "" {
		return nil
	}
	m, err := b.arena.MetaIntegration(ctx, jwt, id.Current.OrgID)
	if err != nil {
		b.logger.Warn("eventbot: meta integration read failed", slog.String("org_id", id.Current.OrgID.String()), slog.String("error", err.Error()))
	} else if !m.Enabled || m.Connection == nil {
		return nil
	}
	return b.mnBtn(loc, "bot.mads.btn", adsHubData)
}

type adsState struct {
	View     string
	Days     int
	Filter   string
	ListPage int
	Campaign string
	Adset    string
	Page     int
}

func (s adsState) list(days int, filter string, page int) string {
	return strings.Join([]string{adsPrefix, "c", strconv.Itoa(days), filter, strconv.Itoa(page)}, ":")
}

func (s adsState) card(view, campaign string) string {
	return strings.Join([]string{adsPrefix, view, strconv.Itoa(s.Days), s.Filter, strconv.Itoa(s.ListPage), campaign}, ":")
}

func parseAdsState(data string) (adsState, bool) {
	p := strings.Split(data, ":")
	s := adsState{View: p[0], Page: 1, ListPage: 1}
	want := map[string]int{"h": 1, "w": 2, "c": 4, "k": 5, "s": 6, "a": 7}[s.View]
	if want == 0 || len(p) != want {
		return adsState{}, false
	}
	switch s.View {
	case "h":
		return s, true
	case "w":
		s.Page = ParsePage(p[1])
		return s, true
	}
	days, err := strconv.Atoi(p[1])
	if err != nil || (days != 7 && days != 14 && days != 30 && days != 90) {
		return adsState{}, false
	}
	s.Days, s.Filter, s.ListPage = days, p[2], ParsePage(p[3])
	if s.Filter != adsRunning && s.Filter != adsNotRunning && s.Filter != adsAll {
		return adsState{}, false
	}
	if want > 4 {
		s.Campaign = p[4]
	}
	switch s.View {
	case "s":
		s.Page = ParsePage(p[5])
	case "a":
		s.Adset, s.Page = p[5], ParsePage(p[6])
	}
	return s, true
}

// adsCallback handles every "ma:<data>" press.
func (b *Bot) adsCallback(ctx context.Context, chatID int64, msgID int, from *models.User, data string) {
	id, jwt, ok := b.ecIdentity(ctx, chatID, &msgID, from)
	if !ok {
		return
	}
	b.adsPress(ctx, chatID, msgID, id, jwt, data)
}

// adsPress draws the screen of a press. The role is checked first, before the
// memory of Meta's answers is touched.
func (b *Bot) adsPress(ctx context.Context, chatID int64, msgID int, id *Identity, jwt, data string) {
	loc := id.Locale()
	if !canViewAds(id) {
		b.reply(ctx, chatID, &msgID, b.texts.T(loc, "bot.ec.no_rights", nil), b.backKeyboard(loc, "home"))
		return
	}
	st, ok := parseAdsState(data)
	if !ok {
		return
	}
	var text string
	var rows [][]button
	back := adsHubData
	switch st.View {
	case "h":
		text = b.texts.T(loc, "bot.mads.title", nil)
		rows = [][]button{
			b.mnBtn(loc, "bot.mads.week_btn", adsPrefix+":w:1"),
			b.mnBtn(loc, "bot.mads.camps_btn", st.list(30, adsRunning, 1)),
		}
		back = funnelSectionData
	case "w":
		s, ok := adsRead(ctx, b, chatID, msgID, id, adsCacheKey{org: id.Current.OrgID}, func(ctx context.Context) (openapi.MetaAdsSummary, error) {
			return b.arena.MetaAdsSummary(ctx, jwt, id.Current.OrgID)
		})
		if !ok {
			return
		}
		text, rows = b.adsWeek(loc, st, s)
	default:
		rep, ok := adsRead(ctx, b, chatID, msgID, id, adsCacheKey{org: id.Current.OrgID, days: st.Days}, func(ctx context.Context) (openapi.MetaAdsReport, error) {
			return b.arena.MetaAds(ctx, jwt, id.Current.OrgID, st.Days)
		})
		if !ok {
			return
		}
		if st.View == "c" {
			text, rows = b.adsCampaigns(loc, st, rep)
		} else {
			text, rows, back = b.adsInside(loc, st, rep)
		}
	}
	if st.View == "w" || st.View == "c" {
		rows = append(rows, b.chartsRows(chatID, loc, id, "/o/"+id.Current.OrgID.String()+"/ads/overview")...)
	}
	rows = append(rows, b.adsNav(loc, back))
	b.reply(ctx, chatID, &msgID, clipMessage(text, maxMessageRunes), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (b *Bot) adsNav(loc, back string) []button {
	return []button{
		{Text: "« " + b.texts.T(loc, "bot.btn_back", nil), CallbackData: back},
		{Text: b.texts.T(loc, "bot.btn_home", nil), CallbackData: "home"},
	}
}

// adsRead answers from the memory or asks the API, saying "Loading" first: Meta
// is slow. A failure is answered here and ok is false.
func adsRead[T any](ctx context.Context, b *Bot, chatID int64, msgID int, id *Identity, key adsCacheKey, call func(context.Context) (T, error)) (T, bool) {
	if v, ok := b.ads.get(key, time.Now()); ok {
		if out, ok := v.(T); ok {
			return out, true
		}
	}
	b.reply(ctx, chatID, &msgID, b.texts.T(id.Locale(), "bot.mads.loading", nil), nil)
	out, err := call(withCallTimeout(ctx, adsMetaTimeout))
	if err != nil {
		b.adsError(ctx, chatID, msgID, id, err)
		return out, false
	}
	b.ads.put(key, out, time.Now())
	return out, true
}

func (b *Bot) adsError(ctx context.Context, chatID int64, msgID int, id *Identity, err error) {
	loc := id.Locale()
	var rows [][]button
	key := ""
	var ne net.Error
	switch code := APIErrorCode(err); {
	case IsAPIError(err, http.StatusForbidden):
		key = "bot.ec.no_rights"
	case code == "meta.disabled" || code == "meta.not_connected" || code == "meta.not_active" ||
		code == "meta.ads_read_missing" || code == "meta.no_ad_account":
		key = "bot.mads.unavailable"
		// A platform superadmin works in the admin console and gets no web link.
		if base := strings.TrimRight(b.eventCenterURL, "/"); base != "" && !id.Superadmin {
			rows = append(rows, []button{{Text: b.texts.T(loc, "bot.mn.meta_btn", nil), URL: base + "/o/" + id.Current.OrgID.String() + "/ads/meta"}})
		}
	case code == "meta.graph_error" || (errors.As(err, &ne) && ne.Timeout()):
		key = "bot.mads.graph_error"
	default:
		b.ecError(ctx, chatID, &msgID, id, err, adsHubData)
		return
	}
	rows = append(rows, b.adsNav(loc, adsHubData))
	b.reply(ctx, chatID, &msgID, b.texts.T(loc, key, nil), &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// ─── the weekly summary ───────────────────────────────────────────────────────

func adsName(s string) string { return Esc(truncate(s, fnNameRunes)) }

func (b *Bot) adsMoney(loc string, minor int64, currency string) string {
	return Esc(FormatCurrencyMoney(minor, currency, loc))
}

// adsOursLine is "orders 3, revenue 45 EUR" for each currency.
func (b *Bot) adsOursLine(loc string, list []openapi.MetaAdsCurrencyTotal) string {
	if len(list) == 0 {
		return b.texts.T(loc, "bot.mads.orders_none", nil)
	}
	parts := make([]string, 0, len(list))
	for _, o := range list {
		parts = append(parts, b.texts.T(loc, "bot.mads.orders_item", map[string]any{"Count": o.Orders, "Amount": b.adsMoney(loc, o.RevenueMinor, o.Currency)}))
	}
	return strings.Join(parts, " | ")
}

var adsSeverityMarks = map[string]string{"alert": "🔴", "warn": "🟡", "info": "ℹ️"}

func (b *Bot) adsFindingLine(loc string, f openapi.MetaAdsFinding, currency string) string {
	severity := f.Severity
	if adsSeverityMarks[severity] == "" {
		severity = "info"
	}
	head := adsSeverityMarks[severity] + " <b>" + b.texts.T(loc, "bot.mads.sev_"+severity, nil) + "</b>: "
	if !slices.Contains(adsFindings, f.Code) {
		return head + b.texts.T(loc, "bot.mads.finding_unknown", map[string]any{"Code": adsName(f.Code)})
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return adsName(*p)
	}
	v := f.Values
	money := func(name string) string { return b.adsMoney(loc, v[name], currency) }
	data := map[string]any{"Campaign": str(f.CampaignName)}
	switch f.Code {
	case "spend_no_sales":
		data["Amount"] = money("spend_minor")
	case "rejected_ad":
		data["Ad"], data["Amount"] = str(f.AdName), money("spend_minor")
	case "price_jump":
		data["Pct"] = max(v["change_pct"], -v["change_pct"])
		data["Previous"], data["Current"] = money("previous_cpp_minor"), money("current_cpp_minor")
	case "pixel_drop":
		data["Previous"], data["Orders"] = v["previous_meta_purchases"], v["ours_orders"]
	case "purchases_mismatch":
		data["Meta"], data["Orders"] = v["meta_purchases"], v["ours_orders"]
	case "untagged_share":
		data["Pct"], data["Untagged"], data["Total"] = v["share_pct"], v["orders_untagged"], v["orders_total"]
	case "unmatched_meta":
		data["Orders"] = v["orders"]
	case "nothing_running":
		data["Campaigns"] = v["campaigns"]
	}
	return head + b.texts.T(loc, "bot.mads.finding_"+f.Code, data)
}

func (b *Bot) adsWeek(loc string, st adsState, s openapi.MetaAdsSummary) (string, [][]button) {
	cur := s.AdAccount.Currency
	t := s.Totals
	lines := []string{
		"<b>" + b.texts.T(loc, "bot.mads.week_btn", nil) + "</b>",
		b.texts.T(loc, "bot.mads.week_period", map[string]any{"Since": shownDate(s.Period.Since), "Until": shownDate(s.Period.Until), "Account": adsName(s.AdAccount.Name)}),
		"",
		b.texts.T(loc, "bot.mads.week_spent", map[string]any{"Amount": b.adsMoney(loc, t.SpendMinor, cur), "Previous": b.adsMoney(loc, s.PreviousTotals.SpendMinor, cur)}),
		b.texts.T(loc, "bot.mads.week_purchases", map[string]any{"Count": t.MetaPurchases, "Previous": s.PreviousTotals.MetaPurchases}),
		b.texts.T(loc, "bot.mads.week_orders", map[string]any{"List": b.adsOursLine(loc, t.OurOrdersByCurrency)}),
		b.texts.T(loc, "bot.mads.week_campaigns", map[string]any{"Running": t.RunningCampaigns, "Paused": t.PausedCampaigns}),
		"",
		"<b>" + b.texts.T(loc, "bot.mads.findings_title", nil) + "</b>",
	}
	if len(s.Findings) == 0 {
		lines = append(lines, b.texts.T(loc, "bot.mads.findings_none", nil))
	}
	lo, hi, rows := b.fnPage(loc, adsPrefix+":w:{page}", len(s.Findings), adsFindingsPerPage, st.Page)
	for _, f := range s.Findings[lo:hi] {
		lines = append(lines, b.adsFindingLine(loc, f, cur))
	}
	return strings.Join(lines, "\n"), rows
}

// ─── campaigns, ad sets, ads ──────────────────────────────────────────────────

func (b *Bot) adsStatus(loc, status string) string {
	if !slices.Contains(adsStatuses, status) {
		status = "other"
	}
	return b.texts.T(loc, "bot.mads.status_"+status, nil)
}

func (b *Bot) adsSpend(loc string, minor int64, currency string) string {
	return b.texts.T(loc, "bot.mads.f_spend", map[string]any{"Amount": b.adsMoney(loc, minor, currency)})
}

func (b *Bot) adsCampaigns(loc string, st adsState, r openapi.MetaAdsReport) (string, [][]button) {
	cur := r.AdAccount.Currency
	mark := func(on bool, label string) string {
		if on {
			return "✓ " + label
		}
		return label
	}
	var periods []button
	for _, d := range []int{7, 14, 30, 90} {
		label := b.texts.T(loc, "bot.mads.days_btn", map[string]any{"Days": d})
		periods = append(periods, button{Text: mark(d == st.Days, label), CallbackData: st.list(d, st.Filter, 1)})
	}
	rows := [][]button{periods}
	if len(r.Campaigns) > 0 {
		for _, f := range []struct{ filter, key string }{{adsRunning, "filter_running"}, {adsNotRunning, "filter_not_running"}, {adsAll, "filter_all"}} {
			label := b.texts.T(loc, "bot.mads."+f.key, map[string]any{"Count": len(filterCampaigns(r.Campaigns, f.filter))})
			rows = append(rows, b.fnBtn(mark(f.filter == st.Filter, label), st.list(st.Days, f.filter, 1)))
		}
	}

	var sb strings.Builder
	sb.WriteString("<b>" + b.texts.T(loc, "bot.mads.camps_btn", nil) + "</b>")
	sb.WriteString("\n" + b.texts.T(loc, "bot.mads.account", map[string]any{"Name": adsName(r.AdAccount.Name), "Currency": Esc(cur)}))
	sb.WriteString("\n" + b.texts.T(loc, "bot.mads.period", map[string]any{"Since": shownDate(r.Period.Since), "Until": shownDate(r.Period.Until)}))

	shown := filterCampaigns(r.Campaigns, st.Filter)
	lo, hi, pager := b.fnPage(loc, adsPrefix+":c:"+strconv.Itoa(st.Days)+":"+st.Filter+":{page}", len(shown), adsCampsPerPage, st.ListPage)
	switch {
	case len(r.Campaigns) == 0:
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.mads.empty", nil))
	case len(shown) == 0:
		sb.WriteString("\n\n" + b.texts.T(loc, "bot.mads.filter_empty", nil))
	}
	st.ListPage = lo/adsCampsPerPage + 1
	for i, c := range shown[lo:hi] {
		n := strconv.Itoa(lo + i + 1)
		sb.WriteString("\n\n" + n + ". <b>" + adsName(c.Name) + "</b>\n" + b.adsStatus(loc, c.Status) + " · " + b.adsSpend(loc, c.SpendMinor, cur))
		rows = append(rows, b.fnBtn(n+". "+truncate(c.Name, 45), st.card("k", adsKey(c.Id))))
	}
	rows = append(rows, pager...)
	if r.Truncated {
		sb.WriteString("\n\n<i>" + b.texts.T(loc, "bot.mads.truncated", nil) + "</i>")
	}
	rec := r.Reconciliation
	sb.WriteString("\n\n<b>" + b.texts.T(loc, "bot.mads.rec_title", nil) + "</b>")
	sb.WriteString("\n" + b.texts.T(loc, "bot.mads.rec_counts", map[string]any{
		"Total": adsCount(rec.OrdersTotal, loc), "Tagged": adsCount(rec.OrdersTagged, loc), "Untagged": adsCount(rec.OrdersUntagged, loc),
	}))
	sb.WriteString("\n" + b.texts.T(loc, "bot.mads.rec_unmatched", map[string]any{"Orders": adsCount(rec.UnmatchedMeta.Orders, loc)}))
	sb.WriteString("\n\n<b>" + b.texts.T(loc, "bot.mads.utm_title", nil) + "</b>\n" + b.texts.T(loc, "bot.mads.utm_text", nil))
	sb.WriteString("\n<code>" + Esc(adsUTMTemplate) + "</code>")
	return sb.String(), rows
}

// adsInside draws a screen of one campaign: the card, its ad sets or the ads of
// an ad set. It answers the press of its « Back.
func (b *Bot) adsInside(loc string, st adsState, r openapi.MetaAdsReport) (string, [][]button, string) {
	list := st.list(st.Days, st.Filter, st.ListPage)
	c, _, ok := adsFind(filterCampaigns(r.Campaigns, st.Filter), st.Campaign, func(c openapi.MetaAdsCampaign) string { return c.Id })
	if !ok {
		return b.texts.T(loc, "bot.ec.not_found", nil), nil, list
	}
	cur := r.AdAccount.Currency
	head := "<b>" + adsName(c.Name) + "</b>"
	switch st.View {
	case "k":
		text, rows := b.adsCard(loc, st, c, cur)
		return head + "\n" + text, rows, list
	case "s":
		text, rows := b.adsSets(loc, st, c, cur)
		return head + "\n" + text, rows, st.card("k", st.Campaign)
	}
	set, at, ok := adsFind(c.Adsets, st.Adset, func(s openapi.MetaAdsAdset) string { return s.Id })
	back := st.card("s", st.Campaign) + ":" + strconv.Itoa(at/adsSetsPerPage+1)
	if !ok {
		return b.texts.T(loc, "bot.ec.not_found", nil), nil, list
	}
	lo, hi, rows := b.fnPage(loc, st.card("a", st.Campaign)+":"+st.Adset+":{page}", len(set.Ads), adsAdsPerPage, st.Page)
	text := head + "\n" + b.texts.T(loc, "bot.mads.ads_title", map[string]any{"Name": adsName(set.Name)})
	if len(set.Ads) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.mads.no_ads", nil)
	}
	for _, a := range set.Ads[lo:hi] {
		text += "\n\n<b>" + adsName(a.Name) + "</b>\n" + b.adsStatus(loc, a.Status) + " · " + b.adsSpend(loc, a.SpendMinor, cur)
	}
	return text, rows, back
}

func (b *Bot) adsCard(loc string, st adsState, c openapi.MetaAdsCampaign, cur string) (string, [][]button) {
	line := func(key string, data map[string]any) string { return b.texts.T(loc, "bot.mads."+key, data) }
	value := func(v any) map[string]any { return map[string]any{"Value": v} }

	objective := c.Objective
	if !slices.Contains(adsObjectives, objective) {
		objective = "other"
	}
	dates := "—"
	switch {
	case c.StartDate != nil && c.EndDate != nil:
		dates = line("dates_range", map[string]any{"From": shownDate(*c.StartDate), "To": shownDate(*c.EndDate)})
	case c.StartDate != nil:
		dates = line("dates_from", map[string]any{"From": shownDate(*c.StartDate)})
	case c.EndDate != nil:
		dates = line("dates_to", map[string]any{"To": shownDate(*c.EndDate)})
	}
	budget := "—"
	switch {
	case c.DailyBudgetMinor != nil:
		budget = line("budget_daily", map[string]any{"Amount": b.adsMoney(loc, *c.DailyBudgetMinor, cur)})
	case c.LifetimeBudgetMinor != nil:
		budget = line("budget_lifetime", map[string]any{"Amount": b.adsMoney(loc, *c.LifetimeBudgetMinor, cur)})
	}
	var orders int64
	revenue := make([]string, 0, len(c.Ours))
	for _, o := range c.Ours {
		orders += o.Orders
		revenue = append(revenue, b.adsMoney(loc, o.RevenueMinor, o.Currency))
	}
	if len(revenue) == 0 {
		revenue = []string{"—"}
	}
	var roas string
	switch kind, v := roasOf(c, cur); kind {
	case roasValue:
		roas = line("roas_value", value(adsNumber(v, loc)))
	case roasDiffers:
		roas = line("roas_differs", nil)
	default:
		roas = line("roas_none", nil)
	}
	lines := []string{
		line("f_status", value(b.adsStatus(loc, c.Status))),
		line("f_objective", value(line("objective_"+objective, nil))),
		line("f_dates", value(dates)),
		line("f_budget", value(budget)),
		b.adsSpend(loc, c.SpendMinor, cur),
		line("f_reach", value(adsCount(c.Reach, loc))),
		line("f_meta", map[string]any{"Count": c.MetaPurchases}),
		line("f_ours", map[string]any{"Count": orders}),
		line("f_revenue", value(strings.Join(revenue, " + "))),
		line("f_roas", value(roas)),
	}
	if len(c.Flags) > 0 {
		lines = append(lines, "")
	}
	for _, f := range c.Flags {
		if !slices.Contains(adsFlags, f) {
			f = "unknown"
		}
		lines = append(lines, "⚠ "+line("flag_"+f, nil))
	}
	var rows [][]button
	if len(c.Adsets) == 0 {
		lines = append(lines, "", line("no_adsets", nil))
	} else {
		rows = append(rows, b.fnBtn(line("adsets_btn", map[string]any{"Count": len(c.Adsets)}), st.card("s", st.Campaign)+":1"))
	}
	return strings.Join(lines, "\n"), rows
}

func (b *Bot) adsSets(loc string, st adsState, c openapi.MetaAdsCampaign, cur string) (string, [][]button) {
	lo, hi, pager := b.fnPage(loc, st.card("s", st.Campaign)+":{page}", len(c.Adsets), adsSetsPerPage, st.Page)
	text := b.texts.T(loc, "bot.mads.adsets_title", nil)
	if len(c.Adsets) == 0 {
		text += "\n\n" + b.texts.T(loc, "bot.mads.no_adsets", nil)
	}
	var rows [][]button
	for i, s := range c.Adsets[lo:hi] {
		n := strconv.Itoa(lo + i + 1)
		text += "\n\n" + n + ". <b>" + adsName(s.Name) + "</b>\n" + b.adsStatus(loc, s.Status) + " · " + b.adsSpend(loc, s.SpendMinor, cur)
		if len(s.Ads) > 0 {
			rows = append(rows, b.fnBtn(n+". "+truncate(s.Name, 45), st.card("a", st.Campaign)+":"+adsKey(s.Id)+":1"))
		}
	}
	return text, append(rows, pager...)
}
