package hmetaconnect

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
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
	acc, ok := h.openAdsAccess(w, r, orgID)
	if !ok {
		return
	}
	tok, actID, acct := acc.token, acc.actID, acc.acct
	now := h.now()
	period := metaconnect.AdsPeriodFor(now, acct.Timezone, days)
	gctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	data, err := h.graph.FetchAds(gctx, tok, actID, period.Since, period.Until)
	if err != nil {
		h.adsGraphFailed(w, r, orgID, err)
		return
	}
	acct.MetaID = actID
	h.rememberCampaignNames(ctx, orgID, data.Campaigns)
	w.Header().Set("Cache-Control", "no-store")
	rep := metaconnect.BuildAdsReport(data, *acct, period, now)
	groups, err := metaconnect.QueryOrderGroups(ctx, h.pool, orgID, period.Since, period.Until, acct.Timezone)
	if err != nil {
		h.logger.Error("metaconnect: own sales for the ads report failed", "org_id", orgID.String())
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, metaconnect.Reconcile(rep, groups))
}

// adsAccess is what an ads route needs after the connection checks: the opened
// token, the normalized ad account id and the selected ad account.
type adsAccess struct {
	token string
	actID string
	acct  *metaconnect.Asset
}

// openAdsAccess runs the checks both ads routes share (connection exists and is
// active, ads_read granted, an ad account selected, token opens) and answers
// the error itself; ok is false then.
func (h *Handler) openAdsAccess(w http.ResponseWriter, r *http.Request, orgID uuid.UUID) (adsAccess, bool) {
	ctx := r.Context()
	conn, assets, err := metaconnect.Load(ctx, h.pool, orgID)
	if errors.Is(err, metaconnect.ErrNotConnected) {
		writeErr(w, r, http.StatusNotFound, "meta.not_connected", "the organization has no Meta connection")
		return adsAccess{}, false
	}
	if err != nil {
		h.unavailable(w, r)
		return adsAccess{}, false
	}
	sealed, _, err := metaconnect.SealedToken(ctx, h.pool, orgID)
	if err != nil {
		h.unavailable(w, r)
		return adsAccess{}, false
	}
	if conn.Status != metaconnect.StatusActive || sealed == "" {
		writeErr(w, r, http.StatusConflict, "meta.not_active", "the Meta connection is not active, connect again")
		return adsAccess{}, false
	}
	hasAdsRead := false
	for _, s := range conn.Scopes {
		if s == "ads_read" {
			hasAdsRead = true
		}
	}
	if !hasAdsRead {
		writeErr(w, r, http.StatusConflict, "meta.ads_read_missing", "the connection does not allow reading ads, connect again and allow ads_read")
		return adsAccess{}, false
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
		return adsAccess{}, false
	}
	actID, err := metaconnect.NormalizeAdAccountID(acct.MetaID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "meta.no_ad_account", "no Meta ad account is selected")
		return adsAccess{}, false
	}
	tok, err := metaconnect.OpenToken(h.box, orgID, sealed)
	if err != nil {
		h.logger.Error("metaconnect: stored token does not open for the ads report", "org_id", orgID.String())
		h.unavailable(w, r)
		return adsAccess{}, false
	}
	return adsAccess{token: tok, actID: actID, acct: acct}, true
}

// adsGraphFailed answers a Graph error of an ads route: 502 without Meta's
// text, and a 190 moves the connection to error.
func (h *Handler) adsGraphFailed(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, err error) {
	reason := metaconnect.ErrorCode(err)
	h.logger.Warn("metaconnect: ads report failed", "org_id", orgID.String(), "reason", reason)
	if metaconnect.IsTokenInvalid(err) {
		h.markTokenInvalid(context.WithoutCancel(r.Context()), orgID, reason)
	}
	writeErr(w, r, http.StatusBadGateway, "meta.graph_error", "Meta did not show the ads, try again later")
}

// rememberCampaignNames stores id -> name of the campaigns just read, so the
// sales funnel can name a utm_campaign id. Best effort: a failure is only
// logged and never fails the route.
func (h *Handler) rememberCampaignNames(ctx context.Context, orgID uuid.UUID, camps []metaconnect.AdObject) {
	if h.pool == nil || len(camps) == 0 {
		return
	}
	ids := make([]string, 0, len(camps))
	names := make([]string, 0, len(camps))
	for _, c := range camps {
		ids = append(ids, c.ID)
		names = append(names, c.Name)
	}
	if err := gen.New(h.pool).UpsertMetaCampaignNames(context.WithoutCancel(ctx), orgID, ids, names); err != nil {
		h.logger.Warn("metaconnect: campaign names not stored", "org_id", orgID.String())
	}
}
