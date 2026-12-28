package hshop

// public_funnel.go: the storefront's sales funnel beacon,
//
//	POST /v1/public/shop/{org_slug}/funnel
//
// Body (JSON, at most 2 KiB):
//
//	{"step": "shop_view" | "product_view" | "add_to_cart" | "checkout_open",
//	 "product_slug"?: "...", "utm_source"?: "...", "utm_campaign"?: "..."}
//
// It follows the ticket funnel's beacon (hfeed/public_sales_funnel.go): public,
// no cookie, and a row holds only the shop, the day, the step, the product and
// the two cleaned utm values. The visitor's IP address and User-Agent are read
// to decide and are never stored, logged or put in a metric label. The limits
// (CheckPageTrack: the shop's bucket and the client address's) run before any
// database read, and the same visitor's identical count in one day is dropped
// by an in-memory salted hash (salesfunnel.Deduper).
//
// A product_view or add_to_cart counts twice, in two rows: the funnel step,
// once a day for the visitor whatever product it was, and the product's own
// counter, once a day per product.
//
// Answers: 204 counted or deliberately not counted (an unknown step, shop or
// product, a closed shop: the beacon tells nothing about why), 400 only an
// unreadable body, 429, 503. Never 502: Cloudflare replaces an origin 502 with
// its own page.

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/pagestats"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/salesfunnel"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

type shopFunnelRequest struct {
	Step        string `json:"step"`
	ProductSlug string `json:"product_slug"`
	UTMSource   string `json:"utm_source"`
	UTMCampaign string `json:"utm_campaign"`
}

// parseShopFunnelRequest checks the shape of the body and reads no database.
// slug is the normalized product, "" for a step without one. ok is false for a
// beacon that must not be counted (answered 204 all the same).
func parseShopFunnelRequest(req shopFunnelRequest) (step, slug string, ok bool) {
	step, ok = salesfunnel.ParseShopStep(req.Step)
	if !ok {
		return "", "", false
	}
	if !salesfunnel.ShopStepHasProduct(step) {
		return step, "", true // a product here means nothing
	}
	if strings.TrimSpace(req.ProductSlug) == "" {
		return step, "", step != salesfunnel.ShopStepProductView
	}
	slug, ok = shop.NormalizeSlug(req.ProductSlug)
	if !ok || !storableText(slug) {
		return "", "", false
	}
	return step, slug, true
}

// storableText is false for text PostgreSQL refuses: it names no row, and the
// refusal must not look like a broken database.
func storableText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// HandlePublicFunnel counts one step of the storefront's funnel.
func (h *Handler) HandlePublicFunnel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.o.FunnelQueries == nil {
		h.funnelUnavailable(w, r)
		return
	}
	var req shopFunnelRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, salesfunnel.MaxBodyBytes))
	err := dec.Decode(&req)
	if err == nil {
		if _, tail := dec.Token(); !errors.Is(tail, io.EOF) {
			err = errors.New("more than one JSON value")
		}
	}
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "shop_funnel.invalid_body", "Send a JSON object.")
		return
	}
	step, productSlug, ok := parseShopFunnelRequest(req)
	orgSlug := chi.URLParam(r, "org_slug")
	if !ok || !storableText(orgSlug) {
		// Not counted, and not told why.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if h.o.TrackLimit != nil {
		if allowed, retry := h.o.TrackLimit(salesfunnel.ShopLimitKey(orgSlug), h.clientIP(r)); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, retry)))
			writeErr(w, r, http.StatusTooManyRequests, "shop_funnel.rate_limited", "Too many requests. Wait one minute and try again.")
			return
		}
	}

	ctx := r.Context()
	sf, err := h.o.Service.StorefrontBySlug(ctx, orgSlug)
	if errors.Is(err, shop.ErrShopNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		h.o.Logger.Error("shop funnel: resolving the shop failed", slog.String("error", err.Error()))
		h.funnelUnavailable(w, r)
		return
	}
	org := sf.Org.ID
	var productID *uuid.UUID
	if productSlug != "" {
		id, err := h.o.FunnelQueries.GetShopFunnelProductID(ctx, org, productSlug)
		if errors.Is(err, pgx.ErrNoRows) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			h.o.Logger.Error("shop funnel: resolving the product failed",
				slog.String("org_id", org.String()), slog.String("error", err.Error()))
			h.funnelUnavailable(w, r)
			return
		}
		productID = &id
	}

	zone := shop.Timezone(sf.Settings.ShopSettingsRow)
	ua := r.UserAgent()
	hit := gen.RecordShopFunnelHitParams{
		OrgID:       org,
		Day:         pagestats.Day(time.Now(), zone),
		Step:        step,
		UTMSource:   pagestats.CleanUTM(req.UTMSource),
		UTMCampaign: pagestats.CleanUTM(req.UTMCampaign),
		Suspect:     pagestats.IsSuspectAgent(ua),
		MaxUTMPairs: pagestats.MaxUTMPairsPerDay,
	}
	// first reports whether this visitor's count is new today, and remembers
	// how to undo it should the write fail.
	ip := h.clientIP(r)
	var undo []func()
	first := func(product string) bool {
		if h.o.FunnelDedupe == nil {
			return true
		}
		parts := []string{"shop", org.String(), hit.Day.Format("2006-01-02"), step, hit.UTMSource, hit.UTMCampaign, product} // allow:timeformat: a calendar date
		if h.o.FunnelDedupe.SeenToday(ip, ua, parts...) {
			return false
		}
		undo = append(undo, func() { h.o.FunnelDedupe.Forget(ip, ua, parts...) })
		return true
	}
	hit.Funnel = first("")
	if productID != nil && first(productID.String()) {
		hit.ProductID = productID
	}
	if !hit.Funnel && hit.ProductID == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := h.o.FunnelQueries.RecordShopFunnelHit(ctx, hit); err != nil {
		for _, f := range undo {
			f()
		}
		// The log line names the shop only: never the address or the agent.
		h.o.Logger.Error("shop funnel: record failed",
			slog.String("org_id", org.String()), slog.String("error", err.Error()))
		h.funnelUnavailable(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) funnelUnavailable(w http.ResponseWriter, r *http.Request) {
	writeErr(w, r, http.StatusServiceUnavailable, "shop_funnel.unavailable", "We could not count this step. Try again in a minute.")
}
