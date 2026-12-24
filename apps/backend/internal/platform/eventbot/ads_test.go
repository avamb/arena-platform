package eventbot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// adsStub answers the ads routes and records what it was asked.
type adsStub struct {
	mu      sync.Mutex
	report  openapi.MetaAdsReport
	summary openapi.MetaAdsSummary
	meta    string // body of the Meta integration
	status  int
	code    string
	asked   []string
}

func (s *adsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, r.URL.RequestURI())
	w.Header().Set("Content-Type", "application/json")
	if s.status != 0 {
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, `{"error":{"code":"`+s.code+`"}}`)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/ads/summary"):
		_ = json.NewEncoder(w).Encode(s.summary)
	case strings.HasSuffix(r.URL.Path, "/ads"):
		_ = json.NewEncoder(w).Encode(s.report)
	case strings.HasSuffix(r.URL.Path, "/integrations/meta"):
		_, _ = io.WriteString(w, s.meta)
	default:
		http.NotFound(w, r)
	}
}

func adsTestBot(t *testing.T, s *adsStub) (*Bot, *feedStub) {
	t.Helper()
	b, tg := fnTestBot(t, &fnStub{})
	api := httptest.NewServer(s)
	t.Cleanup(api.Close)
	b.arena = NewArenaClient(api.URL, "", nil)
	b.eventCenterURL = "https://web.example.test"
	return b, tg
}

// adsBig is the largest answer the screens may get, with names that need
// escaping.
func adsBig() *adsStub {
	long := "<b>&" + strings.Repeat("Я", 300)
	day := "2026-11-01"
	budget := int64(123456789012)
	id := func(n int) string { return strconv.Itoa(120210000000000000 + n) }
	statuses := []string{"running", "paused", "new_status"}
	ours := []openapi.MetaAdsOurs{{Currency: "EUR", Orders: 1000000, RevenueMinor: budget}, {Currency: "CZK", Orders: 1, RevenueMinor: 1}}
	rep := openapi.MetaAdsReport{
		AdAccount: openapi.MetaAdsAccount{Name: long, Currency: "EUR"},
		Period:    openapi.MetaAdsPeriod{Since: day, Until: day},
		Truncated: true,
	}
	for i := 0; i < 200; i++ {
		c := openapi.MetaAdsCampaign{
			Id: id(i), Name: long, Status: statuses[i%3], Objective: "new_objective", StartDate: &day, EndDate: &day,
			DailyBudgetMinor: &budget, SpendMinor: budget, Reach: 1000000, MetaPurchases: 1000000, Ours: ours,
			Flags: append(slices.Clone(adsFlags), "new_flag"),
		}
		if i == 0 {
			for j := 0; j < 30; j++ {
				set := openapi.MetaAdsAdset{Id: id(1000 + j), Name: long, Status: "running", SpendMinor: budget}
				for k := 0; k < 40; k++ {
					set.Ads = append(set.Ads, openapi.MetaAdsAd{Id: id(2000 + k), Name: long, Status: "running", SpendMinor: budget})
				}
				c.Adsets = append(c.Adsets, set)
			}
		}
		rep.Campaigns = append(rep.Campaigns, c)
	}
	sum := openapi.MetaAdsSummary{
		AdAccount: rep.AdAccount, Period: rep.Period,
		Totals: openapi.MetaAdsSummaryTotals{SpendMinor: budget, OurOrdersByCurrency: []openapi.MetaAdsCurrencyTotal{{Currency: "EUR", Orders: 3, RevenueMinor: budget}}},
	}
	values := map[string]int64{"spend_minor": budget, "change_pct": -70, "previous_cpp_minor": 1, "current_cpp_minor": 2,
		"previous_meta_purchases": 3, "ours_orders": 4, "meta_purchases": 5, "share_pct": 50, "orders_untagged": 6, "orders_total": 12, "orders": 7, "campaigns": 8}
	for i := 0; i < 5; i++ {
		for _, code := range append(slices.Clone(adsFindings), "<new>") {
			sum.Findings = append(sum.Findings, openapi.MetaAdsFinding{Code: code, Severity: "alert", CampaignName: &long, AdName: &long, Values: values})
		}
	}
	return &adsStub{report: rep, summary: sum, meta: `{"enabled":true,"connection":{"status":"active"}}`}
}

// Every screen, walked from the hub by its own buttons.
func TestAds_EveryScreenFitsAndEscapes(t *testing.T) {
	s := adsBig()
	b, tg := adsTestBot(t, s)
	owner := fnIdentity(membershipRoleOwner)
	for _, loc := range SupportedLocales {
		owner.Link.Locale = loc
		seen := map[string]bool{}
		views := map[string]bool{}
		queue := []string{"h", "c:90:a:25", "c:7:n:1", "w:3", "k:30:r:1:000000000000"}
		for len(queue) > 0 {
			press := queue[0]
			queue = queue[1:]
			b.adsPress(context.Background(), 42, 10, owner, "jwt", press)
			text, data := lastCall(t, tg)
			views[press[:1]] = true
			if n := utf8.RuneCountInString(text); n > 4096 {
				t.Errorf("%s %s: %d characters", loc, press, n)
			}
			if strings.Contains(text, "<b>&Я") || strings.Contains(text, "<new>") || strings.Contains(text, "<no value>") || strings.Contains(text, "bot.mads.") {
				t.Errorf("%s %s: raw text:\n%s", loc, press, text)
			}
			if len(data) == 0 {
				t.Errorf("%s %s: no buttons", loc, press)
			}
			for _, d := range data {
				if len(d) > 64 {
					t.Errorf("%s: callback %q is %d bytes", press, d, len(d))
				}
				next, ok := strings.CutPrefix(d, adsPrefix+":")
				// One press of each shape is enough.
				p := strings.Split(next, ":")
				shape := p[0] + p[len(p)-1]
				if ok && !seen[shape] && len(seen) < 60 {
					seen[shape] = true
					queue = append(queue, next)
				}
			}
		}
		for _, v := range []string{"h", "w", "c", "k", "s", "a"} {
			if !views[v] {
				t.Errorf("%s: screen %q was not reached", loc, v)
			}
		}
	}
}

func TestAds_OnlyOwnerAndOperator(t *testing.T) {
	s := adsBig()
	b, tg := adsTestBot(t, s)
	ctx := context.Background()
	owner := fnIdentity(membershipRoleOwner)
	// The owner's read fills the memory; a manager still gets nothing from it.
	b.adsPress(ctx, 42, 10, owner, "jwt", "w:1")
	b.adsPress(ctx, 42, 10, owner, "jwt", "c:30:r:1")
	asked := len(s.asked)
	for _, role := range []string{membershipRoleManager, "agent"} {
		id := fnIdentity(role)
		id.Current.OrgID = owner.Current.OrgID
		for _, press := range []string{"h", "w:1", "c:30:r:1", "k:30:r:1:000000000000", "a:30:r:1:000000000000:000000001000:1"} {
			b.adsPress(ctx, 42, 10, id, "jwt", press)
			if text, _ := lastCall(t, tg); text != b.texts.T("en", "bot.ec.no_rights", nil) {
				t.Errorf("%s %s: %q", role, press, text)
			}
		}
		if row := b.adsHubRow(ctx, "en", id, "jwt"); row != nil {
			t.Errorf("%s has the button", role)
		}
	}
	if len(s.asked) != asked {
		t.Errorf("a refused role reached the API: %v", s.asked[asked:])
	}
	super := &Identity{Current: &Membership{OrgID: uuid.New(), Role: "agent"}, Superadmin: true}
	if b.adsHubRow(ctx, "en", owner, "jwt") == nil || b.adsHubRow(ctx, "en", super, "jwt") == nil {
		t.Error("the owner and the operator have the button")
	}
	for _, body := range []string{`{"enabled":false,"connection":{"status":"active"}}`, `{"enabled":true,"connection":null}`} {
		s.meta = body
		if row := b.adsHubRow(ctx, "en", owner, "jwt"); row != nil {
			t.Errorf("%s: the button shows", body)
		}
	}
}

func TestAds_PagingAsksMetaOnce(t *testing.T) {
	s := adsBig()
	b, _ := adsTestBot(t, s)
	owner := fnIdentity(membershipRoleOwner)
	for _, press := range []string{"c:30:r:1", "c:30:r:2", "c:30:a:1", "k:30:r:1:210000000000", "c:7:r:1", "w:1", "w:2"} {
		b.adsPress(context.Background(), 42, 10, owner, "jwt", press)
	}
	if len(s.asked) != 3 {
		t.Errorf("asked %v", s.asked)
	}
}

func TestAds_Errors(t *testing.T) {
	s := adsBig()
	b, tg := adsTestBot(t, s)
	owner := fnIdentity(membershipRoleOwner)
	super := &Identity{Current: &Membership{OrgID: uuid.New()}, Superadmin: true}
	for _, c := range []struct {
		status int
		code   string
		key    string
		link   bool
	}{
		{503, "meta.disabled", "bot.mads.unavailable", true},
		{404, "meta.not_connected", "bot.mads.unavailable", true},
		{409, "meta.not_active", "bot.mads.unavailable", true},
		{409, "meta.ads_read_missing", "bot.mads.unavailable", true},
		{404, "meta.no_ad_account", "bot.mads.unavailable", true},
		{502, "meta.graph_error", "bot.mads.graph_error", false},
		{403, "x", "bot.ec.no_rights", false},
	} {
		s.status, s.code = c.status, c.code
		for _, id := range []*Identity{owner, super} {
			b.adsPress(context.Background(), 42, 10, id, "jwt", "w:1")
			text, _ := lastCall(t, tg)
			if text != b.texts.T("en", c.key, nil) {
				t.Errorf("%s: %q", c.code, text)
			}
			var markup string
			for _, call := range tg.all() {
				if call.text == text {
					markup = call.markup
				}
			}
			link := strings.Contains(markup, "/ads/meta")
			if link != (c.link && !id.Superadmin) {
				t.Errorf("%s, superadmin %v: link %v", c.code, id.Superadmin, link)
			}
		}
	}
}

func TestAds_FilterAndRoasAsOnTheWeb(t *testing.T) {
	list := []openapi.MetaAdsCampaign{
		{Id: "1", Status: "running", Adsets: []openapi.MetaAdsAdset{
			{Status: "paused", Ads: []openapi.MetaAdsAd{{Status: "paused"}, {Status: "running"}}},
			{Status: "paused"},
		}},
		{Id: "2", Status: "paused", Adsets: []openapi.MetaAdsAdset{{Status: "running"}}},
	}
	got := filterCampaigns(list, adsRunning)
	if len(got) != 1 || len(got[0].Adsets) != 1 || len(got[0].Adsets[0].Ads) != 1 {
		t.Errorf("running = %+v", got)
	}
	if n := filterCampaigns(list, adsNotRunning); len(n) != 1 || n[0].Id != "2" || len(n[0].Adsets) != 0 {
		t.Errorf("not running = %+v", n)
	}
	c := openapi.MetaAdsCampaign{SpendMinor: 300, Ours: []openapi.MetaAdsOurs{{Currency: "EUR", RevenueMinor: 1000}}}
	if kind, v := roasOf(c, "EUR"); kind != roasValue || v != 3.33 || adsNumber(v, "ru") != "3,33" {
		t.Errorf("roas = %v %v", kind, v)
	}
	if kind, _ := roasOf(c, "USD"); kind != roasDiffers {
		t.Errorf("other currency = %v", kind)
	}
	c.SpendMinor = 0
	if kind, _ := roasOf(c, "EUR"); kind != roasNone {
		t.Errorf("no spend = %v", kind)
	}
}
