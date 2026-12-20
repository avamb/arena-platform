//go:build integration

package hmetaconnect

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestMetaAdsSummary_LiveDB: the weekly summary reads two weeks live, writes
// nothing, is no-store, and refuses the same cases the full report refuses
// before Graph is called.
func TestMetaAdsSummary_LiveDB(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if w := e.login(e.ownerA, e.orgA, "code-1"); w.Code != 200 {
		t.Fatalf("connect: %d %s", w.Code, w.Body.String())
	}
	get := func(userIsA bool) *httptestResp {
		user, org := e.ownerA, e.orgA
		if !userIsA {
			user, org = e.ownerB, e.orgB
		}
		w := e.call(http.MethodGet, "/ads/summary", "", user, org, e.h.HandleAdsSummary)
		return &httptestResp{Code: w.Code, Body: w.Body.String(), Cache: w.Header().Get("Cache-Control")}
	}
	snapshot := func() string {
		t.Helper()
		var s string
		if err := e.pool.QueryRow(ctx, `
			SELECT c.status || '|' || COALESCE(c.last_error, '') || '|' || c.updated_at::text || '|' || COALESCE(c.checked_at::text, '') || '|' ||
			       (SELECT count(*) FROM audit_events WHERE resource_id = $2)::text
			  FROM org_meta_connections c WHERE c.org_id = $1`, e.orgA, e.orgA.String()).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	// No ads_read yet: refused, Graph untouched.
	reads := e.graph.adsReads
	if r := get(true); r.Code != 409 || !strings.Contains(r.Body, "meta.ads_read_missing") || e.graph.adsReads != reads {
		t.Fatalf("no ads_read: %d %s", r.Code, r.Body)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE org_meta_connections SET scopes = ARRAY['ads_read','ads_management'] WHERE org_id = $1`, e.orgA); err != nil {
		t.Fatal(err)
	}

	before := snapshot()
	r := get(true)
	if r.Code != 200 || r.Cache != "no-store" {
		t.Fatalf("summary: %d cache=%q %s", r.Code, r.Cache, r.Body)
	}
	var got struct {
		Period struct {
			Since, Until string
			Days         int
		} `json:"period"`
		PreviousPeriod struct {
			Since, Until string
			Days         int
		} `json:"previous_period"`
		AdAccount struct {
			MetaID string `json:"meta_id"`
		} `json:"ad_account"`
		Totals struct {
			SpendMinor          int64             `json:"spend_minor"`
			MetaPurchases       int64             `json:"meta_purchases"`
			OurOrdersByCurrency []json.RawMessage `json:"our_orders_by_currency"`
			RunningCampaigns    int64             `json:"running_campaigns"`
		} `json:"totals"`
		PreviousTotals struct {
			SpendMinor    int64 `json:"spend_minor"`
			MetaPurchases int64 `json:"meta_purchases"`
		} `json:"previous_totals"`
		TopCampaigns []struct {
			ID   string            `json:"id"`
			Ours []json.RawMessage `json:"ours"`
		} `json:"top_campaigns"`
		Findings []struct {
			Code       string           `json:"code"`
			Severity   string           `json:"severity"`
			CampaignID string           `json:"campaign_id"`
			Values     map[string]int64 `json:"values"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(r.Body), &got); err != nil {
		t.Fatal(err)
	}
	if got.AdAccount.MetaID != "act_77" || got.Period.Days != 7 || got.PreviousPeriod.Days != 7 || got.Period.Since <= got.PreviousPeriod.Until ||
		got.Totals.SpendMinor != 1250 || got.Totals.MetaPurchases != 2 || got.Totals.RunningCampaigns != 1 || got.Totals.OurOrdersByCurrency == nil ||
		got.PreviousTotals.SpendMinor != 1250 || got.PreviousTotals.MetaPurchases != 2 ||
		len(got.TopCampaigns) != 1 || got.TopCampaigns[0].ID != "c1" || got.TopCampaigns[0].Ours == nil || strings.Contains(r.Body, itToken) {
		t.Fatalf("summary answer: %s", r.Body)
	}
	// The campaign spent and we sold nothing in these days: the only finding,
	// an alert (it is the whole spend).
	if len(got.Findings) != 1 || got.Findings[0].Code != "spend_no_sales" || got.Findings[0].Severity != "alert" ||
		got.Findings[0].CampaignID != "c1" || got.Findings[0].Values["spend_minor"] != 1250 {
		t.Fatalf("findings: %s", r.Body)
	}
	if after := snapshot(); after != before {
		t.Fatalf("the summary wrote to the database:\n%s\n%s", before, after)
	}

	// Another organization without a connection.
	if r := get(false); r.Code != 404 || !strings.Contains(r.Body, "meta.not_connected") {
		t.Fatalf("no connection: %d %s", r.Code, r.Body)
	}

	// A Graph error that is not 190: 502 without Meta's text, nothing written.
	before = snapshot()
	e.graph.mu.Lock()
	e.graph.adsFail = 10
	e.graph.mu.Unlock()
	if r := get(true); r.Code != 502 || !strings.Contains(r.Body, "meta.graph_error") || strings.Contains(r.Body, "Meta secret words") {
		t.Fatalf("graph error: %d %s", r.Code, r.Body)
	}
	if after := snapshot(); after != before {
		t.Fatalf("a failed summary wrote to the database:\n%s\n%s", before, after)
	}

	// 190: the connection moves to error.
	e.graph.mu.Lock()
	e.graph.adsFail = 190
	e.graph.mu.Unlock()
	if r := get(true); r.Code != 502 {
		t.Fatalf("190: %d %s", r.Code, r.Body)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE payload->>'user_id' = ANY($1)`, []string{e.ownerA.String(), e.mgrA.String()})
	})
	var status string
	if err := e.pool.QueryRow(ctx, `SELECT status FROM org_meta_connections WHERE org_id = $1`, e.orgA).Scan(&status); err != nil || status != "error" {
		t.Fatalf("after 190: %s %v", status, err)
	}
}
