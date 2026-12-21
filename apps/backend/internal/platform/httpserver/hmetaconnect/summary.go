package hmetaconnect

import (
	"context"
	"net/http"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

// HandleAdsSummary is the weekly summary of the selected ad account
// (GET .../integrations/meta/ads/summary): the last seven days ending
// yesterday against the seven before them, our own sales beside Meta's, and
// structured findings. Read only, nothing is stored; a 190 from Meta moves the
// connection to error, like the full report.
func (h *Handler) HandleAdsSummary(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusServiceUnavailable, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	ctx := r.Context()
	acc, ok := h.openAdsAccess(w, r, orgID)
	if !ok {
		return
	}
	now := h.now()
	cur, prev := metaconnect.SummaryPeriods(now, acc.acct.Timezone)
	gctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	data, prevIns, err := h.graph.FetchSummaryData(gctx, acc.token, acc.actID, cur, prev)
	if err != nil {
		h.adsGraphFailed(w, r, orgID, err)
		return
	}
	acc.acct.MetaID = acc.actID
	h.rememberCampaignNames(ctx, orgID, data.Campaigns)
	w.Header().Set("Cache-Control", "no-store")
	groups, err := metaconnect.QueryOrderGroups(ctx, h.pool, orgID, cur.Since, cur.Until, acc.acct.Timezone)
	if err != nil {
		h.logger.Error("metaconnect: own sales for the ads summary failed", "org_id", orgID.String())
		h.unavailable(w, r)
		return
	}
	current := metaconnect.Reconcile(metaconnect.BuildAdsReport(data, *acc.acct, cur, now), groups)
	previous := metaconnect.PreviousReport(data, prevIns, *acc.acct, prev, now)
	httputil.WriteJSON(w, http.StatusOK, metaconnect.BuildSummary(current, previous, groups))
}
