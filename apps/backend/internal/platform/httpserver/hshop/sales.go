package hshop

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func saleIDs(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	org, ok := orgID(w, r)
	if !ok {
		return org, uuid.Nil, false
	}
	id, ok := pathID(w, r, "sale_id", shop.ErrSaleNotFound)
	return org, id, ok
}

func (h *Handler) HandleListSales(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	pricing, err := h.o.Service.ListSales(r.Context(), org, r.URL.Query().Get("status"))
	if err != nil {
		h.fail(w, r, "list sales", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": pricing.Sales, "server_now": pricing.ServerNow})
}

func (h *Handler) HandleGetSale(w http.ResponseWriter, r *http.Request) {
	org, id, ok := saleIDs(w, r)
	if !ok {
		return
	}
	sale, err := h.o.Service.GetSale(r.Context(), org, id)
	if err != nil {
		h.fail(w, r, "get sale", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, sale)
}

func (h *Handler) HandleSalePreview(w http.ResponseWriter, r *http.Request) {
	org, id, ok := saleIDs(w, r)
	if !ok {
		return
	}
	items, err := h.o.Service.PreviewSale(r.Context(), org, id)
	if err != nil {
		h.fail(w, r, "preview sale", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

type saleWriteVersion struct {
	Version int  `json:"version"`
	Confirm bool `json:"confirm"`
}

type saleUpdateBody struct {
	shop.SaleInput
	saleWriteVersion
}

func (h *Handler) SaleMutation(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var org uuid.UUID
		var ok bool
		change := shop.SaleChange{Action: action, Audit: h.saleAudit(r)}
		if action == "create" {
			org, ok = orgID(w, r)
		} else {
			org, change.ID, ok = saleIDs(w, r)
		}
		if !ok || !readSaleChange(w, r, &change) {
			return
		}
		sale, err := h.o.Service.ChangeSale(r.Context(), org, change)
		if err != nil {
			h.fail(w, r, action+" sale", err)
			return
		}
		switch action {
		case "create", "duplicate":
			httputil.WriteJSON(w, http.StatusCreated, sale)
		case "delete":
			w.WriteHeader(http.StatusNoContent)
		default:
			httputil.WriteJSON(w, http.StatusOK, sale)
		}
	}
}

func readSaleChange(w http.ResponseWriter, r *http.Request, change *shop.SaleChange) bool {
	switch change.Action {
	case "create":
		change.Input.ShowCountdown = true
		return readBody(w, r, &change.Input, false)
	case "publish":
		var body saleWriteVersion
		if !readBody(w, r, &body, false) {
			return false
		}
		change.Version, change.Confirm = body.Version, body.Confirm
	case "update":
		var raw json.RawMessage
		if !readBody(w, r, &raw, false) {
			return false
		}
		var body *saleUpdateBody
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || body == nil {
			writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "Check the sale field names and types.")
			return false
		}
		change.Version, change.Confirm = body.Version, body.Confirm
		change.Patch = func(in *shop.SaleInput) error {
			// Decode into an independent copy. JSON may reuse slice and pointer
			// storage, which would otherwise change the pre-edit values.
			stored, err := json.Marshal(in)
			if err != nil {
				return err
			}
			var patched saleUpdateBody
			if err := json.Unmarshal(stored, &patched.SaleInput); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &patched); err != nil {
				return err
			}
			*in = patched.SaleInput
			return nil
		}
	default:
		return true
	}
	if change.Version < 1 {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"shop.sale_invalid", "Send the current sale version.", r, map[string]any{"field": "version"}))
		return false
	}
	return true
}

func (h *Handler) saleAudit(r *http.Request) shop.SaleAudit {
	ctx := r.Context()
	actor, _ := auth.ActorFromContext(ctx)
	fields := shop.SaleAudit{Writer: h.o.Audit, Event: audit.Event{
		ActorType: "user", RequestID: logging.RequestID(ctx), TraceID: logging.TraceID(ctx),
		IP: httputil.ExtractClientIP(r),
	}}
	if id, err := uuid.Parse(actor.ID); err == nil {
		fields.Event.ActorID = id.String()
		if actor.Type == auth.ActorTypeUser {
			fields.CreatedBy = &id
		}
	}
	return fields
}

func cacheSalePricing(w http.ResponseWriter, pricing shop.SalePricing, elapsed time.Duration) {
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(pricing.MaxAge(elapsed)))
}

func (h *Handler) HandlePublicSale(w http.ResponseWriter, r *http.Request) {
	if h.limited(w, r, "") {
		return
	}
	ctx := r.Context()
	sf, err := h.o.Service.StorefrontBySlug(ctx, chi.URLParam(r, "org_slug"))
	if err != nil {
		h.fail(w, r, "public sale storefront", err)
		return
	}
	sale, pricing, err := h.o.Service.PublicSale(ctx, sf.Org.ID, chi.URLParam(r, "page_slug"))
	if err != nil {
		h.fail(w, r, "public sale page", err)
		return
	}
	ps, err := h.o.Service.ListProducts(ctx, sf.Org.ID, shop.ProductActive)
	if err != nil {
		h.fail(w, r, "public sale products", err)
		return
	}
	products := make([]publicProductJSON, 0)
	for _, p := range ps {
		p.Variants = sale.PageVariants(p.Variants)
		if len(p.Variants) != 0 || sale.Scope == "all" {
			products = append(products, h.toPublicProduct(ctx, p, sf.Settings.MaxLineQty, pricing))
		}
	}
	status := sale.Status
	if status == "stopped" {
		status = "ended"
	}
	// The organizer's internal sale.Title never leaves the server: an empty page_title
	// lets the storefront show its own generic heading.
	title := sale.PageTitle
	var imageURL *string
	if sale.PageImageMediaID != nil && h.o.MediaURL != nil {
		if url := h.o.MediaURL(ctx, *sale.PageImageMediaID); url != "" {
			imageURL = &url
		}
	}
	// This page can change when another sale begins, ends or is stopped.
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"title": title, "body_html": sale.PageBody, "image_url": imageURL,
		"status": status, "starts_at": sale.StartsAt, "ends_at": sale.EndsAt, "server_now": pricing.ServerNow,
		"next_price_change_at": pricing.NextPriceChangeAt(),
		"currency":             sf.Settings.Currency, "show_countdown": sale.ShowCountdown, "products": products,
	})
}
