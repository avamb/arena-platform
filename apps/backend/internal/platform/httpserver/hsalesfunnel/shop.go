package hsalesfunnel

// shop.go: the sales funnel of the organization's merchandise shop,
//
//	GET /v1/organizations/{org_id}/shop/funnel?from=&to=&refresh_names=1   (shop.read, shop module)
//
// Seven steps: shop_view, product_view, add_to_cart and checkout_open are
// anonymous counters of the storefront (hshop POST
// /v1/public/shop/{org_slug}/funnel, table shop_funnel_daily); order_created,
// payment_open and paid are counted live from shop_orders, so money never
// depends on a browser. The days are the shop's (shop.Timezone: its
// own zone, else its country's, else UTC).
//
// The orders are older than the counters. A window that ends before the first
// counter has no browser figures at all: their count is null, never 0. A window
// that starts on or before that day has them for less time than the orders, so
// the share of order_created in checkout_open is null.

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hpagestats"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// maxProducts caps the list of products; the biggest come first.
const maxProducts = 50

// ShopSource is the shop funnel of one utm pair. PaidOrders counts orders, the
// step paid counts buyers.
type ShopSource struct {
	Source
	PaidOrders int64 `json:"paid_orders"`
}

// ShopProduct is what one product did. ProductView and AddToCart are nil when
// the window has no browser figures; Paid counts the paid orders that contain
// the product.
type ShopProduct struct {
	ProductID   string `json:"product_id"`
	Slug        string `json:"slug"`
	Title       string `json:"title"`
	ProductView *int64 `json:"product_view"`
	AddToCart   *int64 `json:"add_to_cart"`
	Paid        int64  `json:"paid"`
}

// ShopResponse is the answer of GET .../shop/funnel.
type ShopResponse struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Timezone string `json:"timezone"`
	// BrowserSince is the first day the shop has any browser counter.
	BrowserSince   *string         `json:"browser_since"`
	Steps          []Step          `json:"steps"`
	PaidOrders     int64           `json:"paid_orders"`
	Revenue        []Money         `json:"revenue"`
	Sources        []ShopSource    `json:"sources"`
	TrafficSummary *TrafficSummary `json:"traffic_summary"`
	Products       []ShopProduct   `json:"products"`
}

// HandleGetShop serves GET /v1/organizations/{org_id}/shop/funnel.
func (h *Handler) HandleGetShop(w http.ResponseWriter, r *http.Request) {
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
	ctx := r.Context()
	fail := func(part string, err error) {
		h.logger.Error("hsalesfunnel: shop read failed",
			slog.String("org_id", orgID.String()), slog.String("part", part), slog.Any("error", err))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(
			"funnel.failed", "We could not load the sales funnel. Try again in a minute.", r,
		))
	}
	settings, err := h.queries.GetShopSettings(ctx, orgID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		fail("settings", err)
		return
	}
	shopZone := shop.Timezone(settings)
	zone := zoneName(&shopZone)
	from, to, rerr := hpagestats.ParseRange(r, &zone)
	if rerr != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelope(
			strings.Replace(rerr.Code, "page_stats.", "funnel.", 1), rerr.Message, r,
		))
		return
	}
	in := ShopInput{From: from, To: to, Timezone: zone}
	if in.Since, err = h.queries.GetShopFunnelSince(ctx, orgID); err != nil {
		fail("since", err)
		return
	}
	if in.Client, err = h.queries.ListShopFunnelClientRows(ctx, orgID, from, to); err != nil {
		fail("client", err)
		return
	}
	if in.Server, err = h.queries.ListShopFunnelServerRows(ctx, orgID, from, to, zone); err != nil {
		fail("server", err)
		return
	}
	if in.ServerTotals, err = h.queries.GetShopFunnelServerTotals(ctx, orgID, from, to, zone); err != nil {
		fail("server_totals", err)
		return
	}
	if in.Products, err = h.queries.ListShopFunnelProducts(ctx, orgID, from, to, zone, maxProducts); err != nil {
		fail("products", err)
		return
	}
	resp := BuildShop(in)
	h.nameShopCampaigns(r, orgID, resp.Sources)
	httputil.WriteJSON(w, http.StatusOK, resp)
}

// nameShopCampaigns is nameCampaigns over the shop's sources.
func (h *Handler) nameShopCampaigns(r *http.Request, orgID uuid.UUID, sources []ShopSource) {
	named := make([]Source, len(sources))
	for i := range sources {
		named[i] = sources[i].Source
	}
	h.nameCampaigns(r.Context(), orgID, named, r.URL.Query().Get("refresh_names") == "1")
	for i := range sources {
		sources[i].Source = named[i]
	}
}

// ShopInput is what the queries returned. BuildShop is pure over it. Since is
// the first day with a browser counter, nil when there is none.
type ShopInput struct {
	From, To     time.Time
	Timezone     string
	Since        *time.Time
	Client       []gen.SalesFunnelClientRow
	Server       []gen.ShopFunnelServerRow
	ServerTotals gen.ShopFunnelServerTotals
	Products     []gen.ShopFunnelProductRow
}

// The indexes of the shop's steps in salesfunnel.ShopSteps.
const (
	iShopView = iota
	iShopProductView
	iShopAddToCart
	iShopCheckoutOpen
	iShopOrder
	iShopPayOpen
	iShopPaid
)

// BuildShop folds the query rows into the answer. Pure.
func BuildShop(in ShopInput) ShopResponse {
	out := ShopResponse{
		From: hpagestats.DateString(in.From), To: hpagestats.DateString(in.To), Timezone: in.Timezone,
		Sources: []ShopSource{}, Products: []ShopProduct{},
	}
	noBrowser := in.Since == nil || in.Since.After(in.To)
	// The first day itself is partial: the counters started some time during it.
	partial := !noBrowser && !in.Since.Before(in.From)
	if in.Since != nil {
		d := hpagestats.DateString(*in.Since)
		out.BrowserSince = &d
	}
	steps := func(c counts) []Step {
		s := foldSteps(salesfunnel.ShopSteps, c, func(name string) bool {
			_, browser := salesfunnel.ParseShopStep(name)
			return browser && noBrowser
		})
		if partial {
			// The browser steps cover fewer days than the orders.
			s[iShopOrder].ShareOfPrevious = nil
		}
		return s
	}

	total := counts{revenue: map[string]int64{}}
	bySource := map[[2]string]*counts{}
	paidOrders := map[[2]string]int64{}
	get := func(k [2]string) *counts {
		c := bySource[k]
		if c == nil {
			c = &counts{revenue: map[string]int64{}}
			bySource[k] = c
		}
		return c
	}
	for _, r := range in.Client {
		for i, name := range salesfunnel.ShopClientSteps {
			if name != r.Step {
				continue
			}
			c := get([2]string{r.UTMSource, r.UTMCampaign})
			total.n[i] += r.Hits
			total.suspect[i] += r.SuspectHits
			c.n[i] += r.Hits
			c.suspect[i] += r.SuspectHits
		}
	}
	// The window's own steps come from the totals (a buyer once, whatever
	// sources and currencies they appear under); orders and money are sums.
	total.n[iShopOrder], total.n[iShopPayOpen], total.n[iShopPaid] =
		in.ServerTotals.Started, in.ServerTotals.PaymentOpen, in.ServerTotals.Paid
	for _, r := range in.Server {
		k := [2]string{r.UTMSource, r.UTMCampaign}
		c := get(k)
		c.n[iShopOrder] += r.Started
		c.n[iShopPayOpen] += r.PaymentOpen
		c.n[iShopPaid] += r.Paid
		c.revenue[r.Currency] += r.Revenue
		paidOrders[k] += r.PaidOrders
		total.revenue[r.Currency] += r.Revenue
		out.PaidOrders += r.PaidOrders
	}
	out.Steps = steps(total)
	out.Revenue = moneyList(total.revenue)

	if !noBrowser {
		out.TrafficSummary = &TrafficSummary{}
	}
	for _, k := range sortedSources(bySource, iShopView, iShopOrder, iShopPaid) {
		c := bySource[k]
		kind := trafficKind(k[0], k[1])
		if out.TrafficSummary != nil {
			// Every source counts here, also the ones past the list's cap.
			out.TrafficSummary.add(kind, c.n[iShopView])
		}
		if len(out.Sources) < maxSources {
			out.Sources = append(out.Sources, ShopSource{
				Source: Source{
					UTMSource: k[0], UTMCampaign: k[1], TrafficKind: kind,
					Steps: steps(*c), Revenue: moneyList(c.revenue),
				},
				PaidOrders: paidOrders[k],
			})
		}
	}

	for _, p := range in.Products {
		sp := ShopProduct{ProductID: p.ProductID.String(), Slug: p.Slug, Title: p.Title, Paid: p.Paid}
		if !noBrowser {
			views, carts := p.Views, p.Carts
			sp.ProductView, sp.AddToCart = &views, &carts
		}
		out.Products = append(out.Products, sp)
	}
	return out
}
