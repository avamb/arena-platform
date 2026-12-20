//go:build integration

package hmetaconnect

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestMetaAds_LiveDB: the owner reads the ads of the selected ad account
// live. Nothing is written, the answer is no-store, a missing ads_read, no
// connection, no selected account and a bad days value are refused before
// Graph is called, a Graph error answers 502 without Meta's text, and only a
// 190 moves the connection to error.
func TestMetaAds_LiveDB(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if w := e.login(e.ownerA, e.orgA, "code-1"); w.Code != 200 {
		t.Fatalf("connect: %d %s", w.Code, w.Body.String())
	}
	ads := func(target string, user, org uuid.UUID) *httptestResp {
		w := e.call(http.MethodGet, target, "", user, org, e.h.HandleAds)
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

	// The stub grants no ads_read (only ads_management): refused, Graph untouched.
	reads := e.graph.adsReads
	if r := ads("/ads", e.ownerA, e.orgA); r.Code != 409 || !strings.Contains(r.Body, "meta.ads_read_missing") || e.graph.adsReads != reads {
		t.Fatalf("no ads_read: %d %s", r.Code, r.Body)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE org_meta_connections SET scopes = ARRAY['ads_read','ads_management'] WHERE org_id = $1`, e.orgA); err != nil {
		t.Fatal(err)
	}

	before := snapshot()
	r := ads("/ads?days=7", e.ownerA, e.orgA)
	if r.Code != 200 || r.Cache != "no-store" {
		t.Fatalf("ads: %d cache=%q %s", r.Code, r.Cache, r.Body)
	}
	var got struct {
		AdAccount struct {
			MetaID   string `json:"meta_id"`
			Currency string `json:"currency"`
		} `json:"ad_account"`
		Period struct {
			Days int `json:"days"`
		} `json:"period"`
		Totals struct {
			SpendMinor    int64 `json:"spend_minor"`
			MetaPurchases int64 `json:"meta_purchases"`
		} `json:"totals"`
		Campaigns []struct {
			ID         string `json:"id"`
			Status     string `json:"status"`
			Objective  string `json:"objective"`
			SpendMinor int64  `json:"spend_minor"`
			Adsets     []struct {
				Ads []struct {
					ID string `json:"id"`
				} `json:"ads"`
			} `json:"adsets"`
		} `json:"campaigns"`
	}
	if err := json.Unmarshal([]byte(r.Body), &got); err != nil {
		t.Fatal(err)
	}
	if got.AdAccount.MetaID != "act_77" || got.AdAccount.Currency != "ILS" || got.Period.Days != 7 ||
		got.Totals.SpendMinor != 1250 || got.Totals.MetaPurchases != 2 || len(got.Campaigns) != 1 ||
		got.Campaigns[0].Status != "running" || got.Campaigns[0].Objective != "sales_site" || got.Campaigns[0].SpendMinor != 1250 ||
		len(got.Campaigns[0].Adsets) != 1 || len(got.Campaigns[0].Adsets[0].Ads) != 1 || strings.Contains(r.Body, itToken) {
		t.Fatalf("ads answer: %s", r.Body)
	}
	if after := snapshot(); after != before {
		t.Fatalf("the ads report wrote to the database:\n%s\n%s", before, after)
	}

	// days: default 30, anything else but 7/14/30/90 is a 400 before Graph.
	if r := ads("/ads", e.ownerA, e.orgA); r.Code != 200 || !strings.Contains(r.Body, `"days":30`) {
		t.Fatalf("default days: %d %s", r.Code, r.Body)
	}
	reads = e.graph.adsReads
	if r := ads("/ads?days=5", e.ownerA, e.orgA); r.Code != 400 || !strings.Contains(r.Body, "meta.invalid_days") || e.graph.adsReads != reads {
		t.Fatalf("bad days: %d %s", r.Code, r.Body)
	}

	// Another organization without a connection.
	if r := ads("/ads", e.ownerB, e.orgB); r.Code != 404 || !strings.Contains(r.Body, "meta.not_connected") {
		t.Fatalf("no connection: %d %s", r.Code, r.Body)
	}

	// No ad account selected.
	if _, err := e.pool.Exec(ctx, `UPDATE org_meta_assets SET selected = false WHERE org_id = $1 AND kind = 'ad_account'`, e.orgA); err != nil {
		t.Fatal(err)
	}
	reads = e.graph.adsReads
	if r := ads("/ads", e.ownerA, e.orgA); r.Code != 404 || !strings.Contains(r.Body, "meta.no_ad_account") || e.graph.adsReads != reads {
		t.Fatalf("no ad account: %d %s", r.Code, r.Body)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE org_meta_assets SET selected = true WHERE org_id = $1 AND kind = 'ad_account' AND meta_id = 'act_77'`, e.orgA); err != nil {
		t.Fatal(err)
	}

	// A Graph error that is not 190: 502, no Meta text, nothing written.
	before = snapshot()
	e.graph.mu.Lock()
	e.graph.adsFail = 10
	e.graph.mu.Unlock()
	if r := ads("/ads", e.ownerA, e.orgA); r.Code != 502 || !strings.Contains(r.Body, "meta.graph_error") || strings.Contains(r.Body, "Meta secret words") {
		t.Fatalf("graph error: %d %s", r.Code, r.Body)
	}
	if after := snapshot(); after != before {
		t.Fatalf("a failed report wrote to the database:\n%s\n%s", before, after)
	}

	// 190: the connection moves to error and the token is wiped.
	e.graph.mu.Lock()
	e.graph.adsFail = 190
	e.graph.mu.Unlock()
	if r := ads("/ads", e.ownerA, e.orgA); r.Code != 502 || !strings.Contains(r.Body, "meta.graph_error") {
		t.Fatalf("190: %d %s", r.Code, r.Body)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM worker_jobs WHERE payload->>'user_id' = ANY($1)`, []string{e.ownerA.String(), e.mgrA.String()})
	})
	var status string
	var hasToken bool
	if err := e.pool.QueryRow(ctx, `SELECT status, access_token_enc IS NOT NULL FROM org_meta_connections WHERE org_id = $1`, e.orgA).Scan(&status, &hasToken); err != nil ||
		status != "error" || hasToken {
		t.Fatalf("after 190: %s token=%v %v", status, hasToken, err)
	}
	if r := ads("/ads", e.ownerA, e.orgA); r.Code != 409 || !strings.Contains(r.Body, "meta.not_active") {
		t.Fatalf("error connection: %d %s", r.Code, r.Body)
	}
}

type httptestResp struct {
	Code  int
	Body  string
	Cache string
}
