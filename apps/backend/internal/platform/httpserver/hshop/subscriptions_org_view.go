package hshop

// subscriptions_org_view.go — the reads of the organizer's subscription
// routes (spec 73 §9, stage S8a): plans, the subscription list and search,
// one subscription with its whole history, the deliveries due soon and the
// list as a file. Every query names {org_id}; a row of another organization
// is the route's 404 shop_subscription.not_found.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/xlsxexport"
)

// subscriptionPageSize is the length of one page of the subscription list.
const subscriptionPageSize = 50

// subscriptionExportMax is the most rows a subscription file holds.
const subscriptionExportMax = 10000

// upcomingMax bounds the cycles of the "due soon" window.
const upcomingMax = 2000

// orgSubReady reads {org_id} and answers 503 while the core is not wired.
func (h *Handler) orgSubReady(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	org, ok := orgID(w, r)
	if !ok || !h.subReady(w, r) {
		return uuid.Nil, false
	}
	return org, true
}

// subQueries reads on the core's pool.
func (h *Handler) subQueries() *gen.Queries { return gen.New(h.subs.Pool()) }

// subNotFound answers the route's 404.
func (h *Handler) subNotFound(w http.ResponseWriter, r *http.Request) {
	h.subFail(w, r, "subscription", shopsub.ErrNotFound)
}

// subPathID reads a uuid path parameter; a malformed one is the route's 404.
func (h *Handler) subPathID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, name)))
	if err != nil {
		h.subNotFound(w, r)
		return uuid.Nil, false
	}
	return id, true
}

// ─────────────────────────────────────────────────────────────────────────────
// Plans
// ─────────────────────────────────────────────────────────────────────────────

func intsOf(v []int16) *[]int {
	out := make([]int, 0, len(v))
	for _, x := range v {
		out = append(out, int(x))
	}
	return &out
}

// planJSON is a plan as the organizer sees it, with its list.
func (h *Handler) planJSON(ctx context.Context, p gen.ShopSubscriptionPlanRow, g catalogGoods) (openapi.ShopSubscriptionPlan, error) {
	slug, title, desc, state, cur, tz, rm, terms := p.Slug, p.Title, p.Description, p.State, p.Currency, p.Timezone, p.ReceiptMode, p.TermsText
	hour, skips, notice, link, keep := int(p.ChargeHourLocal), int(p.MaxSkipsPerYear), int(p.SkipNoticeDays), int(p.LinkDays), int(p.TokenKeepDays)
	ship, maxC := p.ShippingFeeMinor, p.MaxCycleMinor
	countries := append([]string{}, p.ShipCountries...)
	out := openapi.ShopSubscriptionPlan{
		Id: openapi_types.UUID(p.ID), OrgId: openapi_types.UUID(p.OrgID), Interval: p.Interval,
		TermsVersion: int(p.TermsVersion), Version: int(p.Version), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
		Slug: &slug, Title: &title, Description: &desc, State: &state, Currency: &cur, Timezone: &tz,
		ReceiptMode: &rm, TermsText: &terms, ChargeHourLocal: &hour, MaxSkipsPerYear: &skips,
		SkipNoticeDays: &notice, LinkDays: &link, TokenKeepDays: &keep, ShippingFeeMinor: &ship,
		MaxCycleMinor: &maxC, ShipCountries: &countries, BoxSizes: intsOf(p.BoxSizes), RetryDays: intsOf(p.RetryDays),
		Items: []openapi.ShopSubscriptionPlanItem{},
	}
	if p.MinAge != nil {
		a := int(*p.MinAge)
		out.MinAge = &a
	}
	if p.GiftVariantID != nil {
		gid := openapi_types.UUID(*p.GiftVariantID)
		out.GiftVariantId = &gid
	}
	items, err := h.subs.PlanItems(ctx, p.ID)
	if err != nil {
		return out, err
	}
	ids := make([]openapi_types.UUID, 0, len(items))
	for _, it := range items {
		ids = append(ids, openapi_types.UUID(it.VariantID))
		pi := openapi.ShopSubscriptionPlanItem{VariantId: openapi_types.UUID(it.VariantID), Position: int(it.Position)}
		if prod, ok := g.product[it.VariantID]; ok {
			pi.ProductId, pi.ProductTitle = openapi_types.UUID(prod.ID), prod.Title
			pi.Active = prod.Status == shop.ProductActive
		}
		if v, ok := g.variant[it.VariantID]; ok {
			pi.VariantTitle, pi.PriceMinor = variantTitle(v), v.PriceMinor
		}
		out.Items = append(out.Items, pi)
	}
	out.VariantIds = &ids
	return out, nil
}

// HandleListSubscriptionPlans serves GET .../subscription-plans.
func (h *Handler) HandleListSubscriptionPlans(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	plans, err := h.subQueries().ListShopSubscriptionPlans(ctx, org)
	if err != nil {
		h.subFail(w, r, "plans", err)
		return
	}
	g, err := h.loadGoods(ctx, org)
	if err != nil {
		h.subFail(w, r, "plans", err)
		return
	}
	out := openapi.ShopSubscriptionPlanList{Plans: []openapi.ShopSubscriptionPlan{}}
	for _, p := range plans {
		pj, err := h.planJSON(ctx, p, g)
		if err != nil {
			h.subFail(w, r, "plans", err)
			return
		}
		out.Plans = append(out.Plans, pj)
	}
	httputil.WriteJSON(w, http.StatusOK, out)
}

// loadPlan reads a plan of the organization; false after answering 404.
func (h *Handler) loadPlan(w http.ResponseWriter, r *http.Request, org uuid.UUID) (gen.ShopSubscriptionPlanRow, bool) {
	id, ok := h.subPathID(w, r, "plan_id")
	if !ok {
		return gen.ShopSubscriptionPlanRow{}, false
	}
	p, err := h.subQueries().GetShopSubscriptionPlan(r.Context(), id, org)
	if errors.Is(err, pgx.ErrNoRows) {
		h.subNotFound(w, r)
		return p, false
	}
	if err != nil {
		h.subFail(w, r, "plan", err)
		return p, false
	}
	return p, true
}

// answerPlan writes one plan.
func (h *Handler) answerPlan(w http.ResponseWriter, r *http.Request, p gen.ShopSubscriptionPlanRow, status int) {
	g, err := h.loadGoods(r.Context(), p.OrgID)
	if err != nil {
		h.subFail(w, r, "plan", err)
		return
	}
	pj, err := h.planJSON(r.Context(), p, g)
	if err != nil {
		h.subFail(w, r, "plan", err)
		return
	}
	w.Header().Set("ETag", strconv.Itoa(int(p.Version)))
	httputil.WriteJSON(w, status, pj)
}

// HandleGetSubscriptionPlan serves GET .../subscription-plans/{plan_id}.
func (h *Handler) HandleGetSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	if p, ok := h.loadPlan(w, r, org); ok {
		h.answerPlan(w, r, p, http.StatusOK)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The subscription list
// ─────────────────────────────────────────────────────────────────────────────

// encodeSubCursor / decodeSubCursor carry the last row of a page.
func encodeSubCursor(s gen.ShopSubscriptionRow) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + s.ID.String()))
}

func decodeSubCursor(raw string) (*time.Time, *uuid.UUID, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil, true
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, nil, false
	}
	at, id, found := strings.Cut(string(b), "|")
	if !found {
		return nil, nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, nil, false
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return nil, nil, false
	}
	return &t, &u, true
}

// subListQuery is the list's filters as they arrive.
type subListQuery struct {
	status, planID, cursor, q string
	attention                 bool
}

func (l subListQuery) filter(org uuid.UUID) (gen.ShopSubscriptionListFilter, bool) {
	f := gen.ShopSubscriptionListFilter{OrgID: org, Status: strings.TrimSpace(l.status), Attention: l.attention,
		Q: strings.TrimSpace(l.q), Limit: subscriptionPageSize + 1}
	if f.Status != "" && !validSubStatus(f.Status) {
		return f, false
	}
	if len([]rune(f.Q)) > 200 {
		return f, false
	}
	if p := strings.TrimSpace(l.planID); p != "" {
		id, err := uuid.Parse(p)
		if err != nil {
			return f, false
		}
		f.PlanID = &id
	}
	var ok bool
	if f.AfterCreatedAt, f.AfterID, ok = decodeSubCursor(l.cursor); !ok {
		return f, false
	}
	return f, true
}

func validSubStatus(s string) bool {
	for _, x := range shopsub.Statuses {
		if x == s {
			return true
		}
	}
	return false
}

func summaryJSON(row gen.ShopSubscriptionListRow) openapi.ShopSubscriptionSummary {
	s := row.Subscription
	return openapi.ShopSubscriptionSummary{
		Id: openapi_types.UUID(s.ID), Number: int(s.Number), PlanId: openapi_types.UUID(s.PlanID), PlanTitle: row.PlanTitle,
		Status: s.Status, PauseReason: s.PauseReason, PaymentMode: s.PaymentMode, Currency: s.Currency,
		BuyerName: s.BuyerName, BuyerEmail: s.BuyerEmail, BuyerPhone: s.BuyerPhone, Locale: s.Locale,
		NextChargeAt: s.NextChargeAt, BoxSize: int(row.BoxSize), TotalMinor: row.TotalMinor,
		PriceOutdated: row.PriceOutdated, ForeignCard: row.ForeignCard, Attention: append([]string{}, row.Attention...),
		Version: int(s.Version), CreatedAt: s.CreatedAt,
	}
}

// writeSubscriptionPage answers one page of the list.
func (h *Handler) writeSubscriptionPage(w http.ResponseWriter, r *http.Request, org uuid.UUID, l subListQuery) {
	f, ok := l.filter(org)
	if !ok {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "a filter of the subscription list is not valid")
		return
	}
	ctx := r.Context()
	q := h.subQueries()
	rows, err := q.ListShopSubscriptionsPage(ctx, f)
	if err != nil {
		h.subFail(w, r, "list", err)
		return
	}
	out := openapi.ShopSubscriptionList{Subscriptions: []openapi.ShopSubscriptionSummary{}}
	if len(rows) > subscriptionPageSize {
		rows = rows[:subscriptionPageSize]
		out.NextCursor = encodeSubCursor(rows[len(rows)-1].Subscription)
	}
	for _, row := range rows {
		out.Subscriptions = append(out.Subscriptions, summaryJSON(row))
	}
	declined, total, err := q.ShopSubscriptionForeignDeclines(ctx, org)
	if err != nil {
		h.subFail(w, r, "list", err)
		return
	}
	if total > 0 {
		share := float32(float64(declined) / float64(total))
		out.ForeignDeclineShare = &share
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, out)
}

// HandleListSubscriptions serves GET .../subscriptions.
func (h *Handler) HandleListSubscriptions(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	qp := r.URL.Query()
	l := subListQuery{status: qp.Get("status"), planID: qp.Get("plan_id"), cursor: qp.Get("cursor")}
	if a := strings.TrimSpace(qp.Get("attention")); a != "" {
		b, err := strconv.ParseBool(a)
		if err != nil {
			writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "attention is true or false")
			return
		}
		l.attention = b
	}
	h.writeSubscriptionPage(w, r, org, l)
}

// HandleSearchSubscriptions serves POST .../subscriptions/search.
func (h *Handler) HandleSearchSubscriptions(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionSearchRequest
	if !readBody(w, r, &b, true) {
		return
	}
	l := subListQuery{status: strVal(b.Status), cursor: strVal(b.Cursor), q: strVal(b.Q)}
	if b.PlanId != nil {
		l.planID = uuid.UUID(*b.PlanId).String()
	}
	if b.Attention != nil {
		l.attention = *b.Attention
	}
	h.writeSubscriptionPage(w, r, org, l)
}

// ─────────────────────────────────────────────────────────────────────────────
// One subscription
// ─────────────────────────────────────────────────────────────────────────────

// loadOrgSub reads {subscription_id} of the organization; false after
// answering 404.
func (h *Handler) loadOrgSub(w http.ResponseWriter, r *http.Request, org uuid.UUID) (gen.ShopSubscriptionRow, bool) {
	id, ok := h.subPathID(w, r, "subscription_id")
	if !ok {
		return gen.ShopSubscriptionRow{}, false
	}
	sub, err := h.subs.Subscription(r.Context(), org, id)
	if err != nil {
		h.subFail(w, r, "subscription", err)
		return sub, false
	}
	return sub, true
}

// subscriptionDetail builds the whole history of one subscription.
func (h *Handler) subscriptionDetail(ctx context.Context, org, id uuid.UUID) (openapi.ShopSubscriptionDetail, error) {
	q := h.subQueries()
	rows, err := q.ListShopSubscriptionsPage(ctx, gen.ShopSubscriptionListFilter{OrgID: org, ID: &id, Limit: 1})
	if err != nil {
		return openapi.ShopSubscriptionDetail{}, err
	}
	if len(rows) == 0 {
		return openapi.ShopSubscriptionDetail{}, shopsub.ErrNotFound
	}
	sub := rows[0].Subscription
	out := openapi.ShopSubscriptionDetail{
		Subscription: summaryJSON(rows[0]), ConsentAt: sub.ConsentAt, ConsentTermsVersion: int(sub.ConsentTermsVersion),
		AgeConfirmedMin: int(sub.AgeConfirmedMin), CancelNoticeAt: sub.CancelNoticeAt, CancelRecordedAt: sub.CancelRecordedAt,
		CancelChannel: sub.CancelChannel, CancelNote: sub.CancelNote,
		ItemSets: []openapi.ShopSubscriptionItemSet{}, Addresses: []openapi.ShopSubscriptionAddress{},
		Cycles: []openapi.ShopSubscriptionCycle{}, Charges: []openapi.ShopSubscriptionCharge{},
		Events: []openapi.ShopSubscriptionEvent{},
	}
	g, err := h.loadGoods(ctx, org)
	if err != nil {
		return out, err
	}
	v, err := h.subs.LoadBuyerView(ctx, sub)
	if err != nil {
		return out, err
	}
	cycles := append([]shopsub.BuyerCycle{}, v.History...)
	if v.NextCycle != nil {
		cycles = append(cycles, *v.NextCycle)
	}
	sort.Slice(cycles, func(a, b int) bool { return cycles[a].Cycle.CycleNo < cycles[b].Cycle.CycleNo })
	for _, c := range cycles {
		out.Cycles = append(out.Cycles, cycleJSON(g, c))
		charges, err := q.ListShopSubscriptionChargesOfCycle(ctx, c.Cycle.ID)
		if err != nil {
			return out, err
		}
		for _, ch := range charges {
			out.Charges = append(out.Charges, chargeJSON(ch))
		}
	}
	sets, err := q.ListShopSubscriptionItemSets(ctx, sub.ID)
	if err != nil {
		return out, err
	}
	for _, st := range sets {
		items, err := q.ListShopSubscriptionItems(ctx, st.ID)
		if err != nil {
			return out, err
		}
		total, err := shopsub.BoxTotal(items, st.ShippingFeeMinor)
		if err != nil {
			return out, err
		}
		out.ItemSets = append(out.ItemSets, *boxJSON(g, &shopsub.BuyerBox{Set: st, Items: items, Total: total}))
	}
	addrs, err := q.ListShopSubscriptionAddresses(ctx, sub.ID)
	if err != nil {
		return out, err
	}
	for i := range addrs {
		out.Addresses = append(out.Addresses, *subAddressJSON(&addrs[i]))
	}
	events, err := q.ListShopSubscriptionEvents(ctx, sub.ID)
	if err != nil {
		return out, err
	}
	for _, e := range events {
		ev := openapi.ShopSubscriptionEvent{At: e.At, Kind: e.Kind, ActorType: e.ActorType, ActorId: e.ActorID,
			Channel: e.Channel, Data: map[string]interface{}{}}
		if len(e.Data) > 0 {
			_ = json.Unmarshal(e.Data, &ev.Data)
		}
		out.Events = append(out.Events, ev)
	}
	switch {
	case v.Card != nil:
		out.Card = cardJSON(v.Card)
	case v.PendingCard != nil:
		out.Card = cardJSON(v.PendingCard)
	}
	return out, nil
}

func chargeJSON(c gen.ShopSubscriptionChargeRow) openapi.ShopSubscriptionCharge {
	out := openapi.ShopSubscriptionCharge{
		Id: openapi_types.UUID(c.ID), CycleId: openapi_types.UUID(c.CycleID), AttemptNo: int(c.AttemptNo), Kind: c.Kind,
		State: c.State, ShopOrderId: openapi_types.UUID(c.ShopOrderID), DeclineCode: c.DeclineCode,
		DeclineReason: c.DeclineReason, CreatedAt: c.CreatedAt, FinishedAt: c.FinishedAt,
	}
	if c.ErrorCode != nil {
		n := int(*c.ErrorCode)
		out.ErrorCode = &n
	}
	return out
}

// answerDetail answers one subscription of the organization.
func (h *Handler) answerDetail(w http.ResponseWriter, r *http.Request, org, id uuid.UUID) {
	d, err := h.subscriptionDetail(r.Context(), org, id)
	if err != nil {
		h.subFail(w, r, "subscription", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", strconv.Itoa(d.Subscription.Version))
	httputil.WriteJSON(w, http.StatusOK, d)
}

// HandleGetSubscription serves GET .../subscriptions/{subscription_id}.
func (h *Handler) HandleGetSubscription(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	id, ok := h.subPathID(w, r, "subscription_id")
	if !ok {
		return
	}
	h.answerDetail(w, r, org, id)
}

// ─────────────────────────────────────────────────────────────────────────────
// Deliveries due soon
// ─────────────────────────────────────────────────────────────────────────────

// upcomingCharged: the states of a month that will be charged in the window.
var upcomingCharged = map[string]bool{shopsub.CycleScheduled: true, shopsub.CycleDunning: true,
	shopsub.CycleCharging: true, shopsub.CycleLinkOpen: true}

// cycleBox is the box a cycle ships: the version it pinned, or the one in
// force for its number; total is its amount when pinned.
func cycleBox(ctx context.Context, q *gen.Queries, c gen.ShopSubscriptionCycleRow) ([]gen.ShopSubscriptionItemRow, int64, error) {
	var set gen.ShopSubscriptionItemSetRow
	var err error
	if c.ItemSetID != nil {
		set, err = q.GetShopSubscriptionItemSetByID(ctx, *c.ItemSetID, c.SubscriptionID)
	} else {
		set, err = q.GetShopSubscriptionItemSetAt(ctx, c.SubscriptionID, c.CycleNo)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	items, err := q.ListShopSubscriptionItems(ctx, set.ID)
	if err != nil {
		return nil, 0, err
	}
	if c.AmountMinor != nil {
		return items, *c.AmountMinor, nil
	}
	total, err := shopsub.BoxTotal(items, set.ShippingFeeMinor)
	return items, total, err
}

// HandleUpcomingSubscriptions serves GET .../subscriptions/upcoming?days=N.
func (h *Handler) HandleUpcomingSubscriptions(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	days := 7
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 62 {
			writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "days is a whole number from 1 to 62")
			return
		}
		days = n
	}
	ctx := r.Context()
	q := h.subQueries()
	until := h.subs.Now().Add(time.Duration(days) * 24 * time.Hour)
	rows, err := q.ListUpcomingShopSubscriptionCycles(ctx, org, until, upcomingMax)
	if err != nil {
		h.subFail(w, r, "upcoming", err)
		return
	}
	g, err := h.loadGoods(ctx, org)
	if err != nil {
		h.subFail(w, r, "upcoming", err)
		return
	}
	out := openapi.ShopSubscriptionUpcoming{Days: days, Cycles: []openapi.ShopSubscriptionUpcomingCycle{},
		Units: []openapi.ShopSubscriptionUpcomingUnits{}, Excluded: []openapi.ShopSubscriptionUpcomingCycle{}}
	units := map[uuid.UUID]int{}
	var order []uuid.UUID
	for _, row := range rows {
		items, total, err := cycleBox(ctx, q, row.Cycle)
		if err != nil {
			h.subFail(w, r, "upcoming", err)
			return
		}
		c := openapi.ShopSubscriptionUpcomingCycle{
			SubscriptionId: openapi_types.UUID(row.Subscription), Number: int(row.Number), BuyerName: row.BuyerName,
			CycleId: openapi_types.UUID(row.Cycle.ID), ChargeAt: row.Cycle.ChargeAt, State: row.Cycle.State,
			BlockReason: row.Cycle.BlockReason, TotalMinor: total, Currency: row.Currency, Items: boxItems(g, items),
		}
		if !upcomingCharged[row.Cycle.State] {
			out.Excluded = append(out.Excluded, c)
			continue
		}
		out.Cycles = append(out.Cycles, c)
		for _, it := range items {
			if _, seen := units[it.VariantID]; !seen {
				order = append(order, it.VariantID)
			}
			units[it.VariantID] += int(it.Qty)
		}
	}
	for _, id := range order {
		u := openapi.ShopSubscriptionUpcomingUnits{VariantId: openapi_types.UUID(id), Qty: units[id]}
		if p, ok := g.product[id]; ok {
			u.Title = p.Title
		}
		if v, ok := g.variant[id]; ok {
			u.VariantTitle = variantTitle(v)
		}
		out.Units = append(out.Units, u)
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, out)
}

// ─────────────────────────────────────────────────────────────────────────────
// The list as a file
// ─────────────────────────────────────────────────────────────────────────────

// subscriptionFileHeaders are the file's column names per language.
var subscriptionFileHeaders = map[string][]string{
	"en": {"Number", "Status", "Plan", "Subscriber", "E-mail", "Phone", "Goods per month", "Monthly total", "Currency", "Next charge", "Started", "Needs attention"},
	"ru": {"Номер", "Статус", "План", "Подписчик", "E-mail", "Телефон", "Товаров в месяц", "Сумма в месяц", "Валюта", "Следующее списание", "Начало", "Требует внимания"},
	"es": {"Número", "Estado", "Plan", "Suscriptor", "Correo", "Teléfono", "Productos al mes", "Total mensual", "Moneda", "Próximo cobro", "Inicio", "Requiere atención"},
}

// HandleSubscriptionsCSV serves GET .../subscriptions.csv.
func (h *Handler) HandleSubscriptionsCSV(w http.ResponseWriter, r *http.Request) {
	h.subscriptionsFile(w, r, false)
}

// HandleSubscriptionsXLSX serves GET .../subscriptions.xlsx.
func (h *Handler) HandleSubscriptionsXLSX(w http.ResponseWriter, r *http.Request) {
	h.subscriptionsFile(w, r, true)
}

func (h *Handler) subscriptionsFile(w http.ResponseWriter, r *http.Request, xlsx bool) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	qp := r.URL.Query()
	f, ok := subListQuery{status: qp.Get("status"), planID: qp.Get("plan_id")}.filter(org)
	if !ok {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "a filter of the subscription list is not valid")
		return
	}
	f.Limit = subscriptionExportMax + 1
	rows, err := h.subQueries().ListShopSubscriptionsPage(r.Context(), f)
	if err != nil {
		h.subFail(w, r, "file", err)
		return
	}
	if len(rows) > subscriptionExportMax {
		writeErr(w, r, http.StatusRequestEntityTooLarge, "export.too_many_rows",
			"the file would hold more than "+strconv.Itoa(subscriptionExportMax)+" subscriptions; narrow the filter")
		return
	}
	locale := strings.ToLower(strings.TrimSpace(qp.Get("locale")))
	headers, ok := subscriptionFileHeaders[locale]
	if !ok {
		headers = subscriptionFileHeaders["en"]
	}
	cells := make([][]csvexport.Cell, 0, len(rows))
	for _, row := range rows {
		s := row.Subscription
		cells = append(cells, []csvexport.Cell{
			csvexport.Number(int64(s.Number)), csvexport.Text(s.Status), csvexport.Text(row.PlanTitle),
			csvexport.Text(s.BuyerName), csvexport.Text(s.BuyerEmail), csvexport.Text(s.BuyerPhone),
			csvexport.Number(int64(row.BoxSize)), csvexport.Money(row.TotalMinor), csvexport.Text(s.Currency),
			csvexport.DateTimePtr(s.NextChargeAt, time.UTC), csvexport.DateTime(s.CreatedAt, time.UTC),
			csvexport.Text(strings.Join(row.Attention, ", ")),
		})
	}
	var file bytes.Buffer
	name, contentType := "subscriptions.csv", "text/csv; charset=utf-8"
	if xlsx {
		name, contentType = "subscriptions.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		sheet := xlsxexport.Sheet{Name: "Subscriptions", Columns: make([]xlsxexport.Column, len(headers)), Rows: cells}
		for i, hd := range headers {
			sheet.Columns[i] = xlsxexport.Column{Header: hd}
		}
		err = xlsxexport.Write(&file, sheet)
	} else {
		out := csvexport.NewWriter(&file)
		if err = out.WriteHeader(headers); err == nil {
			for _, c := range cells {
				if err = out.WriteRow(c...); err != nil {
					break
				}
			}
			if err == nil {
				err = out.Flush()
			}
		}
	}
	if err != nil {
		h.subFail(w, r, "file", err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = file.WriteTo(w)
}

// versionOf reads If-Match (a bare or quoted number); false after answering.
func versionOf(w http.ResponseWriter, r *http.Request) (int32, bool) {
	raw := strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`)
	raw = strings.TrimPrefix(raw, "W/")
	raw = strings.Trim(raw, `"`)
	n, err := strconv.ParseInt(raw, 10, 32)
	if raw == "" || err != nil || n < 1 || n > math.MaxInt32 {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "send the version you loaded in the If-Match header")
		return 0, false
	}
	return int32(n), true
}
