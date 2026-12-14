package hshop

// event_offers.go — GET|PUT /v1/organizations/{org_id}/events/{event_id}/shop-offers
// (spec 71 section 5): the shop products an event sells with its tickets.
// The mount checks event.update and shop.read in the path organization; the
// event itself is checked here (a foreign or unknown event answers 404
// event.not_found). GET also answers while the shop module is closed, so the
// organizer sees why the offers do not sell; PUT needs the module.

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

type eventOfferProductJSON struct {
	Title  string  `json:"title"`
	Slug   string  `json:"slug"`
	Status string  `json:"status"`
	Kind   string  `json:"kind"`
	Image  *string `json:"image"`
}

type eventOfferVariantJSON struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	PriceMinor int64  `json:"price_minor"`
	// Available is shop.Available: -1 for a variant that does not track stock.
	Available int `json:"available"`
}

type eventOfferJSON struct {
	ProductID        string                  `json:"product_id"`
	Position         int32                   `json:"position"`
	MaxPerOrder      int32                   `json:"max_per_order"`
	CutoffMinutes    int32                   `json:"cutoff_minutes"`
	Product          eventOfferProductJSON   `json:"product"`
	Variants         []eventOfferVariantJSON `json:"variants"`
	Sellable         bool                    `json:"sellable"`
	UnsellableReason *string                 `json:"unsellable_reason"`
}

type eventOffersJSON struct {
	Version  string           `json:"version"`
	Offers   []eventOfferJSON `json:"offers"`
	Currency string           `json:"currency"`
}

func (h *Handler) toEventOffersJSON(ctx context.Context, v shop.EventOffers) eventOffersJSON {
	out := eventOffersJSON{Version: v.Version, Currency: v.Currency, Offers: make([]eventOfferJSON, 0, len(v.Offers))}
	for _, o := range v.Offers {
		item := eventOfferJSON{
			ProductID: o.ProductID.String(), Position: o.Position, MaxPerOrder: o.MaxPerOrder, CutoffMinutes: o.CutoffMinutes,
			Product: eventOfferProductJSON{
				Title: o.Product.Title, Slug: o.Product.Slug, Status: o.Product.Status, Kind: o.Product.Kind,
			},
			Variants: make([]eventOfferVariantJSON, 0, len(o.Variants)),
			Sellable: o.Sellable,
		}
		if o.Product.DeletedAt != nil {
			// A deleted product reads as archived to the organizer.
			item.Product.Status = shop.ProductArchived
		}
		if len(o.Images) > 0 && h.o.MediaURL != nil {
			if url := h.o.MediaURL(ctx, o.Images[0].MediaID); url != "" {
				item.Product.Image = &url
			}
		}
		for _, vr := range o.Variants {
			price := shop.PriceAt(vr, v.Pricing.Sales, v.Pricing.ServerNow)
			item.Variants = append(item.Variants, eventOfferVariantJSON{
				ID: vr.ID.String(), Title: vr.Title, PriceMinor: price.PriceMinor, Available: shop.Available(vr),
			})
		}
		if o.UnsellableReason != "" {
			reason := o.UnsellableReason
			item.UnsellableReason = &reason
		}
		out.Offers = append(out.Offers, item)
	}
	return out
}

// writeEventOffers answers the list with its version as the ETag.
func (h *Handler) writeEventOffers(w http.ResponseWriter, r *http.Request, v shop.EventOffers) {
	w.Header().Set("ETag", `"`+v.Version+`"`)
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, h.toEventOffersJSON(r.Context(), v))
}

// HandleGetEventOffers serves GET .../events/{event_id}/shop-offers.
func (h *Handler) HandleGetEventOffers(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	event, ok := pathID(w, r, "event_id", shop.ErrEventNotFound)
	if !ok {
		return
	}
	v, err := h.o.Service.ListEventOffers(r.Context(), org, event)
	if err != nil {
		h.fail(w, r, "read event offers", err)
		return
	}
	h.writeEventOffers(w, r, v)
}

type eventOfferBody struct {
	ProductID     string `json:"product_id"`
	MaxPerOrder   *int   `json:"max_per_order"`
	CutoffMinutes *int   `json:"cutoff_minutes"`
}

type eventOffersBody struct {
	Offers  []eventOfferBody `json:"offers"`
	Version *string          `json:"version"`
}

// HandlePutEventOffers serves PUT .../events/{event_id}/shop-offers: the
// whole list, guarded by If-Match (or the body's version).
func (h *Handler) HandlePutEventOffers(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	event, ok := pathID(w, r, "event_id", shop.ErrEventNotFound)
	if !ok {
		return
	}
	var b eventOffersBody
	if !readBody(w, r, &b, false) {
		return
	}
	if b.Offers == nil {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "send offers as a list, [] to remove every offer")
		return
	}
	in := make([]shop.EventOfferInput, 0, len(b.Offers))
	for _, o := range b.Offers {
		id, err := uuid.Parse(strings.TrimSpace(o.ProductID))
		if err != nil {
			writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "product_id must be a UUID")
			return
		}
		in = append(in, shop.EventOfferInput{ProductID: id, MaxPerOrder: o.MaxPerOrder, CutoffMinutes: o.CutoffMinutes})
	}
	specs, err := shop.NormalizeEventOffers(in)
	if err != nil {
		h.fail(w, r, "check event offers", err)
		return
	}
	version := r.Header.Get("If-Match")
	if shop.NormalizeVersion(version) == "" && b.Version != nil {
		version = *b.Version
	}
	v, err := h.o.Service.ReplaceEventOffers(r.Context(), org, event, version, specs)
	if err != nil {
		h.fail(w, r, "replace event offers", err)
		return
	}
	ids := make([]string, 0, len(specs))
	for _, sp := range specs {
		ids = append(ids, sp.ProductID.String())
	}
	h.writeAudit(r, "v1.shop.event_offers.replace", "event", event.String(), org,
		map[string]any{"product_ids": ids, "offers": len(specs), "version": v.Version})
	h.writeEventOffers(w, r, v)
}
