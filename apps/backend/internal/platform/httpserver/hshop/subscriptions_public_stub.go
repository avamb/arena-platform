// subscriptions_public_stub.go - 501 stubs of the buyer's subscription routes
// under /v1/public/shop (spec 73 §8.2, stage S6a). Stage S6b replaces this file
// with subscriptions_public.go; the method names stay.

package hshop

import (
	"net/http"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

func subscriptionPublicStub(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusNotImplemented, httputil.ErrorEnvelope(
		"shop_subscription.not_implemented", "shop subscriptions are not available yet", r))
}

// HandlePublicSubscriptionPlan will serve GET .../{org_slug}/subscription-plans/{plan_slug}.
func (h *Handler) HandlePublicSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandlePublicSubscribe will serve POST .../{org_slug}/subscriptions.
func (h *Handler) HandlePublicSubscribe(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandlePublicSubscriptionLoginLink will serve POST .../{org_slug}/subscriptions/link.
func (h *Handler) HandlePublicSubscriptionLoginLink(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandlePublicSubscriptionSession will serve POST .../subscriptions/session.
func (h *Handler) HandlePublicSubscriptionSession(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleGetMySubscription will serve GET .../subscription.
func (h *Handler) HandleGetMySubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleSkipMyCycle will serve POST .../subscription/cycles/{cycle_id}/skip.
func (h *Handler) HandleSkipMyCycle(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleUnskipMyCycle will serve POST .../subscription/cycles/{cycle_id}/unskip.
func (h *Handler) HandleUnskipMyCycle(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleCancelMySubscription will serve POST .../subscription/cancel.
func (h *Handler) HandleCancelMySubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleRequestMySubscriptionCode will serve POST .../subscription/code.
func (h *Handler) HandleRequestMySubscriptionCode(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandlePutMySubscriptionItems will serve PUT .../subscription/items.
func (h *Handler) HandlePutMySubscriptionItems(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandlePutMySubscriptionAddress will serve PUT .../subscription/address.
func (h *Handler) HandlePutMySubscriptionAddress(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleAddMySubscriptionCard will serve POST .../subscription/card.
func (h *Handler) HandleAddMySubscriptionCard(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleDeleteMyOldCard will serve DELETE .../subscription/card/old.
func (h *Handler) HandleDeleteMyOldCard(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleResumeMySubscription will serve POST .../subscription/resume.
func (h *Handler) HandleResumeMySubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandlePayMySubscriptionNow will serve POST .../subscription/pay-now.
func (h *Handler) HandlePayMySubscriptionNow(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}

// HandleRevokeMySubscriptionLinks will serve POST .../subscription/revoke-links.
func (h *Handler) HandleRevokeMySubscriptionLinks(w http.ResponseWriter, r *http.Request) {
	subscriptionPublicStub(w, r)
}
