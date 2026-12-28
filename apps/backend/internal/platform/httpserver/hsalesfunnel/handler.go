// Package hsalesfunnel serves the organizer's sales funnel of an event (spec 50,
// stage A7):
//
//	GET /v1/organizations/{org_id}/events/{event_id}/funnel?from=&to=&session_id=   (report.read)
//	GET /v1/organizations/{org_id}/funnel?from=&to=                                  (report.read)
//	GET /v1/organizations/{org_id}/shop/funnel?from=&to=                             (shop.read, shop.go)
//
// The second route is the same funnel of the whole organization (UTC days, no
// session picker).
//
// The answer follows a buyer through nine steps: the event was shown (view),
// the tickets button was pressed (tickets_click), a session was opened
// (session_open), seats were chosen (seats_chosen), a checkout took its hold
// (checkout_start), the sale terms were accepted (accept_terms), a payment page
// was opened (payment_open), the payment form was completed (add_payment_info)
// and the order was paid (paid). view, tickets_click, session_open and
// seats_chosen are counters the widget and the pages send without knowing the
// visitor (hfeed POST /v1/public/funnel, table sales_funnel_daily);
// add_payment_info is a counter the server writes; checkout_start, accept_terms,
// payment_open and paid are counted live from orders, checkout_sessions,
// checkout_consents and payment_intents, so a figure that touches money never
// depends on a browser. "deliveries" says what the server sent to Meta and GA4. Every step has its count and
// its share of the previous one; the paid orders add the revenue per currency.
//
// The same steps are split by source: the utm pair of the visit and, for the
// server steps, the sales link the order came through (checkout_sessions.attribution
// and orders.sales_link_id, spec 43).
//
// Sites that sell through the Bil24 gateway protocol (WordPress plugins, a
// channel with a gateway credential) have no client steps. Their carts and
// orders are reported apart in "gateway", whose funnel starts at seats_chosen
// instead of showing zeros for the steps it cannot have.
//
// An event of another organization (or a deleted one) is the route's own 404
// event.not_found. The view counters are an organizer's guide, not proof for an
// ad account: a bot may look like a person and a person may block the counter.
package hsalesfunnel

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hpagestats"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/metaconnect"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
)

// maxSources caps the list of sources; the biggest come first.
const maxSources = 50

// Handler serves the funnel read.
type Handler struct {
	queries *gen.Queries
	logger  *slog.Logger
	// store reads stored campaign names; nil means queries (tests set it).
	store campaignNameStore
	// refresher reads campaign names from Meta; nil switches the refresh off.
	refresher CampaignNameRefresher
	now       func() time.Time

	mu        sync.Mutex
	lastForce map[uuid.UUID]time.Time // last refresh per organization, any cause
}

// CampaignNameRefresher reads the organization's campaign names from Meta and
// stores them. It does nothing, silently, for an organization without a usable
// Meta connection. An error is logged by the caller and never fails the route.
type CampaignNameRefresher interface {
	Refresh(ctx context.Context, orgID uuid.UUID) error
}

// campaignNameStore is the read of stored names the funnel needs.
type campaignNameStore interface {
	ListMetaCampaignNamesAged(ctx context.Context, orgID uuid.UUID, ids []string) (map[string]gen.MetaCampaignNameAged, error)
}

const (
	// campaignNameMaxAge is how old a stored name may be before the funnel
	// asks Meta again.
	campaignNameMaxAge = 24 * time.Hour
	// campaignRefreshMinGap is the least time between two refreshes of one
	// organization, forced or not, so a missing or deleted campaign cannot
	// make every funnel read call Meta.
	campaignRefreshMinGap = 60 * time.Second
	// campaignRefreshTimeout bounds the Meta read inside a funnel GET.
	campaignRefreshTimeout = 5 * time.Second
)

// WithCampaignNameRefresher switches the Meta name refresh on. nil keeps it off.
func (h *Handler) WithCampaignNameRefresher(r CampaignNameRefresher) *Handler {
	h.refresher = r
	return h
}

// New builds the handler. A nil queries is allowed: the route answers 503.
func New(queries *gen.Queries, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{queries: queries, logger: logger, now: time.Now}
}

// Step is one step of a funnel. Count is the people counted (nil when the step
// cannot be read for this request: the view of one session). SuspectCount is
// what looked like a bot and was counted apart; it is 0 for the server steps.
// ShareOfPrevious is Count divided by the previous step's Count, nil when
// either is unknown or the previous is 0.
type Step struct {
	Step            string   `json:"step"`
	Count           *int64   `json:"count"`
	SuspectCount    int64    `json:"suspect_count"`
	ShareOfPrevious *float64 `json:"share_of_previous"`
}

// Money is an amount in the minor units of a currency.
type Money struct {
	Currency    string `json:"currency"`
	AmountMinor int64  `json:"amount_minor"`
}

// Source is the funnel of one utm pair.
type Source struct {
	UTMSource   string `json:"utm_source"`
	UTMCampaign string `json:"utm_campaign"`
	// UTMCampaignName is the Meta campaign name when utm_campaign is a numeric
	// campaign id the organization has a stored name for; nil otherwise.
	UTMCampaignName *string `json:"utm_campaign_name"`
	// TrafficKind is "ad" (Meta source with a numeric campaign id),
	// "meta_unlabeled" (Meta source without a campaign) or "other".
	TrafficKind string  `json:"traffic_kind"`
	Steps       []Step  `json:"steps"`
	Revenue     []Money `json:"revenue"`
}

// TrafficSummary sums the views of the sources by traffic kind.
type TrafficSummary struct {
	AdViews            int64 `json:"ad_views"`
	OtherViews         int64 `json:"other_views"`
	MetaUnlabeledViews int64 `json:"meta_unlabeled_views"`
}

func (t *TrafficSummary) add(kind string, views int64) {
	switch kind {
	case TrafficAd:
		t.AdViews += views
	case TrafficMetaUnlabeled:
		t.MetaUnlabeledViews += views
	default:
		t.OtherViews += views
	}
}

// Traffic kinds of a Source.
const (
	TrafficAd            = "ad"
	TrafficMetaUnlabeled = "meta_unlabeled"
	TrafficOther         = "other"
)

// trafficKind classifies one utm pair.
func trafficKind(source, campaign string) string {
	if !metaconnect.IsMetaSource(source) {
		return TrafficOther
	}
	campaign = strings.TrimSpace(campaign)
	if campaign == "" {
		return TrafficMetaUnlabeled
	}
	if isDigits(campaign) {
		return TrafficAd
	}
	return TrafficOther
}

// SalesLink is what the orders of one tracked sales link did.
type SalesLink struct {
	SalesLinkID   string  `json:"sales_link_id"`
	Code          *string `json:"code"`
	Label         *string `json:"label"`
	CheckoutStart int64   `json:"checkout_start"`
	Paid          int64   `json:"paid"`
	Revenue       []Money `json:"revenue"`
}

// SessionRef is a live session of the event for the screen's picker. Timezone
// is the IANA zone of ITS venue, so a date is read on the clock of the room it
// takes place in, not of the first session's venue or of the browser.
type SessionRef struct {
	ID       string  `json:"id"`
	StartAt  string  `json:"start_at"`
	Status   string  `json:"status"`
	Timezone *string `json:"timezone"`
}

// Gateway is the funnel of the sites on the Bil24 gateway protocol.
type Gateway struct {
	Steps   []Step  `json:"steps"`
	Revenue []Money `json:"revenue"`
}

// Delivery is how many conversions of one kind went to one provider
// ("meta" or "ga4") and how they ended.
type Delivery struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Sent     int64  `json:"sent"`
	Failed   int64  `json:"failed"`
	Pending  int64  `json:"pending"`
	Skipped  int64  `json:"skipped"`
}

// Response is the answer of GET .../funnel. EventID is null for the funnel of
// the whole organization.
type Response struct {
	EventID   *string      `json:"event_id"`
	SessionID *string      `json:"session_id"`
	From      string       `json:"from"`
	To        string       `json:"to"`
	Timezone  *string      `json:"timezone"`
	Sessions  []SessionRef `json:"sessions"`
	Steps     []Step       `json:"steps"`
	Revenue   []Money      `json:"revenue"`
	Sources   []Source     `json:"sources"`
	// TrafficSummary sums the first step (views) by traffic kind.
	TrafficSummary TrafficSummary `json:"traffic_summary"`
	SalesLink      []SalesLink    `json:"sales_links"`
	Gateway        *Gateway       `json:"gateway"`
	Deliveries     []Delivery     `json:"deliveries"`
}

// HandleGet serves GET /v1/organizations/{org_id}/events/{event_id}/funnel.
func (h *Handler) HandleGet(w http.ResponseWriter, r *http.Request) {
	if h.queries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	eventID, ok := httputil.UUIDPathParam(w, r, "event_id")
	if !ok {
		return
	}
	var sessionID *uuid.UUID
	if v := strings.TrimSpace(r.URL.Query().Get("session_id")); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
				"funnel.invalid_session", "session_id must be a session id.", r,
			))
			return
		}
		sessionID = &id
	}

	ctx := r.Context()
	header, err := h.queries.GetEventPageStatsHeader(ctx, eventID, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope(
			"event.not_found", "We cannot find this event.", r,
		))
		return
	}
	if err != nil {
		h.fail(w, r, eventID, "header", err)
		return
	}
	h.serve(w, r, orgID, &eventID, sessionID, header.Timezone)
}

// HandleGetOrg serves GET /v1/organizations/{org_id}/funnel: the funnel of the
// whole organization. Days are UTC days; there is no session filter.
func (h *Handler) HandleGetOrg(w http.ResponseWriter, r *http.Request) {
	if h.queries == nil {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope(
			"dependency.database_unavailable", "The service is temporarily unavailable. Try again in a minute.", r,
		))
		return
	}
	orgID, ok := httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return
	}
	utc := "UTC"
	h.serve(w, r, orgID, nil, nil, &utc)
}

// serve reads and writes one funnel. A nil eventID is the whole organization.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request, orgID uuid.UUID, eventID *uuid.UUID, sessionID *uuid.UUID, tz *string) {
	ctx := r.Context()
	from, to, rerr := hpagestats.ParseRange(r, tz)
	if rerr != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			strings.Replace(rerr.Code, "page_stats.", "funnel.", 1), rerr.Message, r,
		))
		return
	}
	win := gen.FunnelWindow{OrgID: orgID, From: from, To: to, Zone: zoneName(tz), SessionID: sessionID}
	logID := orgID
	if eventID != nil {
		win.EventID = *eventID
		logID = *eventID
	} else {
		win.AllEvents = true
	}

	client, err := h.queries.ListSalesFunnelClientRows(ctx, orgID, eventID, from, to, sessionID)
	if err != nil {
		h.fail(w, r, logID, "client", err)
		return
	}
	server, err := h.queries.ListFunnelServerRows(ctx, win)
	if err != nil {
		h.fail(w, r, logID, "server", err)
		return
	}
	totals, err := h.queries.GetFunnelServerTotals(ctx, win)
	if err != nil {
		h.fail(w, r, logID, "server_totals", err)
		return
	}
	var sessions []gen.EventFunnelSession
	if eventID != nil {
		sessions, err = h.queries.ListEventFunnelSessions(ctx, *eventID)
		if err != nil {
			h.fail(w, r, logID, "sessions", err)
			return
		}
	}
	carts, err := h.queries.CountFunnelGatewayCarts(ctx, win)
	if err != nil {
		h.fail(w, r, logID, "gateway_carts", err)
		return
	}
	gwOrders, err := h.queries.ListFunnelGatewayOrders(ctx, win)
	if err != nil {
		h.fail(w, r, logID, "gateway_orders", err)
		return
	}
	deliveries, err := h.queries.ListFunnelDeliveries(ctx, win)
	if err != nil {
		h.fail(w, r, logID, "deliveries", err)
		return
	}
	resp := Build(Input{
		EventID: eventID, SessionID: sessionID, From: from, To: to, Timezone: tz,
		Client: client, Server: server, ServerTotals: totals, Sessions: sessions, GatewayCarts: carts, GatewayOrders: gwOrders,
		Deliveries: deliveries,
	})
	h.nameCampaigns(ctx, orgID, resp.Sources, r.URL.Query().Get("refresh_names") == "1")
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// zoneName is the IANA zone the SQL clock uses: the venue's when Go knows it,
// else UTC (the same fallback as pagestats.Day).
func zoneName(tz *string) string {
	if tz == nil || *tz == "" {
		return "UTC"
	}
	if _, err := time.LoadLocation(*tz); err != nil {
		return "UTC"
	}
	return *tz
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, eventID uuid.UUID, part string, err error) {
	h.logger.Error("hsalesfunnel: read failed",
		slog.String("event_id", eventID.String()), slog.String("part", part), slog.Any("error", err))
	httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
		"funnel.failed", "We could not load the sales funnel. Try again in a minute.", r,
	))
}

// Input is what the queries returned. Build is pure over it.
type Input struct {
	EventID       *uuid.UUID
	SessionID     *uuid.UUID
	From, To      time.Time
	Timezone      *string
	Client        []gen.SalesFunnelClientRow
	Server        []gen.FunnelServerRow
	ServerTotals  gen.FunnelServerTotals
	Sessions      []gen.EventFunnelSession
	GatewayCarts  int64
	GatewayOrders []gen.FunnelGatewayOrderRow
	Deliveries    []gen.FunnelDeliveryRow
}

// counts is the nine steps of one source, in salesfunnel.Steps order.
type counts struct {
	n       [nSteps]int64
	suspect [nSteps]int64
	revenue map[string]int64
}

// The index of every step in salesfunnel.Steps.
const nSteps = 9 // len(salesfunnel.Steps); a test keeps the two equal

var (
	iView     = stepIndex(salesfunnel.StepView)
	iSeats    = stepIndex(salesfunnel.StepSeatsChosen)
	iCheckout = stepIndex(salesfunnel.StepCheckoutStart)
	iTerms    = stepIndex(salesfunnel.StepAcceptTerms)
	iPayOpen  = stepIndex(salesfunnel.StepPaymentOpen)
	iPaid     = stepIndex(salesfunnel.StepPaid)
)

func stepIndex(step string) int {
	for i, s := range salesfunnel.Steps {
		if s == step {
			return i
		}
	}
	return -1
}

// Build folds the query rows into the answer. Pure.
func Build(in Input) Response {
	sessionFiltered := in.SessionID != nil
	total := counts{revenue: map[string]int64{}}
	bySource := map[[2]string]*counts{}
	get := func(src, camp string) *counts {
		k := [2]string{src, camp}
		c := bySource[k]
		if c == nil {
			c = &counts{revenue: map[string]int64{}}
			bySource[k] = c
		}
		return c
	}
	for _, r := range in.Client {
		i := stepIndex(r.Step)
		if i < 0 {
			continue
		}
		total.n[i] += r.Hits
		total.suspect[i] += r.SuspectHits
		c := get(r.UTMSource, r.UTMCampaign)
		c.n[i] += r.Hits
		c.suspect[i] += r.SuspectHits
	}
	total.n[iCheckout], total.n[iTerms] = in.ServerTotals.Started, in.ServerTotals.Terms
	total.n[iPayOpen], total.n[iPaid] = in.ServerTotals.PaymentOpen, in.ServerTotals.Paid
	links := map[uuid.UUID]*SalesLink{}
	linkRevenue := map[uuid.UUID]map[string]int64{}
	var linkOrder []uuid.UUID
	for _, r := range in.Server {
		// The window's own steps come from ServerTotals (a buyer counted once
		// however many sources, links and currencies they appear under); only
		// the money is a sum of the rows.
		total.revenue[r.Currency] += r.Revenue
		c := get(r.UTMSource, r.UTMCampaign)
		c.n[iCheckout] += r.Started
		c.n[iTerms] += r.Terms
		c.n[iPayOpen] += r.PaymentOpen
		c.n[iPaid] += r.Paid
		c.revenue[r.Currency] += r.Revenue
		if r.SalesLinkID != nil {
			l := links[*r.SalesLinkID]
			if l == nil {
				l = &SalesLink{SalesLinkID: r.SalesLinkID.String(), Code: r.SalesLinkCode, Label: r.SalesLinkLabel}
				links[*r.SalesLinkID] = l
				linkRevenue[*r.SalesLinkID] = map[string]int64{}
				linkOrder = append(linkOrder, *r.SalesLinkID)
			}
			l.CheckoutStart += r.Started
			l.Paid += r.Paid
			linkRevenue[*r.SalesLinkID][r.Currency] += r.Revenue
		}
	}

	out := Response{
		From:      hpagestats.DateString(in.From),
		To:        hpagestats.DateString(in.To),
		Timezone:  in.Timezone,
		Steps:     buildSteps(total, sessionFiltered),
		Revenue:   moneyList(total.revenue),
		Sources:   []Source{},
		SalesLink: []SalesLink{},
		Sessions:  []SessionRef{},

		Deliveries: buildDeliveries(in.Deliveries),
	}
	if in.EventID != nil {
		e := in.EventID.String()
		out.EventID = &e
	}
	for _, s := range in.Sessions {
		out.Sessions = append(out.Sessions, SessionRef{
			ID: s.ID.String(), StartAt: s.StartAt.UTC().Format(time.RFC3339), Status: s.Status, Timezone: s.Timezone,
		})
	}
	if in.SessionID != nil {
		s := in.SessionID.String()
		out.SessionID = &s
	}

	for _, k := range sortedSources(bySource, iView, iCheckout, iPaid) {
		if len(out.Sources) == maxSources {
			break
		}
		c := bySource[k]
		out.Sources = append(out.Sources, Source{
			UTMSource: k[0], UTMCampaign: k[1], TrafficKind: trafficKind(k[0], k[1]),
			Steps: buildSteps(*c, sessionFiltered), Revenue: moneyList(c.revenue),
		})
	}

	for _, so := range out.Sources {
		if len(so.Steps) == 0 || so.Steps[0].Count == nil {
			continue
		}
		v := *so.Steps[0].Count
		out.TrafficSummary.add(so.TrafficKind, v)
	}

	sort.SliceStable(linkOrder, func(a, b int) bool {
		la, lb := links[linkOrder[a]], links[linkOrder[b]]
		if la.Paid != lb.Paid {
			return la.Paid > lb.Paid
		}
		return la.CheckoutStart > lb.CheckoutStart
	})
	for _, id := range linkOrder {
		l := links[id]
		l.Revenue = moneyList(linkRevenue[id])
		out.SalesLink = append(out.SalesLink, *l)
	}

	if in.GatewayCarts > 0 || len(in.GatewayOrders) > 0 {
		gw := counts{revenue: map[string]int64{}}
		gw.n[iSeats] = in.GatewayCarts
		for _, r := range in.GatewayOrders {
			gw.n[iCheckout] += r.Started
			gw.n[iPaid] += r.Paid
			gw.revenue[r.Currency] += r.Revenue
		}
		all := buildSteps(gw, false)
		// A gateway site has no client steps before the cart and no payment
		// page of its own: its funnel is cart -> order -> paid.
		out.Gateway = &Gateway{
			Steps:   []Step{all[iSeats], all[iCheckout], all[iPaid]},
			Revenue: moneyList(gw.revenue),
		}
		// The order's share is taken against the cart, the payment against the order.
		out.Gateway.Steps[0].ShareOfPrevious = nil
		out.Gateway.Steps[1].ShareOfPrevious = share(gw.n[iCheckout], gw.n[iSeats])
		out.Gateway.Steps[2].ShareOfPrevious = share(gw.n[iPaid], gw.n[iCheckout])
	}
	return out
}

// buildSteps turns the counts into the nine steps. With a session filter the
// steps that carry no session (view, tickets_click) cannot be read, so their
// count is nil and the step after them has no share.
func buildSteps(c counts, sessionFiltered bool) []Step {
	return foldSteps(salesfunnel.Steps, c, func(name string) bool {
		return sessionFiltered && (name == salesfunnel.StepView || name == salesfunnel.StepTicketsClick)
	})
}

// sortedSources lists the utm pairs, the biggest first by the given steps in
// turn, then by name.
func sortedSources(bySource map[[2]string]*counts, by ...int) [][2]string {
	keys := make([][2]string, 0, len(bySource))
	for k := range bySource {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		ca, cb := bySource[keys[a]], bySource[keys[b]]
		for _, i := range by {
			if ca.n[i] != cb.n[i] {
				return ca.n[i] > cb.n[i]
			}
		}
		if keys[a][0] != keys[b][0] {
			return keys[a][0] < keys[b][0]
		}
		return keys[a][1] < keys[b][1]
	})
	return keys
}

// foldSteps turns the counts into the named steps (at most nSteps). A step that
// is unknown has a nil count, and the step after it has no share.
func foldSteps(names []string, c counts, unknown func(step string) bool) []Step {
	steps := make([]Step, len(names))
	for i, name := range names {
		n := c.n[i]
		st := Step{Step: name, SuspectCount: c.suspect[i]}
		if unknown(name) {
			steps[i] = st
			continue
		}
		st.Count = &n
		if i > 0 && steps[i-1].Count != nil {
			st.ShareOfPrevious = share(n, *steps[i-1].Count)
		}
		steps[i] = st
	}
	return steps
}

// share is n/of, nil when there is nothing to divide by.
func share(n, of int64) *float64 {
	if of <= 0 {
		return nil
	}
	v := float64(n) / float64(of)
	return &v
}

func moneyList(m map[string]int64) []Money {
	out := make([]Money, 0, len(m))
	for cur, amount := range m {
		if amount == 0 {
			continue // a free order earned nothing; it has no currency line
		}
		out = append(out, Money{Currency: cur, AmountMinor: amount})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Currency < out[b].Currency })
	return out
}

// deliveryOrder ranks the conversion kinds in funnel order; any other kind
// comes after them, by name.
var deliveryOrder = map[string]int{
	"view_content": 0, "tickets_click": 1, "add_to_cart": 2, "initiate_checkout": 3,
	"accept_terms": 4, "add_payment_info": 5, "purchase": 6,
}

// buildDeliveries folds (kind, provider, status) counts into one row per
// (kind, provider). Never nil.
func buildDeliveries(rows []gen.FunnelDeliveryRow) []Delivery {
	out := []Delivery{}
	at := map[[2]string]int{}
	for _, r := range rows {
		k := [2]string{r.Kind, r.Provider}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, Delivery{Kind: r.Kind, Provider: r.Provider})
		}
		switch r.Status {
		case "sent":
			out[i].Sent += r.Count
		case "failed":
			out[i].Failed += r.Count
		case "pending":
			out[i].Pending += r.Count
		case "skipped":
			out[i].Skipped += r.Count
		}
	}
	rank := func(kind string) int {
		if n, ok := deliveryOrder[kind]; ok {
			return n
		}
		return len(deliveryOrder)
	}
	sort.Slice(out, func(a, b int) bool {
		ra, rb := rank(out[a].Kind), rank(out[b].Kind)
		if ra != rb {
			return ra < rb
		}
		if out[a].Kind != out[b].Kind {
			return out[a].Kind < out[b].Kind
		}
		return out[a].Provider < out[b].Provider
	})
	return out
}

// nameCampaigns fills UTMCampaignName for sources whose utm_campaign is an
// all-digit Meta campaign id. When an id has no stored name, or its name is
// older than a day, or the caller forced it, the names are first read from
// Meta once (best effort, bounded, at most once a minute per organization). A
// failed read or lookup is logged and leaves the names empty.
func (h *Handler) nameCampaigns(ctx context.Context, orgID uuid.UUID, sources []Source, force bool) {
	var ids []string
	for _, s := range sources {
		if isDigits(s.UTMCampaign) {
			ids = append(ids, s.UTMCampaign)
		}
	}
	if len(ids) == 0 {
		return
	}
	var store campaignNameStore
	switch {
	case h.store != nil:
		store = h.store
	case h.queries != nil:
		store = h.queries
	default:
		return
	}
	names, err := store.ListMetaCampaignNamesAged(ctx, orgID, ids)
	if err != nil {
		h.logger.Warn("funnel: campaign names lookup failed", "org_id", orgID.String(), "error", err.Error())
		return
	}
	if h.refresher != nil && (force || needsRefresh(names, ids, h.clock())) && h.takeRefreshSlot(orgID) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), campaignRefreshTimeout)
		rerr := h.refresher.Refresh(rctx, orgID)
		cancel()
		if rerr != nil {
			h.logger.Warn("funnel: campaign names not refreshed", "org_id", orgID.String(), "error", rerr.Error())
		} else if fresh, lerr := store.ListMetaCampaignNamesAged(ctx, orgID, ids); lerr == nil {
			names = fresh
		}
	}
	for i := range sources {
		if n, ok := names[sources[i].UTMCampaign]; ok && n.Name != "" && isDigits(sources[i].UTMCampaign) {
			name := n.Name
			sources[i].UTMCampaignName = &name
		}
	}
}

func (h *Handler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// needsRefresh is true when an id has no stored name or a name older than a day.
func needsRefresh(names map[string]gen.MetaCampaignNameAged, ids []string, now time.Time) bool {
	for _, id := range ids {
		n, ok := names[id]
		if !ok || n.Name == "" || now.Sub(n.UpdatedAt) > campaignNameMaxAge {
			return true
		}
	}
	return false
}

// takeRefreshSlot lets one refresh per organization through each minute.
func (h *Handler) takeRefreshSlot(orgID uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	if last, ok := h.lastForce[orgID]; ok && now.Sub(last) < campaignRefreshMinGap {
		return false
	}
	if h.lastForce == nil {
		h.lastForce = map[uuid.UUID]time.Time{}
	}
	h.lastForce[orgID] = now
	return true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
