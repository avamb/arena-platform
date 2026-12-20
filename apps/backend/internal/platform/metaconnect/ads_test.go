package metaconnect

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMajorToMinor(t *testing.T) {
	cases := []struct {
		in   string
		exp  int
		want int64
		ok   bool
	}{
		{"12.34", 2, 1234, true},
		{"0.1", 2, 10, true},
		{"0.29", 2, 29, true}, // a float64 would give 28
		{"19.99", 2, 1999, true},
		{"1.005", 2, 101, true}, // half away from zero, exactly
		{"1.004", 2, 100, true},
		{"7", 2, 700, true},
		{".5", 2, 50, true},
		{"1234", 0, 1234, true},
		{"1234.5", 0, 1235, true},
		{"-3.10", 2, -310, true},
		{"1e3", 2, 0, false},
		{"abc", 2, 0, false},
		{"", 2, 0, false},
		{"1234567890123456.00", 2, 0, false},
	}
	for _, c := range cases {
		got, ok := MajorToMinor(c.in, c.exp)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("MajorToMinor(%q,%d) = %d,%v want %d,%v", c.in, c.exp, got, ok, c.want, c.ok)
		}
	}
	if CurrencyExponent("jpy") != 0 || CurrencyExponent("EUR") != 2 || CurrencyExponent("") != 2 {
		t.Fatal("currency exponents")
	}
}

func TestNormalizeAdAccountID(t *testing.T) {
	if got, err := NormalizeAdAccountID("123"); err != nil || got != "act_123" {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := NormalizeAdAccountID("act_123"); err != nil || got != "act_123" {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range []string{"", "act_", "act_12a", "12/../x", "123?x=1", strings.Repeat("1", 33)} {
		if _, err := NormalizeAdAccountID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	c := NewClient("http://127.0.0.1:1", "v25.0", "a", "s", nil)
	if _, _, err := c.AdObjects(context.Background(), "tok", "evil/../me", "campaigns", 10); err != ErrBadAdAccountID {
		t.Fatalf("bad id reached the network: %v", err)
	}
}

func TestAdObjectiveCode(t *testing.T) {
	for in, want := range map[string]string{
		"OUTCOME_SALES": "sales_site", "CONVERSIONS": "sales_site", "OUTCOME_LEADS": "leads", "OUTCOME_TRAFFIC": "traffic",
		"LINK_CLICKS": "traffic", "OUTCOME_ENGAGEMENT": "engagement", "OUTCOME_AWARENESS": "awareness",
		"OUTCOME_APP_PROMOTION": "app", "SOMETHING_NEW": "other", "": "other",
	} {
		if got := AdObjectiveCode(in); got != want {
			t.Errorf("objective %q = %q want %q", in, got, want)
		}
	}
}

func TestAdStatus(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name             string
		eff, start, stop string
		noBudget         bool
		want             string
	}{
		{"active", "ACTIVE", "2026-12-01T10:00:00+0000", "", false, AdStatusRunning},
		{"no budget", "ACTIVE", "", "", true, AdStatusNoBudget},
		{"paused", "PAUSED", "", "", false, AdStatusPaused},
		{"campaign paused", "CAMPAIGN_PAUSED", "", "", false, AdStatusPaused},
		{"adset paused", "ADSET_PAUSED", "", "", false, AdStatusPaused},
		{"rejected", "DISAPPROVED", "", "", false, AdStatusRejected},
		{"issues", "WITH_ISSUES", "", "", false, AdStatusOther},
		{"review", "PENDING_REVIEW", "", "", false, AdStatusOther},
		{"archived", "ARCHIVED", "", "", false, AdStatusEnded},
		{"deleted", "DELETED", "", "", false, AdStatusEnded},
		{"stop in the past", "ACTIVE", "", "2026-12-10T00:00:00+0000", false, AdStatusEnded},
		{"stop in the future", "ACTIVE", "", "2027-01-10T00:00:00+0000", false, AdStatusRunning},
		{"start in the future", "ACTIVE", "2026-12-25T10:00:00+0000", "", false, AdStatusScheduled},
		{"unknown", "SOMETHING", "", "", false, AdStatusOther},
	}
	for _, c := range cases {
		if got := adStatus(c.eff, "", c.start, c.stop, now, c.noBudget); got != c.want {
			t.Errorf("%s: %q want %q", c.name, got, c.want)
		}
	}
}

func TestAdsPeriodFor(t *testing.T) {
	// 23:30 UTC on the 20th is already the 21st in Prague.
	now := time.Date(2026, 12, 20, 23, 30, 0, 0, time.UTC)
	p := AdsPeriodFor(now, "Europe/Prague", 7)
	if p.Until != "2026-12-21" || p.Since != "2026-12-15" || p.Days != 7 {
		t.Fatalf("%+v", p)
	}
	if p := AdsPeriodFor(now, "Not/AZone", 30); p.Until != "2026-12-20" || p.Since != "2026-11-21" {
		t.Fatalf("%+v", p)
	}
}

// adsStub is a Graph stub of an ad account: pages of campaigns, ad sets, ads
// and insights. It records every request.
type adsStub struct {
	t        *testing.T
	mu       sync.Mutex
	requests []string
	badAuth  bool
	failCode int
}

func (a *adsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.requests = append(a.requests, r.URL.String())
	if r.Header.Get("Authorization") != "Bearer tok" {
		a.badAuth = true
	}
	fail := a.failCode
	a.mu.Unlock()
	if fail != 0 {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":{"code":` + itoa(fail) + `,"message":"Meta secret words"}}`))
		return
	}
	q := r.URL.Query()
	base := "http://" + r.Host + "/v25.0/act_55/"
	switch r.URL.Path {
	case "/v25.0/act_55/campaigns":
		if q.Get("after") == "" {
			_, _ = w.Write([]byte(`{"data":[{"id":"c1","name":"Spring sale","status":"ACTIVE","effective_status":"ACTIVE","objective":"OUTCOME_SALES","daily_budget":"5000","start_time":"2026-12-01T10:00:00+0100"}],` +
				`"paging":{"cursors":{"after":"p2"},"next":"` + base + `campaigns?after=p2"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"c2","name":"No money","status":"ACTIVE","effective_status":"ACTIVE","objective":"LINK_CLICKS","daily_budget":"0"}]}`))
	case "/v25.0/act_55/adsets":
		_, _ = w.Write([]byte(`{"data":[{"id":"s1","name":"Prague 25-45","effective_status":"ACTIVE","campaign_id":"c1","daily_budget":"2500"},` +
			`{"id":"s2","name":"Nobody","effective_status":"PAUSED","campaign_id":"c2","end_time":"2026-12-30T00:00:00+0000"}]}`))
	case "/v25.0/act_55/ads":
		_, _ = w.Write([]byte(`{"data":[{"id":"a1","name":"Video","effective_status":"DISAPPROVED","adset_id":"s1","campaign_id":"c1"}]}`))
	case "/v25.0/act_55/insights":
		var rng map[string]string
		if err := json.Unmarshal([]byte(q.Get("time_range")), &rng); err != nil || rng["since"] != "2026-12-01" || rng["until"] != "2026-12-20" {
			a.t.Errorf("time_range = %q", q.Get("time_range"))
		}
		switch q.Get("level") {
		case "campaign":
			_, _ = w.Write([]byte(`{"data":[{"campaign_id":"c1","spend":"123.45","reach":"900","impressions":"1500","clicks":"40",` +
				`"actions":[{"action_type":"link_click","value":"40"},{"action_type":"purchase","value":"9"},{"action_type":"omni_purchase","value":"3"}],` +
				`"action_values":[{"action_type":"omni_purchase","value":"300.10"},{"action_type":"purchase","value":"999"}],` +
				`"cost_per_action_type":[{"action_type":"omni_purchase","value":"41.15"}]}]}`))
		case "adset":
			_, _ = w.Write([]byte(`{"data":[{"adset_id":"s1","spend":"100.00","reach":"500","impressions":"1000","clicks":"30",` +
				`"actions":[{"action_type":"purchase","value":"4"}],"action_values":[{"action_type":"purchase","value":"80"}]}]}`))
		case "ad":
			_, _ = w.Write([]byte(`{"data":[{"ad_id":"a1","spend":"0.29","reach":"5","impressions":"10","clicks":"1"}]}`))
		default:
			a.t.Errorf("level = %q", q.Get("level"))
		}
	default:
		w.WriteHeader(404)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestFetchAdsAndBuildReport(t *testing.T) {
	stub := &adsStub{t: t}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	c := NewClient(srv.URL, "v25.0", "app", "secret-value", srv.Client())
	data, err := c.FetchAds(context.Background(), "tok", "55", "2026-12-01", "2026-12-20")
	if err != nil {
		t.Fatal(err)
	}
	if stub.badAuth {
		t.Fatal("a request went without the Authorization header")
	}
	for _, u := range stub.requests {
		if strings.Contains(u, "tok") || strings.Contains(u, "secret-value") {
			t.Fatalf("a secret reached the URL: %s", u)
		}
	}
	if len(data.Campaigns) != 2 || data.Truncated {
		t.Fatalf("pagination: %d campaigns, truncated=%v", len(data.Campaigns), data.Truncated)
	}
	for _, u := range stub.requests {
		if strings.Contains(u, "/campaigns") && !strings.Contains(u, "objective") {
			t.Fatalf("campaign fields: %s", u)
		}
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	rep := BuildAdsReport(data, Asset{MetaID: "act_55", Name: "Ads", Currency: "EUR", Timezone: "Europe/Prague"},
		AdsPeriod{Since: "2026-12-01", Until: "2026-12-20", Days: 20}, now)
	if rep.Totals.SpendMinor != 12345 || rep.Totals.Impressions != 1500 || rep.Totals.Clicks != 40 ||
		rep.Totals.MetaPurchases != 3 || rep.Totals.MetaPurchaseValueMinor != 30010 {
		t.Fatalf("totals: %+v", rep.Totals)
	}
	if len(rep.Campaigns) != 2 || rep.Campaigns[0].ID != "c1" {
		t.Fatalf("campaigns (biggest spender first): %+v", rep.Campaigns)
	}
	c1, c2 := rep.Campaigns[0], rep.Campaigns[1]
	if c1.Status != "running" || c1.Objective != "sales_site" || c1.ObjectiveRaw != "OUTCOME_SALES" ||
		c1.StartDate == nil || *c1.StartDate != "2026-12-01" || c1.EndDate != nil ||
		c1.DailyBudgetMinor == nil || *c1.DailyBudgetMinor != 5000 || c1.LifetimeBudgetMinor != nil {
		t.Fatalf("c1: %+v", c1)
	}
	// omni_purchase wins over purchase; cost comes from cost_per_action_type.
	if c1.MetaPurchases != 3 || c1.MetaPurchaseValueMinor != 30010 || c1.CostPerPurchaseMinor == nil || *c1.CostPerPurchaseMinor != 4115 || c1.Reach != 900 {
		t.Fatalf("c1 metrics: %+v", c1.AdMetrics)
	}
	// No campaign budget and no ad set budget: an active campaign is no_budget.
	if c2.Status != "no_budget" || c2.Objective != "traffic" || c2.DailyBudgetMinor != nil || c2.CostPerPurchaseMinor != nil || c2.SpendMinor != 0 {
		t.Fatalf("c2: %+v", c2)
	}
	if len(c1.Adsets) != 1 || len(c2.Adsets) != 1 {
		t.Fatalf("ad sets: %+v", rep.Campaigns)
	}
	s1 := c1.Adsets[0]
	// purchase only: counted; cost = spend / purchases = 100.00 / 4 = 25.00.
	if s1.Status != "running" || s1.SpendMinor != 10000 || s1.MetaPurchases != 4 || s1.MetaPurchaseValueMinor != 8000 ||
		s1.CostPerPurchaseMinor == nil || *s1.CostPerPurchaseMinor != 2500 || len(s1.Ads) != 1 {
		t.Fatalf("s1: %+v", s1)
	}
	if c2.Adsets[0].Status != "paused" {
		t.Fatalf("s2 status: %+v", c2.Adsets[0])
	}
	ad := s1.Ads[0]
	if ad.Status != "rejected" || ad.StatusRaw != "DISAPPROVED" || ad.SpendMinor != 29 || ad.CostPerPurchaseMinor != nil {
		t.Fatalf("ad: %+v", ad)
	}
	b, _ := json.Marshal(rep)
	for _, want := range []string{`"spend_minor":12345`, `"cost_per_purchase_minor":null`, `"end_date":null`, `"adsets":[`, `"ad_account":{`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("json lacks %s", want)
		}
	}
}

func TestFetchAds_ErrorHasNoMetaText(t *testing.T) {
	stub := &adsStub{t: t, failCode: 190}
	srv := httptest.NewServer(stub)
	defer srv.Close()
	c := NewClient(srv.URL, "v25.0", "app", "secret-value", srv.Client())
	_, err := c.FetchAds(context.Background(), "tok", "act_55", "2026-12-01", "2026-12-20")
	if err == nil || !IsTokenInvalid(err) {
		t.Fatalf("want a 190 error, got %v", err)
	}
	if strings.Contains(err.Error(), "Meta secret words") || strings.Contains(err.Error(), "tok") {
		t.Fatalf("Meta text or token in the error: %v", err)
	}
}

func TestAdObjects_TruncatesAtLimit(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"data":[`)
	for i := 0; i < 5; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"id":"c` + itoa(i) + `","name":"n"}`)
	}
	sb.WriteString(`]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(sb.String())) }))
	defer srv.Close()
	c := NewClient(srv.URL, "v25.0", "a", "s", srv.Client())
	got, trunc, err := c.AdObjects(context.Background(), "tok", "act_1", "campaigns", 3)
	if err != nil || len(got) != 3 || !trunc {
		t.Fatalf("got %d truncated=%v err=%v", len(got), trunc, err)
	}
	got, trunc, err = c.AdObjects(context.Background(), "tok", "act_1", "campaigns", 5)
	if err != nil || len(got) != 5 || trunc {
		t.Fatalf("got %d truncated=%v err=%v", len(got), trunc, err)
	}
}
