// subscriptions_org_stub.go - 501 stubs of the organizer's subscription routes
// under /v1/organizations/{org_id}/shop (spec 73 §9, stage S6a). The router
// has already checked membership of {org_id} and the shop module; stage S8a
// replaces this file with subscriptions_org.go and must load every row by
// (id, org_id). The method names stay.

package hshop

import (
	"net/http"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

func subscriptionOrgStub(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusNotImplemented, httputil.ErrorEnvelope(
		"shop_subscription.not_implemented", "shop subscriptions are not available yet", r))
}

// HandleListSubscriptionPlans will serve GET .../subscription-plans.
func (h *Handler) HandleListSubscriptionPlans(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleCreateSubscriptionPlan will serve POST .../subscription-plans.
func (h *Handler) HandleCreateSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleGetSubscriptionPlan will serve GET .../subscription-plans/{plan_id}.
func (h *Handler) HandleGetSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandlePatchSubscriptionPlan will serve PATCH .../subscription-plans/{plan_id}.
func (h *Handler) HandlePatchSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleListSubscriptions will serve GET .../subscriptions.
func (h *Handler) HandleListSubscriptions(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleSearchSubscriptions will serve POST .../subscriptions/search.
func (h *Handler) HandleSearchSubscriptions(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleUpcomingSubscriptions will serve GET .../subscriptions/upcoming.
func (h *Handler) HandleUpcomingSubscriptions(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleSubscriptionsCSV will serve GET .../subscriptions.csv.
func (h *Handler) HandleSubscriptionsCSV(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleSubscriptionsXLSX will serve GET .../subscriptions.xlsx.
func (h *Handler) HandleSubscriptionsXLSX(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleGetSubscription will serve GET .../subscriptions/{subscription_id}.
func (h *Handler) HandleGetSubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleCancelSubscription will serve POST .../subscriptions/{subscription_id}/cancel.
func (h *Handler) HandleCancelSubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandlePauseSubscription will serve POST .../subscriptions/{subscription_id}/pause.
func (h *Handler) HandlePauseSubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleResumeSubscription will serve POST .../subscriptions/{subscription_id}/resume.
func (h *Handler) HandleResumeSubscription(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleSkipSubscriptionCycle will serve POST .../cycles/{cycle_id}/skip.
func (h *Handler) HandleSkipSubscriptionCycle(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleSubscriptionCyclePayLink will serve POST .../cycles/{cycle_id}/pay-link.
func (h *Handler) HandleSubscriptionCyclePayLink(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleRetrySubscriptionCycle will serve POST .../cycles/{cycle_id}/retry.
func (h *Handler) HandleRetrySubscriptionCycle(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleReplaceSubscriptionCycleItem will serve POST .../cycles/{cycle_id}/replace-item.
func (h *Handler) HandleReplaceSubscriptionCycleItem(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleResolveSubscriptionCharge will serve POST .../subscription-charges/{charge_id}/resolve.
func (h *Handler) HandleResolveSubscriptionCharge(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandleMarkSubscriptionChargeNotSent will serve POST .../subscription-charges/{charge_id}/mark-not-sent.
func (h *Handler) HandleMarkSubscriptionChargeNotSent(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandlePutSubscriptionItems will serve PUT .../subscriptions/{subscription_id}/items.
func (h *Handler) HandlePutSubscriptionItems(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}

// HandlePutSubscriptionAddress will serve PUT .../subscriptions/{subscription_id}/address.
func (h *Handler) HandlePutSubscriptionAddress(w http.ResponseWriter, r *http.Request) {
	subscriptionOrgStub(w, r)
}
