package hmetaconnect

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
)

// HandleAds reads the selected ad account live with the connection token
// (GET .../integrations/meta/ads?days=7|14|30|90): campaigns, ad sets, ads
// and their insights. Nothing is stored. Like the page preview it writes only
// when Meta answers 190: the connection then moves to error.
func (h *Handler) HandleAds(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusServiceUnavailable, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || (n != 7 && n != 14 && n != 30 && n != 90) {
			writeErr(w, r, http.StatusBadRequest, "meta.invalid_days", "days must be 7, 14, 30 or 90")
			return
		}
		days = n
	}
	ctx := r.Context()
	conn, assets, err := metaconnect.Load(ctx, h.pool, orgID)
	if errors.Is(err, metaconnect.ErrNotConnected) {
		writeErr(w, r, http.StatusNotFound, "meta.not_connected", "the organization has no Meta connection")
		return
	}
	if err != nil {
		h.unavailable(w, r)
		return
	}
	sealed, _, err := metaconnect.SealedToken(ctx, h.pool, orgID)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	if conn.Status != metaconnect.StatusActive || sealed == "" {
		writeErr(w, r, http.StatusConflict, "meta.not_active", "the Meta connection is not active, connect again")
		return
	}
	hasAdsRead := false
	for _, s := range conn.Scopes {
		if s == "ads_read" {
			hasAdsRead = true
		}
	}
	if !hasAdsRead {
		writeErr(w, r, http.StatusConflict, "meta.ads_read_missing", "the connection does not allow reading ads, connect again and allow ads_read")
		return
	}
	var acct *metaconnect.Asset
	for i := range assets {
		if assets[i].Kind == metaconnect.KindAdAccount && assets[i].Selected && !assets[i].Hidden {
			acct = &assets[i].Asset
			break
		}
	}
	if acct == nil {
		writeErr(w, r, http.StatusNotFound, "meta.no_ad_account", "no Meta ad account is selected")
		return
	}
	actID, err := metaconnect.NormalizeAdAccountID(acct.MetaID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "meta.no_ad_account", "no Meta ad account is selected")
		return
	}
	tok, err := metaconnect.OpenToken(h.box, orgID, sealed)
	if err != nil {
		h.logger.Error("metaconnect: stored token does not open for the ads report", "org_id", orgID.String())
		h.unavailable(w, r)
		return
	}
	now := h.now()
	period := metaconnect.AdsPeriodFor(now, acct.Timezone, days)
	gctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	data, err := h.graph.FetchAds(gctx, tok, actID, period.Since, period.Until)
	if err != nil {
		reason := metaconnect.ErrorCode(err)
		h.logger.Warn("metaconnect: ads report failed", "org_id", orgID.String(), "reason", reason)
		if metaconnect.IsTokenInvalid(err) {
			h.markTokenInvalid(context.WithoutCancel(ctx), orgID, reason)
		}
		writeErr(w, r, http.StatusBadGateway, "meta.graph_error", "Meta did not show the ads, try again later")
		return
	}
	acct.MetaID = actID
	w.Header().Set("Cache-Control", "no-store")
	rep := metaconnect.BuildAdsReport(data, *acct, period, now)
	groups, err := metaconnect.QueryOrderGroups(ctx, h.pool, orgID, period.Since, period.Until)
	if err != nil {
		h.logger.Error("metaconnect: own sales for the ads report failed", "org_id", orgID.String())
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, metaconnect.Reconcile(rep, groups))
}
