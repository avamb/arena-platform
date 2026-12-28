package metaconnect

import (
	"reflect"
	"testing"
	"time"
)

func TestPeriodBounds_AdAccountZone(t *testing.T) {
	from, to, err := PeriodBounds("2026-12-21", "2026-12-21", "Asia/Jerusalem")
	if err != nil {
		t.Fatal(err)
	}
	paid := time.Date(2026, 12, 21, 1, 30, 0, 0, time.FixedZone("IST", 2*3600)) // 23:30 UTC on the 20th
	if paid.Before(from) || !paid.Before(to) {
		t.Fatalf("21.12 01:30 Jerusalem must fall in 21.12: [%v, %v)", from, to)
	}
	if to.Sub(from) != 24*time.Hour {
		t.Fatalf("one day expected: %v", to.Sub(from))
	}
	// The same instant is on the 20th for UTC bounds.
	uf, ut, _ := PeriodBounds("2026-12-21", "2026-12-21", "")
	if !paid.Before(uf) || paid.Before(ut) && !paid.Before(uf) {
		t.Fatalf("UTC bounds should exclude it: [%v, %v)", uf, ut)
	}
	// Invalid zone falls back to UTC.
	bf, _, _ := PeriodBounds("2026-12-21", "2026-12-21", "Not/AZone")
	if !bf.Equal(uf) {
		t.Fatalf("bad zone should mean UTC: %v vs %v", bf, uf)
	}
}

func TestReconcile_NameMatchNeedsMetaSource(t *testing.T) {
	rep := AdsReport{
		AdAccount: AdAccountInfo{Currency: "EUR"},
		Campaigns: []AdCampaignItem{camp("111", "Spring Show", 0, 0)},
	}
	groups := []OrderGroup{
		{Source: "google", Campaign: "Spring Show", Currency: "EUR", Orders: 4, RevenueMinor: 400},
		{Source: "", Campaign: "spring show", Currency: "EUR", Orders: 1, RevenueMinor: 100},
		{Source: "google", Campaign: "111", Currency: "EUR", Orders: 2, RevenueMinor: 200}, // id still matches
	}
	got := Reconcile(rep, groups).Campaigns[0].Ours
	want := []OursCurrency{{Currency: "EUR", Orders: 3, RevenueMinor: 300, MatchByID: 2, MatchByName: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ours: %+v", got)
	}
}

func camp(id, name string, spend, purchases int64) AdCampaignItem {
	return AdCampaignItem{ID: id, Name: name, AdMetrics: AdMetrics{SpendMinor: spend, MetaPurchases: purchases}}
}

func hasFlag(c AdCampaignItem, f string) bool {
	for _, x := range c.Flags {
		if x == f {
			return true
		}
	}
	return false
}

func TestReconcile_MatchByIDAndName(t *testing.T) {
	rep := AdsReport{
		AdAccount: AdAccountInfo{Currency: "EUR"},
		Campaigns: []AdCampaignItem{camp("111", "Spring Show", 5000, 10), camp("222", "Dup", 0, 0), camp("333", "dup", 0, 0)},
	}
	groups := []OrderGroup{
		{Source: "facebook", Campaign: "111", Currency: "eur", Orders: 6, RevenueMinor: 6000},
		{Source: "instagram", Campaign: "  spring show ", Currency: "EUR", Orders: 3, RevenueMinor: 2500},
		{Source: "fb", Campaign: "dup", Currency: "EUR", Orders: 2, RevenueMinor: 200}, // ambiguous name
		{Source: "fb", Campaign: "", Currency: "CZK", Orders: 4, RevenueMinor: 40000},
		{Source: "google", Campaign: "other", Currency: "EUR", Orders: 5, RevenueMinor: 500}, // tagged, not Meta
		{Source: "", Campaign: "", Currency: "EUR", Orders: 7, RevenueMinor: 700},
	}
	got := Reconcile(rep, groups)
	c := got.Campaigns[0]
	want := []OursCurrency{{Currency: "EUR", Orders: 9, RevenueMinor: 8500, MatchByID: 6, MatchByName: 3}}
	if !reflect.DeepEqual(c.Ours, want) {
		t.Fatalf("ours: %+v", c.Ours)
	}
	if len(c.Flags) != 0 { // 10 vs 9
		t.Fatalf("flags: %v", c.Flags)
	}
	r := got.Reconciliation
	if r.OrdersTotal != 27 || r.OrdersTagged != 20 || r.OrdersUntagged != 7 {
		t.Fatalf("counts: %+v", r)
	}
	if r.UnmatchedMeta.Orders != 6 || len(r.UnmatchedMeta.ByCurrency) != 2 ||
		r.UnmatchedMeta.ByCurrency[0] != (CurrencyTotal{Currency: "CZK", Orders: 4, RevenueMinor: 40000}) ||
		r.UnmatchedMeta.ByCurrency[1] != (CurrencyTotal{Currency: "EUR", Orders: 2, RevenueMinor: 200}) {
		t.Fatalf("unmatched: %+v", r.UnmatchedMeta)
	}
	if got.Campaigns[1].Ours == nil || len(got.Campaigns[1].Ours) != 0 || got.Campaigns[1].Flags == nil {
		t.Fatalf("empty campaign must carry empty lists: %+v", got.Campaigns[1])
	}
	if rep.Campaigns[0].Ours != nil {
		t.Fatal("input report was mutated")
	}
}

func TestReconcile_Flags(t *testing.T) {
	rep := AdsReport{
		AdAccount: AdAccountInfo{Currency: "EUR"},
		Campaigns: []AdCampaignItem{
			camp("1", "a", 100, 20), // ours 10 -> mismatch (diff 10 > max(2, 5))
			camp("2", "b", 100, 0),  // spend, no sales, no Meta
			camp("3", "c", 0, 5),    // Meta says 5, ours 0
			camp("4", "d", 0, 0),    // ours only
			camp("5", "e", 100, 10), // USD sales on EUR account
			camp("6", "f", 100, 3),  // ours 1: diff 2 not > 2
		},
	}
	groups := []OrderGroup{
		{Source: "fb", Campaign: "1", Currency: "EUR", Orders: 10, RevenueMinor: 1},
		{Source: "fb", Campaign: "4", Currency: "EUR", Orders: 1, RevenueMinor: 1},
		{Source: "fb", Campaign: "5", Currency: "USD", Orders: 10, RevenueMinor: 1},
		{Source: "fb", Campaign: "6", Currency: "EUR", Orders: 1, RevenueMinor: 1},
	}
	got := Reconcile(rep, groups).Campaigns
	cases := []struct {
		i    int
		flag string
		want bool
	}{
		{0, FlagPurchasesMismatch, true},
		{1, FlagSpendNoSales, true},
		{2, FlagMetaNoOurs, true},
		{2, FlagSpendNoSales, false},
		{3, FlagOursNoMeta, true},
		{3, FlagSpendNoSales, false},
		{4, FlagCurrencyDiffers, true},
		{4, FlagPurchasesMismatch, false},
		{5, FlagPurchasesMismatch, false},
	}
	for _, c := range cases {
		if hasFlag(got[c.i], c.flag) != c.want {
			t.Errorf("campaign %d flag %s want %v, flags %v", c.i, c.flag, c.want, got[c.i].Flags)
		}
	}
}

// Goods money with no order of its own is a sale for the "nothing sold"
// flags and finding, and only for them.
func TestReconcile_GoodsMoneyWithoutOrderIsASale(t *testing.T) {
	rep := AdsReport{
		AdAccount: AdAccountInfo{Currency: "EUR"},
		Campaigns: []AdCampaignItem{camp("1", "a", 100, 0), camp("2", "b", 100, 5)},
	}
	got := Reconcile(rep, []OrderGroup{
		{Source: "fb", Campaign: "1", Currency: "EUR", RevenueMinor: 800},
		{Source: "fb", Campaign: "2", Currency: "EUR", RevenueMinor: 800},
	})
	for _, c := range got.Campaigns {
		for _, f := range []string{FlagSpendNoSales, FlagMetaNoOurs, FlagOursNoMeta, FlagPurchasesMismatch} {
			if hasFlag(c, f) {
				t.Errorf("campaign %s raised %s: %v", c.ID, f, c.Flags)
			}
		}
	}
	for _, f := range BuildFindings(got, AdsReport{}, got.Reconciliation) {
		if f.Code == FindingSpendNoSales {
			t.Errorf("finding %+v", f)
		}
	}
}

func TestIsMetaSource(t *testing.T) {
	for _, s := range []string{"Facebook", " IG ", "meta", "an", "instagram_ads"} {
		if !IsMetaSource(s) {
			t.Errorf("%q should be Meta", s)
		}
	}
	for _, s := range []string{"", "google", "newsletter"} {
		if IsMetaSource(s) {
			t.Errorf("%q should not be Meta", s)
		}
	}
}
