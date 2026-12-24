package eventbot

// funnel_view.go — the pure part of the sales funnel screens. It repeats the
// rules of the web event center (apps/event-center/src/lib/salesFunnel.ts and
// outboundClicks.ts): which steps show, which shares show, the order of the
// sources. It never calls the API and never invents a number.

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// funnelSteps are the nine steps in funnel order, as the API names them.
var funnelSteps = []string{
	"view", "tickets_click", "session_open", "seats_chosen", "checkout_start",
	"accept_terms", "payment_open", "add_payment_info", "paid",
}

// funnelKinds are the conversion kinds in funnel order.
var funnelKinds = []string{
	"view_content", "tickets_click", "add_to_cart", "initiate_checkout", "accept_terms", "add_payment_info", "purchase",
}

// A site may never send these steps: hidden while they hold nothing.
func funnelOptionalStep(step string) bool {
	return step == "tickets_click" || step == "accept_terms" || step == "add_payment_info"
}

// The anonymous counters of the widget and the pages: hidden together.
func funnelBrowserStep(step string) bool {
	return step == "view" || step == "session_open" || step == "seats_chosen"
}

func funnelHasData(s openapi.SalesFunnelStep) bool {
	return (s.Count != nil && *s.Count > 0) || s.SuspectCount > 0
}

// fnRow is one step as the screen shows it; Share is nil when there is nothing
// to compare with, or the step counts more than the one before it.
type fnRow struct {
	Step    string
	Count   *int64
	Suspect int64
	Share   *float64
}

func displayShare(share *float64) *float64 {
	if share == nil || *share > 1 {
		return nil
	}
	return share
}

// funnelRows turns the API steps into rows with the API's own shares.
func funnelRows(steps []openapi.SalesFunnelStep) []fnRow {
	out := make([]fnRow, 0, len(steps))
	for _, s := range steps {
		out = append(out, fnRow{Step: s.Step, Count: s.Count, Suspect: s.SuspectCount, Share: displayShare(s.ShareOfPrevious)})
	}
	return out
}

// visibleFunnel drops an optional step with nothing, drops the three browser
// steps together when all are empty, and counts each share against the previous
// VISIBLE row. Without any data nothing is hidden.
func visibleFunnel(steps []openapi.SalesFunnelStep) (rows []fnRow, browserHidden bool) {
	anyData, browser, browserData := false, false, false
	for _, s := range steps {
		has := funnelHasData(s)
		anyData = anyData || has
		if funnelBrowserStep(s.Step) {
			browser = true
			browserData = browserData || has
		}
	}
	browserHidden = anyData && browser && !browserData
	var shown []openapi.SalesFunnelStep
	var at []int // the index of each shown step in the API's list
	for i, s := range steps {
		switch {
		case !anyData:
		case funnelBrowserStep(s.Step):
			if browserHidden {
				continue
			}
		case funnelOptionalStep(s.Step) && !funnelHasData(s):
			continue
		}
		shown = append(shown, s)
		at = append(at, i)
	}
	rows = funnelRows(shown)
	for i := range rows {
		if i == 0 {
			rows[i].Share = nil
			continue
		}
		var share *float64
		cur, prev := rows[i].Count, rows[i-1].Count
		if cur != nil && prev != nil && *prev > 0 {
			v := float64(*cur) / float64(*prev)
			share = &v
		} else if at[i]-1 == at[i-1] {
			share = rows[i].Share
		}
		rows[i].Share = displayShare(share)
	}
	return rows, browserHidden
}

// isEmptyFunnel reports that nothing was counted in any step.
func isEmptyFunnel(f openapi.SalesFunnelResponse) bool {
	var total int64
	for _, s := range f.Steps {
		if s.Count != nil {
			total += *s.Count
		}
		total += s.SuspectCount
	}
	return total == 0 && f.Gateway == nil
}

func stepCount(steps []openapi.SalesFunnelStep, name string) int64 {
	for _, s := range steps {
		if s.Step == name && s.Count != nil {
			return *s.Count
		}
	}
	return 0
}

func directSource(s openapi.SalesFunnelSource) bool { return s.UtmSource == "" && s.UtmCampaign == "" }

// sortedSources is the API's order (biggest first) with the no-utm pair last.
func sortedSources(list []openapi.SalesFunnelSource) []openapi.SalesFunnelSource {
	out := slices.Clone(list)
	sort.SliceStable(out, func(a, b int) bool { return !directSource(out[a]) && directSource(out[b]) })
	return out
}

// sourceColumns are the steps with a number in at least one source.
func sourceColumns(list []openapi.SalesFunnelSource) []string {
	var out []string
	for _, step := range funnelSteps {
		if slices.ContainsFunc(list, func(s openapi.SalesFunnelSource) bool { return stepCount(s.Steps, step) > 0 }) {
			out = append(out, step)
		}
	}
	return out
}

func sourceDisplayName(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "fb", "facebook":
		return "Facebook"
	case "ig", "instagram":
		return "Instagram"
	case "msg":
		return "Messenger"
	case "an":
		return "Audience Network"
	}
	return source
}

// unnamedCampaign reports a numeric campaign id without a name.
func unnamedCampaign(list []openapi.SalesFunnelSource) bool {
	return slices.ContainsFunc(list, func(s openapi.SalesFunnelSource) bool {
		if s.UtmCampaign == "" || strings.Trim(s.UtmCampaign, "0123456789") != "" {
			return false
		}
		return s.UtmCampaignName == nil || *s.UtmCampaignName == ""
	})
}

// funnelWindow is "the last n days, today included" in the zone's days; an
// empty or unknown zone is UTC, as on the server.
func funnelWindow(days int, now time.Time, tz string) (from, to string) {
	zone, err := time.LoadLocation(tz)
	if err != nil {
		zone = time.UTC
	}
	today := now.In(zone)
	// allow:timeformat: a calendar date of the API's from and to
	return today.AddDate(0, 0, -(days - 1)).Format("2006-01-02"), today.Format("2006-01-02")
}

// shownDate is "31.12.2026" for the API's "2026-12-31".
func shownDate(day string) string {
	t, err := time.Parse("2006-01-02", day) // allow:timeformat: a calendar date
	if err != nil {
		return day
	}
	// allow:timeformat: human-readable date for an organizer's chat message
	return t.Format("02.01.2006")
}

func percentText(share float64) string {
	return strconv.Itoa(int(math.Round(share*100))) + "%"
}

// clickShareText is a percent with at most one decimal.
func clickShareText(share float64, locale string) string {
	s := strings.TrimSuffix(strconv.FormatFloat(share*100, 'f', 1, 64), ".0")
	if NormalizeLocale(locale) != "en" {
		s = strings.Replace(s, ".", ",", 1)
	}
	return s + "%"
}
