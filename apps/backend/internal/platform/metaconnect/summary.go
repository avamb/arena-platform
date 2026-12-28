package metaconnect

// summary.go - stage 3 of the ads view: the weekly summary and "what looks
// strange". The current seven days (ending yesterday) are set beside the seven
// before them (campaign level only); findings are structured codes and numbers,
// never text in a language - the client translates. Read only, nothing stored.

import (
	"context"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// Thresholds of the findings.
const (
	SummaryDays = 7

	// A campaign that spent at least this share (percent) of the week's spend
	// with no sale of ours is an alert, a smaller one a warning.
	spendNoSalesAlertSharePct = 20
	// The price of a Meta purchase grew by at least this percent, with at least
	// minPurchasesForPrice purchases in both weeks.
	priceJumpPct         = 50
	minPurchasesForPrice = 3
	pixelDropMinPrevious = 3
	untaggedSharePct     = 30
	untaggedMinOrders    = 5
	summaryTopCampaigns  = 5
)

// Finding codes.
const (
	FindingNothingRunning    = "nothing_running"
	FindingSpendNoSales      = "spend_no_sales"
	FindingRejectedAd        = "rejected_ad"
	FindingNoBudget          = "no_budget"
	FindingPriceJump         = "price_jump"
	FindingPixelDrop         = "pixel_drop"
	FindingPurchasesMismatch = "purchases_mismatch"
	FindingUntaggedShare     = "untagged_share"
	FindingUnmatchedMeta     = "unmatched_meta"
)

// Finding severities.
const (
	SeverityInfo  = "info"
	SeverityWarn  = "warn"
	SeverityAlert = "alert"
)

// Finding is one thing worth the owner's eye. Only codes and whole numbers.
type Finding struct {
	Code         string           `json:"code"`
	Severity     string           `json:"severity"`
	CampaignID   string           `json:"campaign_id,omitempty"`
	CampaignName string           `json:"campaign_name,omitempty"`
	AdID         string           `json:"ad_id,omitempty"`
	AdName       string           `json:"ad_name,omitempty"`
	Values       map[string]int64 `json:"values"`
}

type rankedFinding struct {
	f     Finding
	spend int64
}

func severityRank(s string) int {
	switch s {
	case SeverityAlert:
		return 0
	case SeverityWarn:
		return 1
	}
	return 2
}

func oursOrders(c AdCampaignItem) int64 {
	var n int64
	for _, o := range c.Ours {
		n += o.Orders
	}
	return n
}

// oursSold reports whether the platform sold anything for the campaign: an
// order, or goods money of an order counted earlier.
func oursSold(c AdCampaignItem) bool {
	var revenue int64
	for _, o := range c.Ours {
		revenue += o.RevenueMinor
	}
	return revenue > 0 || oursOrders(c) > 0
}

func campaignHasFlag(c AdCampaignItem, flag string) bool {
	for _, f := range c.Flags {
		if f == flag {
			return true
		}
	}
	return false
}

// BuildFindings finds what looks strange in the current week. current must be
// reconciled (Ours, Flags); previous only needs its campaign rows; rec is the
// reconciliation block of current. Sorted alert, warn, info, inside a severity
// by the money involved, biggest first.
func BuildFindings(current, previous AdsReport, rec Reconciliation) []Finding {
	prev := make(map[string]AdCampaignItem, len(previous.Campaigns))
	for _, c := range previous.Campaigns {
		prev[c.ID] = c
	}
	var out []rankedFinding
	add := func(f Finding, spend int64) {
		if f.Values == nil {
			f.Values = map[string]int64{}
		}
		out = append(out, rankedFinding{f: f, spend: spend})
	}

	running := 0
	for _, c := range current.Campaigns {
		if c.Status == AdStatusRunning {
			running++
		}
	}
	if running == 0 {
		add(Finding{Code: FindingNothingRunning, Severity: SeverityWarn,
			Values: map[string]int64{"campaigns": int64(len(current.Campaigns))}}, 0)
	}

	for _, c := range current.Campaigns {
		ours := oursOrders(c)
		base := Finding{CampaignID: c.ID, CampaignName: c.Name}
		mk := func(code, sev string, values map[string]int64) Finding {
			f := base
			f.Code, f.Severity, f.Values = code, sev, values
			return f
		}

		if c.SpendMinor > 0 && !oursSold(c) {
			sev := SeverityWarn
			if c.SpendMinor*100 >= current.Totals.SpendMinor*spendNoSalesAlertSharePct {
				sev = SeverityAlert
			}
			add(mk(FindingSpendNoSales, sev, map[string]int64{"spend_minor": c.SpendMinor}), c.SpendMinor)
		}
		if c.Status == AdStatusNoBudget {
			add(mk(FindingNoBudget, SeverityWarn, nil), c.SpendMinor)
		}
		for _, s := range c.Adsets {
			for _, a := range s.Ads {
				if a.Status != AdStatusRejected {
					continue
				}
				f := mk(FindingRejectedAd, SeverityAlert, map[string]int64{"spend_minor": a.SpendMinor})
				f.AdID, f.AdName = a.ID, a.Name
				add(f, a.SpendMinor)
			}
		}

		p, hadPrev := prev[c.ID]
		if hadPrev && c.MetaPurchases >= minPurchasesForPrice && p.MetaPurchases >= minPurchasesForPrice &&
			c.CostPerPurchaseMinor != nil && p.CostPerPurchaseMinor != nil && *p.CostPerPurchaseMinor > 0 {
			cur, old := *c.CostPerPurchaseMinor, *p.CostPerPurchaseMinor
			if (cur-old)*100 >= old*priceJumpPct {
				add(mk(FindingPriceJump, SeverityWarn, map[string]int64{
					"current_cpp_minor": cur, "previous_cpp_minor": old, "change_pct": (cur - old) * 100 / old,
				}), c.SpendMinor)
			}
		}
		if c.SpendMinor > 0 && c.MetaPurchases == 0 {
			prevPurchases := p.MetaPurchases
			if (hadPrev && prevPurchases >= pixelDropMinPrevious) || ours > 0 {
				add(mk(FindingPixelDrop, SeverityAlert, map[string]int64{
					"previous_meta_purchases": prevPurchases, "ours_orders": ours,
				}), c.SpendMinor)
			}
		}
		if campaignHasFlag(c, FlagPurchasesMismatch) {
			add(mk(FindingPurchasesMismatch, SeverityWarn, map[string]int64{
				"meta_purchases": c.MetaPurchases, "ours_orders": ours,
			}), c.SpendMinor)
		}
	}

	if rec.OrdersTotal >= untaggedMinOrders && rec.OrdersUntagged*100 >= rec.OrdersTotal*untaggedSharePct {
		add(Finding{Code: FindingUntaggedShare, Severity: SeverityInfo, Values: map[string]int64{
			"share_pct":       (rec.OrdersUntagged*100 + rec.OrdersTotal/2) / rec.OrdersTotal,
			"orders_untagged": rec.OrdersUntagged,
			"orders_total":    rec.OrdersTotal,
		}}, 0)
	}
	if rec.UnmatchedMeta.Orders > 0 {
		add(Finding{Code: FindingUnmatchedMeta, Severity: SeverityWarn,
			Values: map[string]int64{"orders": rec.UnmatchedMeta.Orders}}, 0)
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := severityRank(a.f.Severity), severityRank(b.f.Severity); ra != rb {
			return ra < rb
		}
		if a.spend != b.spend {
			return a.spend > b.spend
		}
		if a.f.Code != b.f.Code {
			return a.f.Code < b.f.Code
		}
		if a.f.CampaignID != b.f.CampaignID {
			return a.f.CampaignID < b.f.CampaignID
		}
		return a.f.AdID < b.f.AdID
	})
	res := make([]Finding, len(out))
	for i := range out {
		res[i] = out[i].f
	}
	return res
}

// SummaryPeriods is the seven days ending yesterday in the account's timezone,
// and the seven days before them.
func SummaryPeriods(now time.Time, tz string) (current, previous AdsPeriod) {
	current = AdsPeriodFor(now.AddDate(0, 0, -1), tz, SummaryDays)
	previous = AdsPeriodFor(now.AddDate(0, 0, -1-SummaryDays), tz, SummaryDays)
	return current, previous
}

// SummaryTotals are the numbers of the current week.
type SummaryTotals struct {
	SpendMinor             int64           `json:"spend_minor"`
	MetaPurchases          int64           `json:"meta_purchases"`
	MetaPurchaseValueMinor int64           `json:"meta_purchase_value_minor"`
	OurOrdersByCurrency    []CurrencyTotal `json:"our_orders_by_currency"`
	RunningCampaigns       int64           `json:"running_campaigns"`
	PausedCampaigns        int64           `json:"paused_campaigns"`
}

// SummaryPreviousTotals are the numbers of the week before.
type SummaryPreviousTotals struct {
	SpendMinor    int64 `json:"spend_minor"`
	MetaPurchases int64 `json:"meta_purchases"`
}

// SummaryCampaign is one of the top campaigns.
type SummaryCampaign struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Status        string         `json:"status"`
	SpendMinor    int64          `json:"spend_minor"`
	MetaPurchases int64          `json:"meta_purchases"`
	Ours          []OursCurrency `json:"ours"`
}

// Summary is the whole answer.
type Summary struct {
	Period         AdsPeriod             `json:"period"`
	PreviousPeriod AdsPeriod             `json:"previous_period"`
	AdAccount      AdAccountInfo         `json:"ad_account"`
	Totals         SummaryTotals         `json:"totals"`
	PreviousTotals SummaryPreviousTotals `json:"previous_totals"`
	TopCampaigns   []SummaryCampaign     `json:"top_campaigns"`
	Findings       []Finding             `json:"findings"`
}

// OrdersByCurrency sums every paid order group per currency, tagged or not.
func OrdersByCurrency(groups []OrderGroup) []CurrencyTotal {
	acc := map[string]*CurrencyTotal{}
	for _, g := range groups {
		cur := strings.ToUpper(strings.TrimSpace(g.Currency))
		t := acc[cur]
		if t == nil {
			t = &CurrencyTotal{Currency: cur}
			acc[cur] = t
		}
		t.Orders += g.Orders
		t.RevenueMinor += g.RevenueMinor
	}
	out := make([]CurrencyTotal, 0, len(acc))
	for _, t := range acc {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

// BuildSummary assembles the answer from the reconciled current report, the
// previous week's campaign-level report and the current week's order groups.
func BuildSummary(current, previous AdsReport, groups []OrderGroup) Summary {
	s := Summary{
		Period: current.Period, PreviousPeriod: previous.Period, AdAccount: current.AdAccount,
		Totals: SummaryTotals{
			SpendMinor: current.Totals.SpendMinor, MetaPurchases: current.Totals.MetaPurchases,
			MetaPurchaseValueMinor: current.Totals.MetaPurchaseValueMinor, OurOrdersByCurrency: OrdersByCurrency(groups),
		},
		PreviousTotals: SummaryPreviousTotals{SpendMinor: previous.Totals.SpendMinor, MetaPurchases: previous.Totals.MetaPurchases},
		TopCampaigns:   []SummaryCampaign{},
		Findings:       BuildFindings(current, previous, current.Reconciliation),
	}
	for _, c := range current.Campaigns { // already sorted by spend
		switch c.Status {
		case AdStatusRunning:
			s.Totals.RunningCampaigns++
		case AdStatusPaused:
			s.Totals.PausedCampaigns++
		}
		if len(s.TopCampaigns) < summaryTopCampaigns {
			ours := c.Ours
			if ours == nil {
				ours = []OursCurrency{}
			}
			s.TopCampaigns = append(s.TopCampaigns, SummaryCampaign{
				ID: c.ID, Name: c.Name, Status: c.Status, SpendMinor: c.SpendMinor, MetaPurchases: c.MetaPurchases, Ours: ours,
			})
		}
	}
	return s
}

// FetchSummaryData reads the current week like FetchAds and, in parallel, the
// campaign-level insights of the previous week (one extra Graph call).
func (c *Client) FetchSummaryData(ctx context.Context, token, actID string, cur, prev AdsPeriod) (AdsData, []AdInsight, error) {
	var data AdsData
	var prevIns []AdInsight
	var prevTrunc bool
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		data, err = c.FetchAds(gctx, token, actID, cur.Since, cur.Until)
		return err
	})
	g.Go(func() (err error) {
		prevIns, prevTrunc, err = c.AdInsights(gctx, token, actID, "campaign", prev.Since, prev.Until)
		return err
	})
	if err := g.Wait(); err != nil {
		return AdsData{}, nil, err
	}
	data.Truncated = data.Truncated || prevTrunc
	return data, prevIns, nil
}

// PreviousReport builds the campaign-level report of the previous week from
// the campaign objects already read for the current one.
func PreviousReport(current AdsData, insights []AdInsight, acct Asset, period AdsPeriod, now time.Time) AdsReport {
	return BuildAdsReport(AdsData{Campaigns: current.Campaigns, CampaignInsight: insights}, acct, period, now)
}
