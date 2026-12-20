// Package hmetaconnect serves the Meta business connection of an
// organization (spec 08_architecture/66, stage M1):
//
//	POST   /v1/organizations/{org_id}/integrations/meta/connect
//	POST   /v1/organizations/{org_id}/integrations/meta/finish
//	GET    /v1/organizations/{org_id}/integrations/meta
//	PATCH  /v1/organizations/{org_id}/integrations/meta
//	DELETE /v1/organizations/{org_id}/integrations/meta
//	GET    /v1/organizations/{org_id}/integrations/meta/page   (live Page preview, not stored)
//	GET    /v1/organizations/{org_id}/integrations/meta/ads    (live ads report, not stored)
//	GET    /v1/organizations/{org_id}/integrations/meta/ads/summary (weekly summary and findings, not stored)
//	GET    /v1/integrations/meta/callback         (public, signed state, no exchange)
//	POST   /v1/integrations/meta/deauthorize       (public, Meta signed_request)
//	POST   /v1/integrations/meta/data-deletion     (public, Meta signed_request)
//	GET    /v1/integrations/meta/webhook           (public, verify token)
//	POST   /v1/integrations/meta/webhook           (public, X-Hub-Signature-256)
//
// The organization routes need org.update in the path organization (the
// owner) and refuse an organization API key. No answer, log line or audit
// row carries the access token, the app secret or the login code.
package hmetaconnect

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/adminnotify"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/secretbox"
)

// DefaultDataDeletionStatusURL is the page Meta shows a person after a data
// deletion request; the confirmation code is added as ?code=.
const DefaultDataDeletionStatusURL = "https://arenasoldout.com/legal/data-deletion"

// Settings is the Meta configuration the handler needs.
type Settings struct {
	// Enabled is config.MetaEnabled() and a parsable edge list.
	Enabled      bool
	AppID        string
	AppSecret    string
	ConfigID     string
	GraphVersion string
	// RedirectURL is META_OAUTH_REDIRECT_URL (the dialog/oauth login and its
	// code exchange). Empty switches the feature off.
	RedirectURL string
	// EventCenterURL is EVENT_CENTER_PUBLIC_URL, where the callback sends the
	// person back.
	EventCenterURL string
	// DataDeletionStatusURL is META_DATA_DELETION_STATUS_URL.
	DataDeletionStatusURL string
	// WebhookVerifyToken is META_WEBHOOK_VERIFY_TOKEN, the verify token of
	// the GET subscription check of the app webhook. Empty refuses it.
	WebhookVerifyToken string
	// OwnerTelegram is EVENTS_TELEGRAM_BOT_TOKEN != "": the owners' notice of
	// a connection broken by a page preview also goes to Telegram.
	OwnerTelegram bool
	Edges         []metaconnect.Edge
}

// Handler serves the routes. The organization routes run after the
// org.update gate and the membership check of {org_id}.
type Handler struct {
	pool   *pgxpool.Pool
	audit  audit.Writer
	cfg    Settings
	box    *secretbox.Box
	graph  *metaconnect.Client
	logger *slog.Logger
	now    func() time.Time
}

// New builds a Handler. A nil box or graph switches the feature off.
func New(pool *pgxpool.Pool, auditWriter audit.Writer, cfg Settings, box *secretbox.Box, graph *metaconnect.Client, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	if box == nil || graph == nil || len(cfg.Edges) == 0 || cfg.RedirectURL == "" {
		cfg.Enabled = false
	}
	if cfg.DataDeletionStatusURL == "" {
		cfg.DataDeletionStatusURL = DefaultDataDeletionStatusURL
	}
	return &Handler{pool: pool, audit: auditWriter, cfg: cfg, box: box, graph: graph, logger: logger, now: time.Now}
}

// WithClock replaces the clock (tests).
func (h *Handler) WithClock(now func() time.Time) *Handler { h.now = now; return h }

func writeErr(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	httputil.WriteJSON(w, status, httputil.ErrorEnvelope(code, msg, r))
}

// guard refuses an API key and a missing database, then reads {org_id}.
func (h *Handler) guard(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	if actor, ok := auth.ActorFromContext(r.Context()); ok && actor.IsService() {
		writeErr(w, r, http.StatusForbidden, "meta.api_key_forbidden", "an API key cannot manage the Meta connection")
		return uuid.Nil, false
	}
	if h.pool == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "dependency.database_unavailable", "database is not available")
		return uuid.Nil, false
	}
	return httputil.UUIDPathParam(w, r, "org_id")
}

func (h *Handler) unavailable(w http.ResponseWriter, r *http.Request) {
	writeErr(w, r, http.StatusServiceUnavailable, "meta.unavailable", "the Meta connection is temporarily unavailable, try again in a minute")
}

// ---------------------------------------------------------------------------
// POST .../integrations/meta/connect
// ---------------------------------------------------------------------------

// ConnectAnswer is what the event center needs to open the Meta login.
type ConnectAnswer struct {
	AppID        string `json:"app_id"`
	ConfigID     string `json:"config_id"`
	GraphVersion string `json:"graph_version"`
	// LoginURL is the dialog/oauth address with a signed state that names the
	// organization and the caller.
	LoginURL string `json:"login_url"`
}

// HandleConnect signs a state for the caller and answers the login address.
func (h *Handler) HandleConnect(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusServiceUnavailable, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	userID, err := uuid.Parse(actor.ID)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "meta.user_required", "only a signed-in person can connect Meta")
		return
	}
	state, err := metaconnect.SignState(h.cfg.AppSecret, orgID, userID, h.now())
	if err != nil {
		h.unavailable(w, r)
		return
	}
	q := url.Values{
		"client_id":                      {h.cfg.AppID},
		"config_id":                      {h.cfg.ConfigID},
		"response_type":                  {"code"},
		"override_default_response_type": {"true"},
		"redirect_uri":                   {h.cfg.RedirectURL},
		"state":                          {state},
	}
	ans := ConnectAnswer{
		AppID: h.cfg.AppID, ConfigID: h.cfg.ConfigID, GraphVersion: h.cfg.GraphVersion,
		LoginURL: "https://www.facebook.com/" + h.cfg.GraphVersion + "/dialog/oauth?" + q.Encode(),
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, ans)
}

// ---------------------------------------------------------------------------
// GET /v1/integrations/meta/callback
// ---------------------------------------------------------------------------

// Redirect reasons of the callback (?meta=error&reason=<code>).
const (
	ReasonDisabled     = "disabled"
	ReasonStateInvalid = "state_invalid"
	ReasonDenied       = "denied"
	ReasonNoCode       = "no_code"
)

// back sends the person to the event center with an error reason. orgID nil
// = the event center root (the state could not be trusted). Never a JSON
// body.
func (h *Handler) back(w http.ResponseWriter, r *http.Request, orgID *uuid.UUID, reason string) {
	q := url.Values{}
	q.Set("meta", "error")
	q.Set("reason", reason)
	h.redirect(w, r, orgID, "?"+q.Encode())
}

// redirect sends the person to the event center root or to the Meta screen
// of orgID, with suffix (query and fragment) appended.
func (h *Handler) redirect(w http.ResponseWriter, r *http.Request, orgID *uuid.UUID, suffix string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	base := strings.TrimRight(h.cfg.EventCenterURL, "/")
	if base == "" {
		// A platform misconfiguration, not an outcome of the login: there is
		// nowhere to send the person.
		writeErr(w, r, http.StatusServiceUnavailable, "meta.event_center_unconfigured", "the event center address is not configured")
		return
	}
	target := base + "/"
	if orgID != nil {
		target = base + "/o/" + orgID.String() + "/ads/meta"
	}
	http.Redirect(w, r, target+suffix, http.StatusFound)
}

// HandleCallback is where Meta sends the person after the login. It does NOT
// exchange the code: a public GET would let anyone finish a login into
// another person's session (login CSRF). It verifies the state's signature
// and expiry only and hands code and state to the event center in the URL
// FRAGMENT (never the query, so neither the server logs nor a Referer carry
// them); the signed-in owner then posts them to HandleFinish.
func (h *Handler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Enabled {
		h.back(w, r, nil, ReasonDisabled)
		return
	}
	q := r.URL.Query()
	rawState := q.Get("state")
	st, err := metaconnect.VerifyState(h.cfg.AppSecret, rawState, h.now())
	if err != nil {
		h.back(w, r, nil, ReasonStateInvalid)
		return
	}
	org := st.OrgID
	if q.Get("error") != "" || q.Get("error_reason") != "" {
		h.back(w, r, &org, ReasonDenied)
		return
	}
	code := q.Get("code")
	if code == "" || len(code) > 4096 {
		h.back(w, r, &org, ReasonNoCode)
		return
	}
	frag := url.Values{"code": {code}, "state": {rawState}}
	h.redirect(w, r, &org, "?meta=finish#"+frag.Encode())
}

// ---------------------------------------------------------------------------
// POST .../integrations/meta/finish
// ---------------------------------------------------------------------------

// finishRequest is the body of HandleFinish.
type finishRequest struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

// HandleFinish finishes a login for the signed-in caller: the state must be
// valid, name the path organization AND the caller. Then it checks again that
// the caller holds org.update there, exchanges the code, reads /me, the
// permissions and the assets, stores the connection and answers it.
func (h *Handler) HandleFinish(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusServiceUnavailable, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	userID, err := uuid.Parse(actor.ID)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "meta.user_required", "only a signed-in person can connect Meta")
		return
	}
	var req finishRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	dec := json.NewDecoder(bytes.NewReader(body))
	if err != nil || dec.Decode(&req) != nil || dec.More() {
		writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", "send code and state")
		return
	}
	if req.Code == "" || len(req.Code) > 4096 {
		writeErr(w, r, http.StatusBadRequest, "meta.no_code", "the Meta login returned no code")
		return
	}
	st, err := metaconnect.VerifyState(h.cfg.AppSecret, req.State, h.now())
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "meta.state_invalid", "the Meta login is invalid or expired, start it again")
		return
	}
	if st.OrgID != orgID || st.UserID != userID {
		writeErr(w, r, http.StatusForbidden, "meta.state_mismatch", "this Meta login was started by another person or for another organization")
		return
	}
	org := orgID
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	allowed, err := metaconnect.UserCanConnect(ctx, h.pool, userID, org)
	if err != nil {
		h.logger.Error("metaconnect: permission check failed", "org_id", org.String())
		h.unavailable(w, r)
		return
	}
	if !allowed {
		writeErr(w, r, http.StatusForbidden, "meta.forbidden", "only the owner of the organization can connect Meta")
		return
	}
	tok, err := h.graph.ExchangeCode(ctx, req.Code, h.cfg.RedirectURL)
	if err != nil {
		h.logger.Warn("metaconnect: code exchange failed", "org_id", org.String(), "reason", metaconnect.ErrorCode(err))
		writeErr(w, r, http.StatusBadGateway, "meta.exchange_failed", "Meta did not accept the login, start it again")
		return
	}
	me, err := h.graph.Me(ctx, tok.AccessToken)
	if err != nil {
		h.logger.Warn("metaconnect: GET /me failed", "org_id", org.String(), "reason", metaconnect.ErrorCode(err))
		writeErr(w, r, http.StatusBadGateway, "meta.graph_failed", "Meta did not answer, try again in a minute")
		return
	}
	scopes, err := h.graph.Permissions(ctx, tok.AccessToken)
	if err != nil {
		h.logger.Warn("metaconnect: GET /me/permissions failed, scopes stay empty", "org_id", org.String(), "reason", metaconnect.ErrorCode(err))
		scopes = []string{}
	}
	assets, skips, err := h.graph.Assets(ctx, tok.AccessToken, me.ClientBusinessID, h.cfg.Edges)
	if err != nil {
		h.logger.Warn("metaconnect: reading the assets failed", "org_id", org.String(), "reason", metaconnect.ErrorCode(err))
		writeErr(w, r, http.StatusBadGateway, "meta.graph_failed", "Meta did not answer, try again in a minute")
		return
	}
	skipped := make([]string, 0, len(skips))
	for _, s := range skips {
		skipped = append(skipped, s.Edge+"="+s.Reason)
	}
	counts := map[string]int{metaconnect.KindDataset: 0, metaconnect.KindAdAccount: 0, metaconnect.KindPage: 0}
	for _, a := range assets {
		counts[a.Kind]++
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := metaconnect.SaveConnection(ctx, tx, h.box, metaconnect.NewConnection{
		OrgID: org, UserID: userID, BusinessID: me.ClientBusinessID, MetaUserID: me.ID,
		ConfigID: h.cfg.ConfigID, Token: tok, Scopes: scopes, Assets: assets,
	}); err != nil {
		h.logger.Error("metaconnect: saving the connection failed", "org_id", org.String())
		h.unavailable(w, r)
		return
	}
	if h.audit != nil {
		if err := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt: time.Now().UTC(), ActorType: "user", ActorID: userID.String(),
			Action: "v1.org.meta.connect", ResourceType: "organization", ResourceID: org.String(),
			RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx), IP: httputil.ExtractClientIP(r),
			Metadata: map[string]any{
				"org_id": org.String(), "meta_business_id": me.ClientBusinessID,
				"datasets": counts[metaconnect.KindDataset], "ad_accounts": counts[metaconnect.KindAdAccount],
				"pages": counts[metaconnect.KindPage], "skipped_edges": skipped, "scopes": scopes,
			},
		}); err != nil {
			h.unavailable(w, r)
			return
		}
	}
	v, err := h.view(ctx, tx, org)
	if err != nil || tx.Commit(ctx) != nil {
		h.unavailable(w, r)
		return
	}
	if len(skips) > 0 {
		h.logger.Info("metaconnect: some asset edges were skipped", "org_id", org.String(), "skipped", strings.Join(skipped, ","))
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, v)
}

// ---------------------------------------------------------------------------
// GET / PATCH / DELETE .../integrations/meta
// ---------------------------------------------------------------------------

// AssetView is one asset in an answer.
type AssetView struct {
	Kind     string  `json:"kind"`
	MetaID   string  `json:"meta_id"`
	Name     string  `json:"name"`
	Currency *string `json:"currency"`
	Timezone *string `json:"timezone"`
	Selected bool    `json:"selected"`
	Hidden   bool    `json:"hidden"`
}

// ConnectionView is a stored connection without its token.
type ConnectionView struct {
	Status              string      `json:"status"`
	MetaBusinessID      string      `json:"meta_business_id"`
	ConfigID            string      `json:"config_id"`
	Scopes              []string    `json:"scopes"`
	LastError           *string     `json:"last_error"`
	ConnectedBy         *string     `json:"connected_by"`
	ConnectedAt         time.Time   `json:"connected_at"`
	CheckedAt           *time.Time  `json:"checked_at"`
	TokenExpiresAt      *time.Time  `json:"token_expires_at"`
	SelectedDatasetID   *string     `json:"selected_dataset_id"`
	SelectedAdAccountID *string     `json:"selected_ad_account_id"`
	Assets              []AssetView `json:"assets"`
}

// Integration is the answer of GET, PATCH and DELETE.
type Integration struct {
	Enabled    bool            `json:"enabled"`
	Connection *ConnectionView `json:"connection"`
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (h *Handler) view(ctx context.Context, q metaconnect.Querier, orgID uuid.UUID) (Integration, error) {
	out := Integration{Enabled: h.cfg.Enabled}
	c, assets, err := metaconnect.Load(ctx, q, orgID)
	if errors.Is(err, metaconnect.ErrNotConnected) {
		return out, nil
	}
	if err != nil {
		return Integration{}, err
	}
	v := &ConnectionView{
		Status: c.Status, MetaBusinessID: c.MetaBusinessID, ConfigID: c.ConfigID, Scopes: c.Scopes,
		LastError: strPtr(c.LastError), ConnectedAt: c.ConnectedAt, CheckedAt: c.CheckedAt,
		TokenExpiresAt: c.TokenExpiresAt, Assets: make([]AssetView, 0, len(assets)),
	}
	if c.ConnectedBy != nil {
		s := c.ConnectedBy.String()
		v.ConnectedBy = &s
	}
	for _, a := range assets {
		v.Assets = append(v.Assets, AssetView{Kind: a.Kind, MetaID: a.MetaID, Name: a.Name,
			Currency: strPtr(a.Currency), Timezone: strPtr(a.Timezone), Selected: a.Selected, Hidden: a.Hidden})
		if a.Selected && a.Kind == metaconnect.KindDataset {
			v.SelectedDatasetID = strPtr(a.MetaID)
		}
		if a.Selected && a.Kind == metaconnect.KindAdAccount {
			v.SelectedAdAccountID = strPtr(a.MetaID)
		}
	}
	out.Connection = v
	return out, nil
}

// HandleGet answers whether the feature is on and the stored connection.
func (h *Handler) HandleGet(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	v, err := h.view(r.Context(), h.pool, orgID)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, v)
}

// HandlePatch selects the dataset, the ad account and/or the page the
// platform uses.
func (h *Handler) HandlePatch(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<10))
	var req map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err != nil || dec.Decode(&req) != nil || dec.More() || len(req) == 0 {
		writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", "send dataset_id, ad_account_id, page_id or several of them")
		return
	}
	if raw, ok := req["hide_asset"]; ok {
		if len(req) != 1 {
			writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", "hide_asset cannot be combined with other fields")
			return
		}
		h.patchHide(w, r, orgID, raw)
		return
	}
	picks := map[string]string{}
	for k, raw := range req {
		var kind string
		switch k {
		case "dataset_id":
			kind = metaconnect.KindDataset
		case "ad_account_id":
			kind = metaconnect.KindAdAccount
		case "page_id":
			kind = metaconnect.KindPage
		default:
			writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", "unknown field "+k)
			return
		}
		var v string
		if err := json.Unmarshal(raw, &v); err != nil || strings.TrimSpace(v) == "" || len(v) > 64 {
			writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", k+" must be a non-empty Meta id")
			return
		}
		picks[kind] = strings.TrimSpace(v)
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, kind := range []string{metaconnect.KindDataset, metaconnect.KindAdAccount, metaconnect.KindPage} {
		id, ok := picks[kind]
		if !ok {
			continue
		}
		switch err := metaconnect.Select(ctx, tx, orgID, kind, id); {
		case errors.Is(err, metaconnect.ErrNotConnected):
			writeErr(w, r, http.StatusNotFound, "meta.not_connected", "the organization has no Meta connection")
			return
		case errors.Is(err, metaconnect.ErrAssetNotFound):
			writeErr(w, r, http.StatusUnprocessableEntity, "meta.asset_not_found", "this Meta "+strings.ReplaceAll(kind, "_", " ")+" is not shared with this organization's connection")
			return
		case errors.Is(err, metaconnect.ErrAssetHidden):
			writeErr(w, r, http.StatusUnprocessableEntity, "meta.asset_hidden", "this Meta "+strings.ReplaceAll(kind, "_", " ")+" is hidden, show it again before selecting it")
			return
		case err != nil:
			h.unavailable(w, r)
			return
		}
	}
	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		md := map[string]any{"org_id": orgID.String()}
		if v, ok := picks[metaconnect.KindDataset]; ok {
			md["dataset_id"] = v
		}
		if v, ok := picks[metaconnect.KindAdAccount]; ok {
			md["ad_account_id"] = v
		}
		if v, ok := picks[metaconnect.KindPage]; ok {
			md["page_id"] = v
		}
		if err := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt: time.Now().UTC(), ActorType: "user", ActorID: actor.ID,
			Action: "v1.org.meta.select", ResourceType: "organization", ResourceID: orgID.String(),
			RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx), IP: httputil.ExtractClientIP(r),
			Metadata: md,
		}); err != nil {
			h.unavailable(w, r)
			return
		}
	}
	v, err := h.view(ctx, tx, orgID)
	if err != nil || tx.Commit(ctx) != nil {
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, v)
}

// patchHide hides or shows one asset of the organization's connection.
func (h *Handler) patchHide(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, raw json.RawMessage) {
	ctx := r.Context()
	var req struct {
		Kind   string `json:"kind"`
		MetaID string `json:"meta_id"`
		Hidden *bool  `json:"hidden"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Hidden == nil {
		writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", "hide_asset needs kind, meta_id and hidden")
		return
	}
	req.MetaID = strings.TrimSpace(req.MetaID)
	if req.MetaID == "" || len(req.MetaID) > 64 ||
		(req.Kind != metaconnect.KindDataset && req.Kind != metaconnect.KindAdAccount && req.Kind != metaconnect.KindPage) {
		writeErr(w, r, http.StatusBadRequest, "meta.invalid_body", "hide_asset kind must be dataset, ad_account or page and meta_id a Meta id")
		return
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	switch err := metaconnect.SetHidden(ctx, tx, orgID, req.Kind, req.MetaID, *req.Hidden); {
	case errors.Is(err, metaconnect.ErrNotConnected):
		writeErr(w, r, http.StatusNotFound, "meta.not_connected", "the organization has no Meta connection")
		return
	case errors.Is(err, metaconnect.ErrAssetNotFound):
		writeErr(w, r, http.StatusUnprocessableEntity, "meta.asset_not_found", "this Meta asset is not shared with this organization's connection")
		return
	case err != nil:
		h.unavailable(w, r)
		return
	}
	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		if err := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt: time.Now().UTC(), ActorType: "user", ActorID: actor.ID,
			Action: "v1.org.meta.hide_asset", ResourceType: "organization", ResourceID: orgID.String(),
			RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx), IP: httputil.ExtractClientIP(r),
			Metadata: map[string]any{"org_id": orgID.String(), "kind": req.Kind, "meta_id": req.MetaID, "hidden": *req.Hidden},
		}); err != nil {
			h.unavailable(w, r)
			return
		}
	}
	v, err := h.view(ctx, tx, orgID)
	if err != nil || tx.Commit(ctx) != nil {
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, v)
}

// HandleDelete disconnects: Meta is asked to drop the access (best effort),
// then the token is wiped, the connection set to revoked and its assets
// removed, whatever Meta answered.
func (h *Handler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	sealed, _, err := metaconnect.SealedToken(ctx, h.pool, orgID)
	if errors.Is(err, metaconnect.ErrNotConnected) {
		writeErr(w, r, http.StatusNotFound, "meta.not_connected", "the organization has no Meta connection")
		return
	}
	if err != nil {
		h.unavailable(w, r)
		return
	}
	revokedAtMeta := false
	if sealed != "" && h.box != nil && h.graph != nil {
		if tok, err := metaconnect.OpenToken(h.box, orgID, sealed); err == nil {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := h.graph.RevokePermissions(rctx, tok); err == nil {
				revokedAtMeta = true
			} else {
				h.logger.Warn("metaconnect: revoke at Meta failed, the token is wiped anyway", "org_id", orgID.String(), "reason", metaconnect.ErrorCode(err))
			}
			cancel()
		} else {
			h.logger.Warn("metaconnect: stored token does not open, wiping it", "org_id", orgID.String())
		}
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := metaconnect.Revoke(ctx, tx, orgID, "", true); err != nil {
		h.unavailable(w, r)
		return
	}
	if h.audit != nil {
		actor, _ := auth.ActorFromContext(ctx)
		if err := h.audit.WriteTx(ctx, tx, audit.Event{
			OccurredAt: time.Now().UTC(), ActorType: "user", ActorID: actor.ID,
			Action: "v1.org.meta.disconnect", ResourceType: "organization", ResourceID: orgID.String(),
			RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx), IP: httputil.ExtractClientIP(r),
			Metadata: map[string]any{"org_id": orgID.String(), "revoked_at_meta": revokedAtMeta},
		}); err != nil {
			h.unavailable(w, r)
			return
		}
	}
	v, err := h.view(ctx, tx, orgID)
	if err != nil || tx.Commit(ctx) != nil {
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, v)
}

// ---------------------------------------------------------------------------
// GET .../integrations/meta/page
// ---------------------------------------------------------------------------

// PageView is the live preview of the selected Page. Nothing of it is stored
// or logged.
type PageView struct {
	MetaID   string  `json:"meta_id"`
	Name     string  `json:"name"`
	Category *string `json:"category"`
	Link     *string `json:"link"`
	FanCount *int64  `json:"fan_count"`
	// PictureDataURL is the Page picture as a data: URL (the event center
	// loads no third-party image), null when there is none.
	PictureDataURL *string `json:"picture_data_url"`
}

// HandlePage reads the selected Page from Graph with the connection token and
// answers its name, category, link, fan count and picture. It writes nothing
// except when Meta answers 190: then the connection moves to error and its
// owners are told, like a 190 of the Conversions API.
func (h *Handler) HandlePage(w http.ResponseWriter, r *http.Request) {
	orgID, ok := h.guard(w, r)
	if !ok {
		return
	}
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusServiceUnavailable, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	ctx := r.Context()
	pageID, sealed, status, err := metaconnect.SelectedPage(ctx, h.pool, orgID)
	if errors.Is(err, metaconnect.ErrNotConnected) {
		writeErr(w, r, http.StatusNotFound, "meta.not_connected", "the organization has no Meta connection")
		return
	}
	if err != nil {
		h.unavailable(w, r)
		return
	}
	if status != metaconnect.StatusActive || sealed == "" {
		writeErr(w, r, http.StatusConflict, "meta.not_active", "the Meta connection is not active, connect again")
		return
	}
	if pageID == "" {
		writeErr(w, r, http.StatusNotFound, "meta.no_page", "no Meta page is selected")
		return
	}
	tok, err := metaconnect.OpenToken(h.box, orgID, sealed)
	if err != nil {
		h.logger.Error("metaconnect: stored token does not open for the page preview", "org_id", orgID.String())
		h.unavailable(w, r)
		return
	}
	gctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	page, err := h.graph.Page(gctx, tok, pageID)
	if err != nil {
		reason := metaconnect.ErrorCode(err)
		h.logger.Warn("metaconnect: page preview failed", "org_id", orgID.String(), "reason", reason)
		if metaconnect.IsTokenInvalid(err) {
			h.markTokenInvalid(context.WithoutCancel(ctx), orgID, reason)
		}
		writeErr(w, r, http.StatusBadGateway, "meta.graph_error", "Meta did not show the page, try again later")
		return
	}
	v := PageView{MetaID: page.ID, Name: page.Name, Category: strPtr(page.Category), Link: strPtr(page.Link), FanCount: page.FanCount}
	if page.PictureURL != "" {
		if data, err := h.graph.PictureDataURL(gctx, page.PictureURL); err == nil {
			v.PictureDataURL = &data
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, v)
}

// markTokenInvalid moves the active connection to error and, in the same
// transaction, queues the owners' notice (the path of
// conversions.PGStore.MarkMetaTokenInvalid). A failure is logged only: the
// next 190 tries again.
func (h *Handler) markTokenInvalid(ctx context.Context, orgID uuid.UUID, reason string) {
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.logger.Error("metaconnect: cannot mark the token invalid", "org_id", orgID.String())
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	changed, err := metaconnect.MarkTokenInvalid(ctx, tx, orgID, reason)
	if err != nil || !changed {
		if err != nil {
			h.logger.Error("metaconnect: cannot mark the token invalid", "org_id", orgID.String())
		}
		return
	}
	if _, err := adminnotify.NotifyMetaConnectionBroken(ctx, tx, orgID, h.cfg.EventCenterURL,
		adminnotify.Options{Telegram: h.cfg.OwnerTelegram, Logger: h.logger}); err != nil {
		h.logger.Error("metaconnect: cannot queue the owners' notice, the connection stays active", "org_id", orgID.String())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		h.logger.Error("metaconnect: cannot mark the token invalid", "org_id", orgID.String())
	}
}

// ---------------------------------------------------------------------------
// POST /v1/integrations/meta/deauthorize and /data-deletion
// ---------------------------------------------------------------------------

func (h *Handler) signedRequest(w http.ResponseWriter, r *http.Request) (metaconnect.SignedRequest, bool) {
	if h.cfg.AppSecret == "" {
		writeErr(w, r, http.StatusServiceUnavailable, "meta.disabled", "the Meta connection is not switched on for this platform")
		return metaconnect.SignedRequest{}, false
	}
	if h.pool == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "dependency.database_unavailable", "database is not available")
		return metaconnect.SignedRequest{}, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeErr(w, r, http.StatusBadRequest, "meta.invalid_signed_request", "send signed_request as a form field")
		return metaconnect.SignedRequest{}, false
	}
	sr, err := metaconnect.ParseSignedRequest(r.PostForm.Get("signed_request"), h.cfg.AppSecret, h.now())
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "meta.invalid_signed_request", "signed_request is missing or its signature is wrong")
		return metaconnect.SignedRequest{}, false
	}
	return sr, true
}

// systemAudit writes an audit row of a Meta callback (no person, no login).
func (h *Handler) systemAudit(ctx context.Context, r *http.Request, tx pgx.Tx, action string, orgID uuid.UUID, md map[string]any) error {
	if h.audit == nil {
		return nil
	}
	return h.audit.WriteTx(ctx, tx, audit.Event{
		OccurredAt: time.Now().UTC(), ActorType: "system", Action: action,
		ResourceType: "organization", ResourceID: orgID.String(),
		RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx), IP: httputil.ExtractClientIP(r),
		Metadata: md,
	})
}

// HandleDeauthorize is Meta's deauthorize callback: every connection made by
// the signed user id is deleted at once with its assets, like a data
// deletion; the audit row v1.org.meta.deauthorize stays.
func (h *Handler) HandleDeauthorize(w http.ResponseWriter, r *http.Request) {
	sr, ok := h.signedRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	orgs, err := metaconnect.OrgsByMetaUser(ctx, tx, sr.UserID)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	for _, org := range orgs {
		if err := metaconnect.Delete(ctx, tx, org); err != nil {
			h.unavailable(w, r)
			return
		}
		if err := h.systemAudit(ctx, r, tx, "v1.org.meta.deauthorize", org, map[string]any{"org_id": org.String()}); err != nil {
			h.unavailable(w, r)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.unavailable(w, r)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"received": true})
}

// HandleDataDeletion is Meta's data-deletion callback: every connection made
// by the signed user id is deleted with its assets; the answer is the status
// page and the confirmation code Meta shows the person.
func (h *Handler) HandleDataDeletion(w http.ResponseWriter, r *http.Request) {
	sr, ok := h.signedRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		h.unavailable(w, r)
		return
	}
	code := hex.EncodeToString(raw)
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	orgs, err := metaconnect.OrgsByMetaUser(ctx, tx, sr.UserID)
	if err != nil {
		h.unavailable(w, r)
		return
	}
	for _, org := range orgs {
		if err := metaconnect.Delete(ctx, tx, org); err != nil {
			h.unavailable(w, r)
			return
		}
		if err := h.systemAudit(ctx, r, tx, "v1.org.meta.data_deletion", org,
			map[string]any{"org_id": org.String(), "confirmation_code": code}); err != nil {
			h.unavailable(w, r)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.unavailable(w, r)
		return
	}
	statusURL := h.cfg.DataDeletionStatusURL
	sep := "?"
	if strings.Contains(statusURL, "?") {
		sep = "&"
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"url":               statusURL + sep + "code=" + url.QueryEscape(code),
		"confirmation_code": code,
	})
}

// ---------------------------------------------------------------------------
// GET and POST /v1/integrations/meta/webhook
// ---------------------------------------------------------------------------

// HandleWebhookVerify answers Meta's subscription check of the app webhook:
// hub.mode=subscribe and hub.verify_token equal to META_WEBHOOK_VERIFY_TOKEN
// get hub.challenge back as text; anything else gets 403. An empty verify
// token refuses every check.
func (h *Handler) HandleWebhookVerify(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusNotFound, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	q := r.URL.Query()
	challenge := q.Get("hub.challenge")
	if !metaconnect.VerifyWebhookSubscription(q.Get("hub.mode"), q.Get("hub.verify_token"), h.cfg.WebhookVerifyToken) ||
		!plainChallenge(challenge) {
		writeErr(w, r, http.StatusForbidden, "meta.webhook_verify_refused", "the webhook verify token does not match")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	// plainChallenge allows only letters, digits, '-' and '_', so escaping
	// changes nothing; it keeps the echo inert by construction.
	_, _ = io.WriteString(w, html.EscapeString(challenge))
}

// plainChallenge reports whether a hub.challenge is 1 to 256 letters,
// digits, '-' or '_' (Meta sends a number); anything else is never echoed.
func plainChallenge(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for _, c := range s {
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// HandleWebhook is Meta's app webhook. The X-Hub-Signature-256 of the raw
// body (HMAC-SHA256 with the app secret) is checked first: a missing or
// wrong one gets 401 and changes nothing. A business_integration_uninstall
// change deletes every connection to that business with its assets (audit
// v1.org.meta.uninstall by the system stays); other fields and a
// body that does not parse are ignored. After a valid signature the answer
// is 200, so Meta does not retry, unless the database fails (503).
func (h *Handler) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Enabled {
		writeErr(w, r, http.StatusNotFound, "meta.disabled", "the Meta connection is not switched on for this platform")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, metaconnect.WebhookBodyLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, r, http.StatusRequestEntityTooLarge, "meta.webhook_too_large", "the webhook body is too large")
			return
		}
		writeErr(w, r, http.StatusBadRequest, "meta.webhook_unreadable", "the webhook body could not be read")
		return
	}
	if !metaconnect.VerifyWebhookSignature(body, r.Header.Get("X-Hub-Signature-256"), h.cfg.AppSecret) {
		writeErr(w, r, http.StatusUnauthorized, "meta.invalid_signature", "X-Hub-Signature-256 is missing or wrong")
		return
	}
	businesses, err := metaconnect.UninstalledBusinesses(body)
	if err != nil {
		h.logger.Warn("metaconnect: a signed webhook body is not JSON, ignored")
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"received": true})
		return
	}
	if len(businesses) > 0 {
		if h.pool == nil {
			writeErr(w, r, http.StatusServiceUnavailable, "dependency.database_unavailable", "database is not available")
			return
		}
		if !h.uninstall(w, r, businesses) {
			return
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"received": true})
}

// uninstall deletes the connections to the businesses and their assets in
// one transaction.
func (h *Handler) uninstall(w http.ResponseWriter, r *http.Request, businesses []string) bool {
	ctx := r.Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.unavailable(w, r)
		return false
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, b := range businesses {
		orgs, err := metaconnect.OrgsByBusiness(ctx, tx, b)
		if err != nil {
			h.unavailable(w, r)
			return false
		}
		for _, org := range orgs {
			if err := metaconnect.Delete(ctx, tx, org); err != nil {
				h.unavailable(w, r)
				return false
			}
			if err := h.systemAudit(ctx, r, tx, "v1.org.meta.uninstall", org,
				map[string]any{"org_id": org.String(), "meta_business_id": b}); err != nil {
				h.unavailable(w, r)
				return false
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.unavailable(w, r)
		return false
	}
	return true
}
