package metaconnect

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func i64s(n int64) *int64 { return &n }

func sc(id string, status string, spend, purchases int64, cpp *int64, ours int64, flags ...string) AdCampaignItem {
	c := AdCampaignItem{ID: id, Name: "name-" + id, Status: status, Flags: flags, Ours: []OursCurrency{}}
	c.SpendMinor, c.MetaPurchases, c.CostPerPurchaseMinor = spend, purchases, cpp
	if ours > 0 {
		c.Ours = []OursCurrency{{Currency: "EUR", Orders: ours}}
	}
	return c
}

func report(camps ...AdCampaignItem) AdsReport {
	r := AdsReport{Campaigns: camps}
	for _, c := range camps {
		r.Totals.SpendMinor += c.SpendMinor
	}
	return r
}

func find(fs []Finding, code, campaign string) *Finding {
	for i := range fs {
		if fs[i].Code == code && fs[i].CampaignID == campaign {
			return &fs[i]
		}
	}
	return nil
}

func TestBuildFindings_NothingRunning(t *testing.T) {
	fs := BuildFindings(report(sc("c1", AdStatusPaused, 0, 0, nil, 0)), report(), Reconciliation{})
	if f := find(fs, FindingNothingRunning, ""); f == nil || f.Severity != SeverityWarn {
		t.Fatalf("%+v", fs)
	}
	fs = BuildFindings(report(sc("c1", AdStatusRunning, 0, 0, nil, 0)), report(), Reconciliation{})
	if find(fs, FindingNothingRunning, "") != nil {
		t.Fatalf("a running campaign: %+v", fs)
	}
	if fs := BuildFindings(report(), report(), Reconciliation{}); find(fs, FindingNothingRunning, "") == nil {
		t.Fatal("an account with no campaigns runs nothing")
	}
}

func TestBuildFindings_SpendNoSalesSeverity(t *testing.T) {
	// Total 1000: a campaign with 200 is exactly 20 percent -> alert, 199 -> warn.
	cur := report(
		sc("big", AdStatusRunning, 200, 0, nil, 0),
		sc("small", AdStatusRunning, 199, 1, i64s(199), 0),
		sc("rest", AdStatusRunning, 601, 5, i64s(120), 3),
	)
	fs := BuildFindings(cur, report(), Reconciliation{})
	if f := find(fs, FindingSpendNoSales, "big"); f == nil || f.Severity != SeverityAlert || f.Values["spend_minor"] != 200 {
		t.Fatalf("big: %+v", fs)
	}
	if f := find(fs, FindingSpendNoSales, "small"); f == nil || f.Severity != SeverityWarn {
		t.Fatalf("small: %+v", fs)
	}
	if find(fs, FindingSpendNoSales, "rest") != nil {
		t.Fatal("a campaign with orders is not spend_no_sales")
	}
	// No spend, no finding.
	if fs := BuildFindings(report(sc("z", AdStatusRunning, 0, 0, nil, 0)), report(), Reconciliation{}); find(fs, FindingSpendNoSales, "z") != nil {
		t.Fatal("zero spend")
	}
}

func TestBuildFindings_RejectedAdAndNoBudget(t *testing.T) {
	c := sc("c1", AdStatusNoBudget, 0, 0, nil, 0)
	c.Adsets = []AdSetItem{{ID: "s1", Ads: []AdItem{
		{ID: "a1", Name: "Video", Status: AdStatusRejected, AdMetrics: AdMetrics{SpendMinor: 50}},
		{ID: "a2", Name: "Ok", Status: AdStatusRunning},
	}}}
	fs := BuildFindings(report(c), report(), Reconciliation{})
	f := find(fs, FindingRejectedAd, "c1")
	if f == nil || f.Severity != SeverityAlert || f.AdID != "a1" || f.AdName != "Video" || f.CampaignName != "name-c1" || f.Values["spend_minor"] != 50 {
		t.Fatalf("rejected: %+v", fs)
	}
	if f := find(fs, FindingNoBudget, "c1"); f == nil || f.Severity != SeverityWarn {
		t.Fatalf("no_budget: %+v", fs)
	}
	n := 0
	for _, f := range fs {
		if f.Code == FindingRejectedAd {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("one rejected ad, got %d", n)
	}
}

func TestBuildFindings_PriceJumpThresholds(t *testing.T) {
	cases := []struct {
		name                string
		cur, prev           int64
		curPurch, prevPurch int64
		want                bool
		wantPct             int64
	}{
		{"exactly 50 percent", 150, 100, 3, 3, true, 50},
		{"49 percent", 149, 100, 3, 3, false, 0},
		{"doubled", 200, 100, 5, 4, true, 100},
		{"too few now", 300, 100, 2, 3, false, 0},
		{"too few before", 300, 100, 3, 2, false, 0},
		{"cheaper", 80, 100, 3, 3, false, 0},
	}
	for _, c := range cases {
		cur := report(sc("c1", AdStatusRunning, 500, c.curPurch, i64s(c.cur), 3))
		prev := report(sc("c1", AdStatusRunning, 500, c.prevPurch, i64s(c.prev), 3))
		f := find(BuildFindings(cur, prev, Reconciliation{}), FindingPriceJump, "c1")
		if (f != nil) != c.want {
			t.Errorf("%s: got %+v", c.name, f)
			continue
		}
		if f != nil && (f.Severity != SeverityWarn || f.Values["current_cpp_minor"] != c.cur || f.Values["previous_cpp_minor"] != c.prev || f.Values["change_pct"] != c.wantPct) {
			t.Errorf("%s: %+v", c.name, f)
		}
	}
	// A campaign absent last week cannot jump.
	cur := report(sc("new", AdStatusRunning, 500, 5, i64s(500), 5))
	if find(BuildFindings(cur, report(), Reconciliation{}), FindingPriceJump, "new") != nil {
		t.Fatal("no previous week")
	}
}

func TestBuildFindings_PixelDrop(t *testing.T) {
	// Prev 3 purchases, Meta zero now, money spent.
	cur := report(sc("a", AdStatusRunning, 100, 0, nil, 0))
	prev := report(sc("a", AdStatusRunning, 100, 3, i64s(33), 0))
	f := find(BuildFindings(cur, prev, Reconciliation{}), FindingPixelDrop, "a")
	if f == nil || f.Severity != SeverityAlert || f.Values["previous_meta_purchases"] != 3 || f.Values["ours_orders"] != 0 {
		t.Fatalf("previous: %+v", f)
	}
	// 2 before is not enough.
	prev = report(sc("a", AdStatusRunning, 100, 2, i64s(50), 0))
	if find(BuildFindings(cur, prev, Reconciliation{}), FindingPixelDrop, "a") != nil {
		t.Fatal("only 2 before")
	}
	// Our orders exist, Meta counts none.
	cur = report(sc("b", AdStatusRunning, 100, 0, nil, 4))
	f = find(BuildFindings(cur, report(), Reconciliation{}), FindingPixelDrop, "b")
	if f == nil || f.Values["ours_orders"] != 4 || f.Values["previous_meta_purchases"] != 0 {
		t.Fatalf("ours: %+v", f)
	}
	// No spend: not a pixel question.
	cur = report(sc("c", AdStatusRunning, 0, 0, nil, 4))
	if find(BuildFindings(cur, report(), Reconciliation{}), FindingPixelDrop, "c") != nil {
		t.Fatal("no spend")
	}
	// Meta counts purchases: no drop.
	cur = report(sc("d", AdStatusRunning, 100, 1, i64s(100), 4))
	if find(BuildFindings(cur, report(), Reconciliation{}), FindingPixelDrop, "d") != nil {
		t.Fatal("Meta counted one")
	}
}

func TestBuildFindings_PurchasesMismatchFromFlag(t *testing.T) {
	cur := report(sc("a", AdStatusRunning, 100, 10, i64s(10), 3, FlagPurchasesMismatch), sc("b", AdStatusRunning, 100, 3, i64s(30), 3))
	fs := BuildFindings(cur, report(), Reconciliation{})
	f := find(fs, FindingPurchasesMismatch, "a")
	if f == nil || f.Severity != SeverityWarn || f.Values["meta_purchases"] != 10 || f.Values["ours_orders"] != 3 {
		t.Fatalf("%+v", fs)
	}
	if find(fs, FindingPurchasesMismatch, "b") != nil {
		t.Fatal("no flag, no finding")
	}
}

func TestBuildFindings_UntaggedAndUnmatched(t *testing.T) {
	cases := []struct {
		total, untagged int64
		want            bool
	}{
		{5, 2, true},   // 40 percent, 5 orders
		{4, 4, false},  // too few orders
		{10, 3, true},  // exactly 30 percent
		{10, 2, false}, // 20 percent
		{7, 2, false},  // 28.6 percent
	}
	for _, c := range cases {
		fs := BuildFindings(report(sc("a", AdStatusRunning, 0, 0, nil, 0)), report(), Reconciliation{OrdersTotal: c.total, OrdersUntagged: c.untagged})
		f := find(fs, FindingUntaggedShare, "")
		if (f != nil) != c.want {
			t.Errorf("%+v: %+v", c, f)
			continue
		}
		if f != nil && (f.Severity != SeverityInfo || f.Values["orders_total"] != c.total || f.Values["orders_untagged"] != c.untagged ||
			f.Values["share_pct"] != (c.untagged*100+c.total/2)/c.total) {
			t.Errorf("%+v: %+v", c, f)
		}
	}
	rec := Reconciliation{UnmatchedMeta: UnmatchedMeta{Orders: 2}}
	if f := find(BuildFindings(report(), report(), rec), FindingUnmatchedMeta, ""); f == nil || f.Severity != SeverityWarn || f.Values["orders"] != 2 {
		t.Fatalf("%+v", f)
	}
	if f := find(BuildFindings(report(), report(), Reconciliation{}), FindingUnmatchedMeta, ""); f != nil {
		t.Fatal("none unmatched")
	}
}

func TestBuildFindings_OrderAndValuesNeverNil(t *testing.T) {
	cur := report(
		sc("small", AdStatusRunning, 100, 0, nil, 0), // spend_no_sales: warn (100 of 1000 is 10 percent)
		sc("noBudget", AdStatusNoBudget, 0, 0, nil, 0),
		sc("big", AdStatusRunning, 900, 0, nil, 0), // alert, bigger spend
	)
	cur.Campaigns[0].Adsets = []AdSetItem{{Ads: []AdItem{{ID: "a1", Status: AdStatusRejected, AdMetrics: AdMetrics{SpendMinor: 10}}}}}
	rec := Reconciliation{OrdersTotal: 10, OrdersUntagged: 5, UnmatchedMeta: UnmatchedMeta{Orders: 1}}
	fs := BuildFindings(cur, report(), rec)
	var got []string
	last := -1
	for _, f := range fs {
		got = append(got, f.Severity+":"+f.Code+":"+f.CampaignID)
		if r := severityRank(f.Severity); r < last {
			t.Fatalf("severity order broken: %v", got)
		} else {
			last = r
		}
		if f.Values == nil {
			t.Fatalf("nil values: %+v", f)
		}
	}
	// Alerts first, biggest money first: big (900) before the rejected ad (10).
	if len(got) < 5 || got[0] != "alert:spend_no_sales:big" || got[1] != "alert:rejected_ad:small" {
		t.Fatalf("order: %v", got)
	}
	idx := func(s string) int {
		for i, g := range got {
			if g == s {
				return i
			}
		}
		return -1
	}
	if idx("warn:spend_no_sales:small") < 2 || idx("warn:no_budget:noBudget") < idx("warn:spend_no_sales:small") {
		t.Fatalf("warn order: %v", got)
	}
	// info last.
	if !strings.HasPrefix(got[len(got)-1], "info:") {
		t.Fatalf("info last: %v", got)
	}
	// Deterministic.
	if again := BuildFindings(cur, report(), rec); !reflect.DeepEqual(fs, again) {
		t.Fatal("not deterministic")
	}
	// JSON never carries a null values object or empty optional ids.
	b, _ := json.Marshal(fs)
	if strings.Contains(string(b), `"values":null`) || strings.Contains(string(b), `"ad_id":""`) {
		t.Fatalf("json: %s", b)
	}
}

func TestSummaryPeriods(t *testing.T) {
	// 23:30 UTC on 2026-12-20 is already the 21st in Prague: yesterday is the 20th.
	now := time.Date(2026, 12, 20, 23, 30, 0, 0, time.UTC)
	cur, prev := SummaryPeriods(now, "Europe/Prague")
	if cur.Since != "2026-12-14" || cur.Until != "2026-12-20" || cur.Days != 7 || prev.Since != "2026-12-07" || prev.Until != "2026-12-13" || prev.Days != 7 {
		t.Fatalf("%+v %+v", cur, prev)
	}
	cur, prev = SummaryPeriods(now, "Nowhere/Land")
	if cur.Until != "2026-12-19" || prev.Until != "2026-12-12" {
		t.Fatalf("utc fallback: %+v %+v", cur, prev)
	}
}

func TestBuildSummary(t *testing.T) {
	cur := report(
		sc("c1", AdStatusRunning, 600, 3, i64s(200), 2),
		sc("c2", AdStatusPaused, 300, 0, nil, 0),
		sc("c3", AdStatusRunning, 200, 0, nil, 0),
		sc("c4", AdStatusEnded, 100, 0, nil, 0),
		sc("c5", AdStatusRunning, 50, 0, nil, 0),
		sc("c6", AdStatusRunning, 10, 0, nil, 0),
	)
	cur.Totals = AdsTotals{SpendMinor: 1260, MetaPurchases: 3, MetaPurchaseValueMinor: 900}
	cur.Period = AdsPeriod{Since: "a", Until: "b", Days: 7}
	prev := AdsReport{Period: AdsPeriod{Since: "c", Until: "d", Days: 7}, Totals: AdsTotals{SpendMinor: 777, MetaPurchases: 5}}
	groups := []OrderGroup{
		{Currency: "eur", Orders: 2, RevenueMinor: 100},
		{Source: "fb", Currency: "EUR", Orders: 1, RevenueMinor: 50},
		{Currency: "ILS", Orders: 4, RevenueMinor: 400},
	}
	s := BuildSummary(cur, prev, groups)
	if s.Totals.SpendMinor != 1260 || s.Totals.RunningCampaigns != 4 || s.Totals.PausedCampaigns != 1 ||
		s.PreviousTotals.SpendMinor != 777 || s.PreviousTotals.MetaPurchases != 5 || s.PreviousPeriod.Since != "c" {
		t.Fatalf("%+v", s)
	}
	want := []CurrencyTotal{{Currency: "EUR", Orders: 3, RevenueMinor: 150}, {Currency: "ILS", Orders: 4, RevenueMinor: 400}}
	if !reflect.DeepEqual(s.Totals.OurOrdersByCurrency, want) {
		t.Fatalf("orders: %+v", s.Totals.OurOrdersByCurrency)
	}
	if len(s.TopCampaigns) != 5 || s.TopCampaigns[0].ID != "c1" || s.TopCampaigns[4].ID != "c5" || s.TopCampaigns[1].Ours == nil {
		t.Fatalf("top: %+v", s.TopCampaigns)
	}
	b, _ := json.Marshal(BuildSummary(report(), report(), nil))
	if strings.Contains(string(b), "null") {
		t.Fatalf("empty summary has null: %s", b)
	}
}

// sumStub answers two weeks differently, by time_range.
type sumStub struct {
	t        *testing.T
	mu       sync.Mutex
	insights []string // "level:since:until"
	badAuth  bool
}

func (a *sumStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		a.badAuth = true
	}
	a.mu.Unlock()
	q := r.URL.Query()
	switch r.URL.Path {
	case "/v25.0/act_55/campaigns":
		_, _ = w.Write([]byte(`{"data":[{"id":"c1","name":"Spring","effective_status":"ACTIVE","objective":"OUTCOME_SALES","daily_budget":"5000"}]}`))
	case "/v25.0/act_55/adsets", "/v25.0/act_55/ads":
		_, _ = w.Write([]byte(`{"data":[]}`))
	case "/v25.0/act_55/insights":
		var rng map[string]string
		if err := json.Unmarshal([]byte(q.Get("time_range")), &rng); err != nil {
			a.t.Errorf("time_range = %q", q.Get("time_range"))
		}
		a.mu.Lock()
		a.insights = append(a.insights, q.Get("level")+":"+rng["since"]+":"+rng["until"])
		a.mu.Unlock()
		if q.Get("level") != "campaign" {
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		if rng["since"] == "2026-12-07" {
			_, _ = w.Write([]byte(`{"data":[{"campaign_id":"c1","spend":"40.00","actions":[{"action_type":"omni_purchase","value":"4"}],` +
				`"action_values":[{"action_type":"omni_purchase","value":"80"}],"cost_per_action_type":[{"action_type":"omni_purchase","value":"10.00"}]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"campaign_id":"c1","spend":"90.00","actions":[{"action_type":"omni_purchase","value":"3"}],` +
			`"action_values":[{"action_type":"omni_purchase","value":"90"}],"cost_per_action_type":[{"action_type":"omni_purchase","value":"30.00"}]}]}`))
	default:
		w.WriteHeader(404)
	}
}

func TestFetchSummaryData_TwoWeeks(t *testing.T) {
	stub := &sumStub{t: t}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	c := NewClient(srv.URL, "v25.0", "app", "secret-value", srv.Client())
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	curP, prevP := SummaryPeriods(now, "UTC")
	data, prevIns, err := c.FetchSummaryData(context.Background(), "tok", "55", curP, prevP)
	if err != nil {
		t.Fatal(err)
	}
	if stub.badAuth {
		t.Fatal("a request went without the Authorization header")
	}
	// Exactly one extra insights call: the previous week at campaign level.
	prevCalls, curCalls := 0, 0
	for _, s := range stub.insights {
		switch {
		case strings.HasSuffix(s, ":"+prevP.Since+":"+prevP.Until):
			prevCalls++
			if !strings.HasPrefix(s, "campaign:") {
				t.Fatalf("previous week at level %s", s)
			}
		case strings.HasSuffix(s, ":"+curP.Since+":"+curP.Until):
			curCalls++
		default:
			t.Fatalf("unexpected range %s", s)
		}
	}
	if prevCalls != 1 || curCalls != 3 {
		t.Fatalf("insight calls: prev=%d cur=%d (%v)", prevCalls, curCalls, stub.insights)
	}
	acct := Asset{MetaID: "act_55", Name: "Ads", Currency: "EUR", Timezone: "UTC"}
	current := Reconcile(BuildAdsReport(data, acct, curP, now), []OrderGroup{{Source: "fb", Campaign: "c1", Currency: "EUR", Orders: 3, RevenueMinor: 9000}})
	previous := PreviousReport(data, prevIns, acct, prevP, now)
	if previous.Totals.SpendMinor != 4000 || previous.Totals.MetaPurchases != 4 || previous.Period != prevP || len(previous.Campaigns) != 1 {
		t.Fatalf("previous: %+v", previous)
	}
	s := BuildSummary(current, previous, nil)
	if s.Totals.SpendMinor != 9000 || s.PreviousTotals.SpendMinor != 4000 {
		t.Fatalf("%+v", s)
	}
	// 10.00 -> 30.00 per purchase with 3 and 4 purchases: a price jump of 200 percent.
	f := find(s.Findings, FindingPriceJump, "c1")
	if f == nil || f.Values["change_pct"] != 200 || f.Values["previous_cpp_minor"] != 1000 || f.Values["current_cpp_minor"] != 3000 {
		t.Fatalf("findings: %+v", s.Findings)
	}
}

func TestFetchSummaryData_PreviousWeekErrorFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/insights") && strings.Contains(r.URL.Query().Get("time_range"), "2026-12-07") {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":17,"message":"Meta secret words"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "v25.0", "app", "secret", srv.Client())
	_, _, err := c.FetchSummaryData(context.Background(), "tok", "55",
		AdsPeriod{Since: "2026-12-14", Until: "2026-12-20", Days: 7}, AdsPeriod{Since: "2026-12-07", Until: "2026-12-13", Days: 7})
	if err == nil || strings.Contains(err.Error(), "Meta secret words") {
		t.Fatalf("err = %v", err)
	}
}
