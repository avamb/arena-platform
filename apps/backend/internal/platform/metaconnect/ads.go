package metaconnect

// ads.go - the READ-ONLY view of an ad account (spec 66 stage M2): campaigns,
// ad sets, ads and their insights, read live with the connection token and
// never stored. Money from Meta is a decimal string in the MAIN unit of the
// account currency (spend, cost per action, action values) and is turned into
// minor units with exact decimal arithmetic; daily_budget and lifetime_budget
// are already minor units. Meta's own message text is never kept: errors are
// the codes of ParseGraphError.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// Limits of one report. Past them the answer carries truncated=true.
const (
	MaxAdCampaigns = 200
	MaxAdSets      = 500
	MaxAds         = 1000

	adsObjectPageLimit  = "100"
	adsInsightPageLimit = "500"
	maxAdsPages         = 12
)

var adAccountRe = regexp.MustCompile(`^(act_)?[0-9]{1,32}$`)

// ErrBadAdAccountID means the ad account id is not a Meta id; nothing was sent.
var ErrBadAdAccountID = errors.New("metaconnect: the ad account id is not a Meta id")

// NormalizeAdAccountID validates id and adds the act_ prefix when it is missing.
func NormalizeAdAccountID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if !adAccountRe.MatchString(id) {
		return "", ErrBadAdAccountID
	}
	if !strings.HasPrefix(id, "act_") {
		id = "act_" + id
	}
	return id, nil
}

// AdObject is one campaign, ad set or ad as Meta lists it. Budgets are minor
// units; nil means Meta sent none (or 0). StopTime also receives an ad set's
// end_time.
type AdObject struct {
	ID              string
	Name            string
	Status          string
	EffectiveStatus string
	Objective       string
	DailyBudget     *int64
	LifetimeBudget  *int64
	StartTime       string
	StopTime        string
	CampaignID      string
	AdsetID         string
}

// ActionValue is one entry of Meta's actions, action_values or
// cost_per_action_type lists.
type ActionValue struct {
	Type  string
	Value string
}

// AdInsight is one insights row of a level.
type AdInsight struct {
	EntityID      string
	Spend         string
	Reach         int64
	Impressions   int64
	Clicks        int64
	Actions       []ActionValue
	ActionValues  []ActionValue
	CostPerAction []ActionValue
}

// AdsData is everything read from Graph for one report.
type AdsData struct {
	Campaigns       []AdObject
	Adsets          []AdObject
	Ads             []AdObject
	CampaignInsight []AdInsight
	AdsetInsight    []AdInsight
	AdInsight       []AdInsight
	// Truncated is true when any list was cut at its limit.
	Truncated bool
}

type rawAdObject struct {
	ID              json.RawMessage `json:"id"`
	Name            string          `json:"name"`
	Status          string          `json:"status"`
	EffectiveStatus string          `json:"effective_status"`
	Objective       string          `json:"objective"`
	DailyBudget     json.RawMessage `json:"daily_budget"`
	LifetimeBudget  json.RawMessage `json:"lifetime_budget"`
	StartTime       string          `json:"start_time"`
	StopTime        string          `json:"stop_time"`
	EndTime         string          `json:"end_time"`
	CampaignID      json.RawMessage `json:"campaign_id"`
	AdsetID         json.RawMessage `json:"adset_id"`
}

type rawActionValue struct {
	ActionType string          `json:"action_type"`
	Value      json.RawMessage `json:"value"`
}

type rawInsight struct {
	Spend         json.RawMessage  `json:"spend"`
	Reach         json.RawMessage  `json:"reach"`
	Impressions   json.RawMessage  `json:"impressions"`
	Clicks        json.RawMessage  `json:"clicks"`
	Actions       []rawActionValue `json:"actions"`
	ActionValues  []rawActionValue `json:"action_values"`
	CostPerAction []rawActionValue `json:"cost_per_action_type"`
	CampaignID    json.RawMessage  `json:"campaign_id"`
	AdsetID       json.RawMessage  `json:"adset_id"`
	AdID          json.RawMessage  `json:"ad_id"`
}

type graphPaging struct {
	Cursors struct {
		After string `json:"after"`
	} `json:"cursors"`
	Next string `json:"next"`
}

func positiveInt(raw json.RawMessage) *int64 {
	n, err := strconv.ParseInt(jsonID(raw), 10, 64)
	if err != nil || n <= 0 {
		return nil
	}
	return &n
}

func countOf(raw json.RawMessage) int64 {
	s := jsonID(raw)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 && f < 1e15 {
		return int64(math.Round(f))
	}
	return 0
}

func actionList(in []rawActionValue) []ActionValue {
	out := make([]ActionValue, 0, len(in))
	for _, a := range in {
		if a.ActionType == "" || len(a.ActionType) > 128 {
			continue
		}
		out = append(out, ActionValue{Type: a.ActionType, Value: jsonID(a.Value)})
	}
	return out
}

// adObjectFields is the field list of one edge: Meta refuses a field that
// the object kind does not have (objective on an ad set, stop_time on an ad).
func adObjectFields(edge string) string {
	switch edge {
	case "campaigns":
		return "id,name,status,effective_status,objective,daily_budget,lifetime_budget,start_time,stop_time"
	case "adsets":
		return "id,name,status,effective_status,daily_budget,lifetime_budget,start_time,end_time,campaign_id"
	default:
		return "id,name,status,effective_status,adset_id,campaign_id"
	}
}

// AdObjects lists the campaigns, adsets or ads edge of an ad account, at most
// max objects; truncated says more existed.
func (c *Client) AdObjects(ctx context.Context, token, actID, edge string, max int) ([]AdObject, bool, error) {
	act, err := NormalizeAdAccountID(actID)
	if err != nil {
		return nil, false, err
	}
	if edge != "campaigns" && edge != "adsets" && edge != "ads" {
		return nil, false, errors.New("metaconnect: unknown ad edge")
	}
	var out []AdObject
	after := ""
	for page := 0; page < maxAdsPages && len(out) <= max; page++ {
		q := url.Values{"fields": {adObjectFields(edge)}, "limit": {adsObjectPageLimit}}
		if after != "" {
			q.Set("after", after)
		}
		var resp struct {
			Data   []rawAdObject `json:"data"`
			Paging graphPaging   `json:"paging"`
		}
		if err := c.do(ctx, "GET", act+"/"+edge, q, nil, token, &resp); err != nil {
			return nil, false, err
		}
		for _, d := range resp.Data {
			id := jsonID(d.ID)
			if id == "" || len(id) > 64 {
				continue
			}
			stop := d.StopTime
			if stop == "" {
				stop = d.EndTime
			}
			out = append(out, AdObject{
				ID: id, Name: clip(d.Name, 256), Status: clip(d.Status, 64), EffectiveStatus: clip(d.EffectiveStatus, 64),
				Objective: clip(d.Objective, 64), DailyBudget: positiveInt(d.DailyBudget), LifetimeBudget: positiveInt(d.LifetimeBudget),
				StartTime: clip(d.StartTime, 64), StopTime: clip(stop, 64), CampaignID: jsonID(d.CampaignID), AdsetID: jsonID(d.AdsetID),
			})
		}
		if resp.Paging.Next == "" || resp.Paging.Cursors.After == "" || resp.Paging.Cursors.After == after {
			break
		}
		after = resp.Paging.Cursors.After
	}
	truncated := false
	if len(out) > max {
		out, truncated = out[:max], true
	}
	return out, truncated, nil
}

// AdInsights reads GET /{act}/insights at one level (campaign, adset or ad)
// for the closed day range since..until (YYYY-MM-DD, the account's own days).
// truncated says the page cap was hit.
func (c *Client) AdInsights(ctx context.Context, token, actID, level, since, until string) ([]AdInsight, bool, error) {
	act, err := NormalizeAdAccountID(actID)
	if err != nil {
		return nil, false, err
	}
	idField := map[string]string{"campaign": "campaign_id", "adset": "adset_id", "ad": "ad_id"}[level]
	if idField == "" {
		return nil, false, errors.New("metaconnect: unknown insights level")
	}
	rng, _ := json.Marshal(map[string]string{"since": since, "until": until})
	var out []AdInsight
	after := ""
	for page := 0; page < maxAdsPages; page++ {
		q := url.Values{
			"level":      {level},
			"time_range": {string(rng)},
			"fields":     {"spend,reach,impressions,clicks,actions,action_values,cost_per_action_type," + idField},
			"limit":      {adsInsightPageLimit},
		}
		if after != "" {
			q.Set("after", after)
		}
		var resp struct {
			Data   []rawInsight `json:"data"`
			Paging graphPaging  `json:"paging"`
		}
		if err := c.do(ctx, "GET", act+"/insights", q, nil, token, &resp); err != nil {
			return nil, false, err
		}
		for _, d := range resp.Data {
			id := ""
			switch level {
			case "campaign":
				id = jsonID(d.CampaignID)
			case "adset":
				id = jsonID(d.AdsetID)
			default:
				id = jsonID(d.AdID)
			}
			if id == "" || len(id) > 64 {
				continue
			}
			out = append(out, AdInsight{
				EntityID: id, Spend: clip(jsonID(d.Spend), 32), Reach: countOf(d.Reach), Impressions: countOf(d.Impressions), Clicks: countOf(d.Clicks),
				Actions: actionList(d.Actions), ActionValues: actionList(d.ActionValues), CostPerAction: actionList(d.CostPerAction),
			})
		}
		if resp.Paging.Next == "" || resp.Paging.Cursors.After == "" || resp.Paging.Cursors.After == after {
			return out, false, nil
		}
		after = resp.Paging.Cursors.After
	}
	return out, true, nil
}

// FetchAds reads the three object lists and the three insights levels of an
// ad account, in parallel. The first Graph error wins.
func (c *Client) FetchAds(ctx context.Context, token, actID, since, until string) (AdsData, error) {
	var d AdsData
	var trunc [6]bool
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		d.Campaigns, trunc[0], err = c.AdObjects(gctx, token, actID, "campaigns", MaxAdCampaigns)
		return err
	})
	g.Go(func() (err error) {
		d.Adsets, trunc[1], err = c.AdObjects(gctx, token, actID, "adsets", MaxAdSets)
		return err
	})
	g.Go(func() (err error) {
		d.Ads, trunc[2], err = c.AdObjects(gctx, token, actID, "ads", MaxAds)
		return err
	})
	g.Go(func() (err error) {
		d.CampaignInsight, trunc[3], err = c.AdInsights(gctx, token, actID, "campaign", since, until)
		return err
	})
	g.Go(func() (err error) {
		d.AdsetInsight, trunc[4], err = c.AdInsights(gctx, token, actID, "adset", since, until)
		return err
	})
	g.Go(func() (err error) {
		d.AdInsight, trunc[5], err = c.AdInsights(gctx, token, actID, "ad", since, until)
		return err
	})
	if err := g.Wait(); err != nil {
		return AdsData{}, err
	}
	for _, t := range trunc {
		d.Truncated = d.Truncated || t
	}
	return d, nil
}

// ---------------------------------------------------------------------------
// Money
// ---------------------------------------------------------------------------

// CurrencyExponent is the number of decimals of a currency's minor unit as
// the platform treats them: 0 for the few zero-decimal currencies, 2 otherwise.
func CurrencyExponent(currency string) int {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "JPY", "KRW", "VND", "CLP", "UGX", "PYG", "RWF":
		return 0
	}
	return 2
}

// MajorToMinor turns a decimal string of main units ("12.34") into minor
// units with exact decimal arithmetic (no float); digits beyond exp round half
// away from zero. ok is false for anything that is not a plain decimal.
func MajorToMinor(s string, exp int) (int64, bool) {
	s = strings.TrimSpace(s)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	if (whole == "" && frac == "") || len(whole) > 15 || len(frac) > 18 || exp < 0 || exp > 4 {
		return 0, false
	}
	for _, part := range []string{whole, frac} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return 0, false
			}
		}
	}
	roundUp := false
	if len(frac) > exp {
		roundUp = frac[exp] >= '5'
		frac = frac[:exp]
	} else {
		frac += strings.Repeat("0", exp-len(frac))
	}
	digits := whole + frac
	if digits == "" {
		digits = "0"
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	if roundUp {
		n++
	}
	if neg {
		n = -n
	}
	return n, true
}

// ---------------------------------------------------------------------------
// Report
// ---------------------------------------------------------------------------

// AdsPeriod is the closed day range of a report.
type AdsPeriod struct {
	Since string `json:"since"`
	Until string `json:"until"`
	Days  int    `json:"days"`
}

// AdsPeriodFor is the last days days up to and including today in the
// account's timezone (UTC when the name is unknown).
func AdsPeriodFor(now time.Time, tz string, days int) AdsPeriod {
	loc := time.UTC
	if l, err := time.LoadLocation(strings.TrimSpace(tz)); err == nil && tz != "" {
		loc = l
	}
	end := now.In(loc)
	start := end.AddDate(0, 0, -(days - 1))
	return AdsPeriod{Since: dayString(start), Until: dayString(end), Days: days}
}

func dayString(t time.Time) string {
	return t.Format("2006-01-02") // allow:timeformat: a Meta day range is a plain calendar date
}

// AdAccountInfo is the account block of the report.
type AdAccountInfo struct {
	MetaID   string `json:"meta_id"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
	Timezone string `json:"timezone"`
}

// AdsTotals sums the campaign-level insights of the period. Reach is left out
// on purpose: people reached by two campaigns would be counted twice.
type AdsTotals struct {
	SpendMinor             int64 `json:"spend_minor"`
	Impressions            int64 `json:"impressions"`
	Clicks                 int64 `json:"clicks"`
	MetaPurchases          int64 `json:"meta_purchases"`
	MetaPurchaseValueMinor int64 `json:"meta_purchase_value_minor"`
}

// AdMetrics are the insight numbers of one campaign, ad set or ad.
type AdMetrics struct {
	SpendMinor             int64  `json:"spend_minor"`
	Reach                  int64  `json:"reach"`
	Impressions            int64  `json:"impressions"`
	Clicks                 int64  `json:"clicks"`
	MetaPurchases          int64  `json:"meta_purchases"`
	MetaPurchaseValueMinor int64  `json:"meta_purchase_value_minor"`
	CostPerPurchaseMinor   *int64 `json:"cost_per_purchase_minor"`
}

// AdItem is one ad.
type AdItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	StatusRaw string `json:"status_raw"`
	AdMetrics
}

// AdSetItem is one ad set with its ads.
type AdSetItem struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Status           string   `json:"status"`
	StatusRaw        string   `json:"status_raw"`
	DailyBudgetMinor *int64   `json:"daily_budget_minor"`
	Ads              []AdItem `json:"ads"`
	AdMetrics
}

// AdCampaignItem is one campaign with its ad sets.
type AdCampaignItem struct {
	ID                  string      `json:"id"`
	Name                string      `json:"name"`
	Status              string      `json:"status"`
	StatusRaw           string      `json:"status_raw"`
	Objective           string      `json:"objective"`
	ObjectiveRaw        string      `json:"objective_raw"`
	StartDate           *string     `json:"start_date"`
	EndDate             *string     `json:"end_date"`
	DailyBudgetMinor    *int64      `json:"daily_budget_minor"`
	LifetimeBudgetMinor *int64      `json:"lifetime_budget_minor"`
	Adsets              []AdSetItem `json:"adsets"`
	// Ours and Flags are the platform's own sales of the campaign (Reconcile).
	Ours  []OursCurrency `json:"ours"`
	Flags []string       `json:"flags"`
	AdMetrics
}

// AdsReport is the whole answer.
type AdsReport struct {
	AdAccount AdAccountInfo    `json:"ad_account"`
	Period    AdsPeriod        `json:"period"`
	Totals    AdsTotals        `json:"totals"`
	Campaigns []AdCampaignItem `json:"campaigns"`
	// Reconciliation is the platform's own orders of the same days (Reconcile).
	Reconciliation Reconciliation `json:"reconciliation"`
	// Truncated is true when a list was cut at its limit.
	Truncated bool `json:"truncated"`
}

// Plain-language status codes (the client translates them).
const (
	AdStatusRunning   = "running"
	AdStatusPaused    = "paused"
	AdStatusRejected  = "rejected"
	AdStatusNoBudget  = "no_budget"
	AdStatusEnded     = "ended"
	AdStatusScheduled = "scheduled"
	AdStatusOther     = "other"
)

// AdObjectiveCode maps a Meta objective to a plain-language code.
func AdObjectiveCode(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "OUTCOME_SALES", "CONVERSIONS", "PRODUCT_CATALOG_SALES":
		return "sales_site"
	case "OUTCOME_LEADS", "LEAD_GENERATION":
		return "leads"
	case "OUTCOME_TRAFFIC", "LINK_CLICKS":
		return "traffic"
	case "OUTCOME_ENGAGEMENT", "POST_ENGAGEMENT", "PAGE_LIKES", "EVENT_RESPONSES", "MESSAGES":
		return "engagement"
	case "OUTCOME_AWARENESS", "BRAND_AWARENESS", "REACH":
		return "awareness"
	case "OUTCOME_APP_PROMOTION", "APP_INSTALLS":
		return "app"
	}
	return "other"
}

var adTimeLayouts = []string{"2006-01-02T15:04:05-0700", time.RFC3339, "2006-01-02T15:04:05Z0700", "2006-01-02"}

func parseAdTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, l := range adTimeLayouts {
		if t, err := time.Parse(l, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func adDate(raw string) *string {
	t, ok := parseAdTime(raw)
	if !ok {
		return nil
	}
	s := dayString(t)
	return &s
}

// adStatus turns Meta's effective status and dates into a plain-language code.
// noBudget only matters for an active object.
func adStatus(effective, status, start, stop string, now time.Time, noBudget bool) string {
	st := strings.ToUpper(strings.TrimSpace(effective))
	if st == "" {
		st = strings.ToUpper(strings.TrimSpace(status))
	}
	switch st {
	case "ARCHIVED", "DELETED":
		return AdStatusEnded
	}
	if t, ok := parseAdTime(stop); ok && !t.After(now) {
		return AdStatusEnded
	}
	switch st {
	case "DISAPPROVED":
		return AdStatusRejected
	case "PAUSED", "CAMPAIGN_PAUSED", "ADSET_PAUSED":
		return AdStatusPaused
	case "ACTIVE":
		if t, ok := parseAdTime(start); ok && t.After(now) {
			return AdStatusScheduled
		}
		if noBudget {
			return AdStatusNoBudget
		}
		return AdStatusRunning
	}
	return AdStatusOther
}

// purchaseTypes is the order of Meta's purchase action types.
var purchaseTypes = []string{"omni_purchase", "purchase", "offsite_conversion.fb_pixel_purchase"}

func pickValue(list []ActionValue, typ string) (string, bool) {
	for _, a := range list {
		if a.Type == typ {
			return a.Value, true
		}
	}
	return "", false
}

// metricsOf builds the numbers of one insights row; a missing row is zeros.
func metricsOf(in *AdInsight, exp int) AdMetrics {
	var m AdMetrics
	if in == nil {
		return m
	}
	m.Reach, m.Impressions, m.Clicks = in.Reach, in.Impressions, in.Clicks
	if n, ok := MajorToMinor(in.Spend, exp); ok {
		m.SpendMinor = n
	}
	for _, typ := range purchaseTypes {
		cnt, ok := pickValue(in.Actions, typ)
		if !ok {
			continue
		}
		m.MetaPurchases = countOf(json.RawMessage(strconv.Quote(cnt)))
		if v, ok := pickValue(in.ActionValues, typ); ok {
			if n, ok := MajorToMinor(v, exp); ok {
				m.MetaPurchaseValueMinor = n
			}
		}
		if m.MetaPurchases > 0 {
			if v, ok := pickValue(in.CostPerAction, typ); ok {
				if n, ok := MajorToMinor(v, exp); ok {
					m.CostPerPurchaseMinor = &n
				}
			}
			if m.CostPerPurchaseMinor == nil {
				n := (m.SpendMinor + m.MetaPurchases/2) / m.MetaPurchases
				m.CostPerPurchaseMinor = &n
			}
		}
		break
	}
	return m
}

func insightIndex(rows []AdInsight) map[string]*AdInsight {
	idx := make(map[string]*AdInsight, len(rows))
	for i := range rows {
		if _, dup := idx[rows[i].EntityID]; !dup {
			idx[rows[i].EntityID] = &rows[i]
		}
	}
	return idx
}

// BuildAdsReport nests ads in ad sets in campaigns, adds the insights, and
// turns statuses, objectives and money into the report. Everything is sorted
// by spend, biggest first.
func BuildAdsReport(d AdsData, acct Asset, period AdsPeriod, now time.Time) AdsReport {
	exp := CurrencyExponent(acct.Currency)
	rep := AdsReport{
		AdAccount: AdAccountInfo{MetaID: acct.MetaID, Name: acct.Name, Currency: acct.Currency, Timezone: acct.Timezone},
		Period:    period,
		Campaigns: []AdCampaignItem{},
		Truncated: d.Truncated,
	}
	for i := range d.CampaignInsight {
		m := metricsOf(&d.CampaignInsight[i], exp)
		rep.Totals.SpendMinor += m.SpendMinor
		rep.Totals.Impressions += m.Impressions
		rep.Totals.Clicks += m.Clicks
		rep.Totals.MetaPurchases += m.MetaPurchases
		rep.Totals.MetaPurchaseValueMinor += m.MetaPurchaseValueMinor
	}
	cIns, sIns, aIns := insightIndex(d.CampaignInsight), insightIndex(d.AdsetInsight), insightIndex(d.AdInsight)

	adsBySet := map[string][]AdItem{}
	for _, a := range d.Ads {
		adsBySet[a.AdsetID] = append(adsBySet[a.AdsetID], AdItem{
			ID: a.ID, Name: a.Name, Status: adStatus(a.EffectiveStatus, a.Status, "", "", now, false), StatusRaw: statusRaw(a),
			AdMetrics: metricsOf(aIns[a.ID], exp),
		})
	}
	campaignHasBudget := map[string]bool{}
	for _, c := range d.Campaigns {
		campaignHasBudget[c.ID] = c.DailyBudget != nil || c.LifetimeBudget != nil
	}
	for _, s := range d.Adsets {
		if s.DailyBudget != nil || s.LifetimeBudget != nil {
			campaignHasBudget[s.CampaignID] = true
		}
	}
	setsByCampaign := map[string][]AdSetItem{}
	for _, s := range d.Adsets {
		ownBudget := s.DailyBudget != nil || s.LifetimeBudget != nil
		ads := adsBySet[s.ID]
		if ads == nil {
			ads = []AdItem{}
		}
		sortBySpend(ads, func(a AdItem) (int64, string) { return a.SpendMinor, a.ID })
		setsByCampaign[s.CampaignID] = append(setsByCampaign[s.CampaignID], AdSetItem{
			ID: s.ID, Name: s.Name, StatusRaw: statusRaw(s), DailyBudgetMinor: s.DailyBudget, Ads: ads,
			Status:    adStatus(s.EffectiveStatus, s.Status, s.StartTime, s.StopTime, now, !ownBudget && !campaignHasBudget[s.CampaignID]),
			AdMetrics: metricsOf(sIns[s.ID], exp),
		})
	}
	for _, c := range d.Campaigns {
		sets := setsByCampaign[c.ID]
		if sets == nil {
			sets = []AdSetItem{}
		}
		sortBySpend(sets, func(a AdSetItem) (int64, string) { return a.SpendMinor, a.ID })
		rep.Campaigns = append(rep.Campaigns, AdCampaignItem{
			ID: c.ID, Name: c.Name, StatusRaw: statusRaw(c), Objective: AdObjectiveCode(c.Objective), ObjectiveRaw: c.Objective,
			StartDate: adDate(c.StartTime), EndDate: adDate(c.StopTime), DailyBudgetMinor: c.DailyBudget, LifetimeBudgetMinor: c.LifetimeBudget,
			Adsets:    sets,
			Status:    adStatus(c.EffectiveStatus, c.Status, c.StartTime, c.StopTime, now, !campaignHasBudget[c.ID]),
			AdMetrics: metricsOf(cIns[c.ID], exp),
		})
	}
	sortBySpend(rep.Campaigns, func(a AdCampaignItem) (int64, string) { return a.SpendMinor, a.ID })
	return rep
}

func statusRaw(o AdObject) string {
	if o.EffectiveStatus != "" {
		return o.EffectiveStatus
	}
	return o.Status
}

func sortBySpend[T any](list []T, key func(T) (int64, string)) {
	sort.SliceStable(list, func(i, j int) bool {
		si, ii := key(list[i])
		sj, ij := key(list[j])
		if si != sj {
			return si > sj
		}
		return ii < ij
	})
}
