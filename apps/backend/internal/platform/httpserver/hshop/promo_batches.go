package hshop

// promo_batches.go - the organization's one-time promo codes for goods
// (shop/promo_batch.go, migration 0251):
//
//	GET  /v1/organizations/{org_id}/shop/promo-batches                       shop.read
//	POST /v1/organizations/{org_id}/shop/promo-batches                       shop.manage
//	POST /v1/organizations/{org_id}/shop/promo-batches/{batch_id}/deactivate shop.manage
//	GET  /v1/organizations/{org_id}/shop/promo-batches/{batch_id}/codes.csv  shop.manage
//
// The CSV is under shop.manage, not shop.read: the codes are money, a person
// who may only look at the shop must not be able to take them.

import (
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/csvexport"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func promoBatchIDs(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, bool) {
	org, ok := orgID(w, r)
	if !ok {
		return org, uuid.Nil, false
	}
	id, ok := pathID(w, r, "batch_id", shop.ErrPromoBatchNotFound)
	return org, id, ok
}

// HandleListPromoBatches serves GET .../shop/promo-batches.
func (h *Handler) HandleListPromoBatches(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	items, now, err := h.o.Service.ListPromoBatches(r.Context(), org)
	if err != nil {
		h.fail(w, r, "list promo batches", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "server_now": now})
}

// HandleCreatePromoBatch serves POST .../shop/promo-batches: generated codes,
// or the partner's own `codes` list, and an optional loss guard
// `min_order_after_discount_minor`. 201 answers the batch plus
// `accepted_codes` and `rejected_codes`; a code the organization already has
// is 409 shop.promo_codes_conflict (details.codes) and nothing is written.
func (h *Handler) HandleCreatePromoBatch(w http.ResponseWriter, r *http.Request) {
	org, ok := orgID(w, r)
	if !ok {
		return
	}
	var in shop.PromoBatchInput
	if !readBody(w, r, &in, false) {
		return
	}
	var createdBy *uuid.UUID
	if actor, ok := auth.ActorFromContext(r.Context()); ok && actor.Type == auth.ActorTypeUser {
		if id, err := uuid.Parse(actor.ID); err == nil {
			createdBy = &id
		}
	}
	batch, err := h.o.Service.CreatePromoBatch(r.Context(), org, createdBy, in)
	if err != nil {
		h.fail(w, r, "create promo batch", err)
		return
	}
	// The audit row never carries the codes themselves: they are money.
	h.writeAudit(r, "v1.shop.promo_batch.create", "shop_promo_batch", batch.ID.String(), org, map[string]any{
		"discount_pct": batch.DiscountPct, "code_count": batch.CodeCount,
		"own_codes": in.Codes != nil, "rejected_count": len(batch.RejectedCodes),
		"min_order_after_discount_minor": batch.MinOrderAfterDiscountMinor,
	})
	httputil.WriteJSON(w, http.StatusCreated, batch)
}

// HandleDeactivatePromoBatch serves POST .../promo-batches/{batch_id}/deactivate.
func (h *Handler) HandleDeactivatePromoBatch(w http.ResponseWriter, r *http.Request) {
	org, id, ok := promoBatchIDs(w, r)
	if !ok {
		return
	}
	batch, err := h.o.Service.DeactivatePromoBatch(r.Context(), org, id)
	if err != nil {
		h.fail(w, r, "deactivate promo batch", err)
		return
	}
	h.writeAudit(r, "v1.shop.promo_batch.deactivate", "shop_promo_batch", batch.ID.String(), org, nil)
	httputil.WriteJSON(w, http.StatusOK, batch)
}

// HandlePromoBatchCSV serves GET .../promo-batches/{batch_id}/codes.csv: one
// row per code with its state, the paid order that used it and when. The
// platform's CSV writer applies the spreadsheet-injection rules.
func (h *Handler) HandlePromoBatchCSV(w http.ResponseWriter, r *http.Request) {
	org, id, ok := promoBatchIDs(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	batch, lines, err := h.o.Service.PromoBatchCodes(ctx, org, id)
	if err != nil {
		h.fail(w, r, "promo batch csv", err)
		return
	}
	loc := time.UTC
	if st, err := h.o.Service.GetSettings(ctx, org); err == nil {
		if l, err := time.LoadLocation(shop.Timezone(st.ShopSettingsRow)); err == nil {
			loc = l
		}
	}
	locale := csvexport.LocaleFromRequest(r)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="promo-codes-%s.csv"`, batch.ID.String()[:8]))
	w.Header().Set("Cache-Control", "no-store")
	cw := csvexport.NewWriter(w)
	if err := cw.WriteHeader(csvexport.Header(locale,
		csvexport.ColPromoCode, csvexport.ColCodeState, csvexport.ColOrderNumber, csvexport.ColUsedAt)); err != nil {
		return
	}
	for _, l := range lines {
		order := csvexport.Cell{}
		if l.OrderNumber != nil {
			order = csvexport.Number(*l.OrderNumber)
		}
		if err := cw.WriteRow(csvexport.Text(l.Code), csvexport.Text(l.State), order, csvexport.DateTimePtr(l.UsedAt, loc)); err != nil {
			return
		}
	}
	h.writeAudit(r, "v1.shop.promo_batch.export", "shop_promo_batch", batch.ID.String(), org, map[string]any{"rows": len(lines)})
	_ = cw.Flush()
}
