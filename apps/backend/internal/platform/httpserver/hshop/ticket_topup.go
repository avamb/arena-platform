package hshop

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func (h *Handler) HandleTicketTopUpCatalog(w http.ResponseWriter, r *http.Request, sess mytickets.Session, orderID uuid.UUID) {
	catalog, err := h.o.Service.TicketTopUpCatalog(r.Context(), sess, orderID)
	if err != nil {
		h.fail(w, r, "ticket top-up catalog", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, catalog)
}

func (h *Handler) HandleTicketTopUpCheckout(w http.ResponseWriter, r *http.Request, sess mytickets.Session, orderID uuid.UUID) {
	var b struct {
		Items []struct {
			VariantID uuid.UUID `json:"variant_id"`
			Qty       int       `json:"qty"`
		} `json:"items"`
		AgeConfirmed          bool   `json:"age_confirmed"`
		ExpectedSubtotalMinor *int64 `json:"expected_subtotal_minor"`
		ReturnURL             string `json:"return_url"`
	}
	if !readBody(w, r, &b, false) {
		return
	}
	if b.ExpectedSubtotalMinor == nil {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_subtotal", "Confirm the subtotal before paying.")
		return
	}
	ctx := r.Context()
	sf, err := h.o.Service.TicketTopUpStore(ctx, sess, orderID)
	if err != nil {
		h.fail(w, r, "ticket top-up checkout", err)
		return
	}
	if h.checkoutLimited(w, r, checkoutShopKey(sf.Org.Slug)) {
		return
	}
	policy := h.o.ReturnPolicy
	if policy.Fallback != "" {
		policy.Fallback = strings.TrimRight(policy.Fallback, "/") + "/my-tickets"
	}
	returnBase, ready := policy.Resolve(b.ReturnURL)
	var channelID uuid.UUID
	if ready == nil {
		channelID, ready = h.paymentChannel(ctx, sf)
	}
	in := shop.CheckoutInput{
		AgeConfirmed: b.AgeConfirmed, ExpectedSubtotalMinor: b.ExpectedSubtotalMinor,
		HoldFor: h.o.Window + h.o.Grace, PaymentReady: ready, ChannelID: channelID,
		ClientKeyHash: h.clientKeyHash(r),
	}
	for _, line := range b.Items {
		in.Items = append(in.Items, shop.CheckoutItem{VariantID: line.VariantID, Qty: line.Qty})
	}
	placed, err := h.o.Service.PlaceTicketTopUp(ctx, sess, orderID, in)
	if err != nil {
		h.fail(w, r, "ticket top-up checkout", err)
		return
	}
	locale := ""
	if placed.Order.BuyerLocale != nil {
		locale = *placed.Order.BuyerLocale
	}
	h.startPlacedPayment(w, r, sf, channelID, returnBase, locale, placed)
}
