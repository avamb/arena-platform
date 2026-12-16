// subscriptions_org.go - the organizer's changes to shop subscriptions under
// /v1/organizations/{org_id}/shop (spec 08_architecture/73 §9, stage S8a).
// The router has already checked the permission (shop.manage; the money
// routes also refund.create + refund.approve and the password step-up) and
// the shop module; every handler loads its plan, subscription, cycle or
// attempt by (id, org_id), so a row of another organization answers 404
// shop_subscription.not_found. No money is decided here: every change goes
// through the core (shopsub), and each one that committed writes an audit
// record. Changes of a row carry If-Match (the version the editor loaded);
// actions on the subscriber's behalf carry a reason.

package hshop

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

// ChannelOperator is the journal channel of the organizer's changes.
const ChannelOperator = "operator"

// Audit actions of the organizer's subscription routes.
const (
	auditSubPlanCreate   = "v1.shop.subscription_plan.create"
	auditSubPlanUpdate   = "v1.shop.subscription_plan.update"
	auditSubCancel       = "v1.shop.subscription.cancel"
	auditSubPause        = "v1.shop.subscription.pause"
	auditSubResume       = "v1.shop.subscription.resume"
	auditSubSkip         = "v1.shop.subscription.skip"
	auditSubPayLink      = "v1.shop.subscription.pay_link"
	auditSubRetry        = "v1.shop.subscription.retry"
	auditSubReplaceItem  = "v1.shop.subscription.replace_item"
	auditSubItems        = "v1.shop.subscription.items"
	auditSubAddress      = "v1.shop.subscription.address"
	auditSubChargeSolve  = "v1.shop.subscription_charge.resolve"
	auditSubChargeUnsent = "v1.shop.subscription_charge.mark_not_sent"
	auditSubChargeAck    = "v1.shop.subscription_charge.acknowledge_refund"
)

// errReasonRequired: an action on the subscriber's behalf names why.
var errReasonRequired = &shopsub.Error{Status: http.StatusUnprocessableEntity, Code: "shop_subscription.reason_required",
	Message: "this change needs a reason"}

// operatorActor is the calling member as the journal's actor.
func operatorActor(r *http.Request) shopsub.Actor {
	a := shopsub.Actor{Type: shopsub.ActorOperator}
	if actor, ok := auth.ActorFromContext(r.Context()); ok {
		a.ID = actor.ID
	}
	return a
}

// reasonOf trims a reason; false after answering 422 when it is empty or
// longer than 2000 characters.
func (h *Handler) reasonOf(w http.ResponseWriter, r *http.Request, raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len([]rune(s)) > 2000 {
		h.subFail(w, r, "reason", errReasonRequired)
		return "", false
	}
	return s, true
}

// subWithVersion loads {subscription_id} of the organization and compares
// If-Match with its version; false after answering.
func (h *Handler) subWithVersion(w http.ResponseWriter, r *http.Request) (uuid.UUID, gen.ShopSubscriptionRow, int32, bool) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return org, gen.ShopSubscriptionRow{}, 0, false
	}
	sub, ok := h.loadOrgSub(w, r, org)
	if !ok {
		return org, sub, 0, false
	}
	v, ok := versionOf(w, r)
	if !ok {
		return org, sub, 0, false
	}
	if v != sub.Version {
		h.subFail(w, r, "version", shopsub.ErrVersionConflict)
		return org, sub, 0, false
	}
	return org, sub, v, true
}

// done audits a committed change and answers the subscription.
func (h *Handler) done(w http.ResponseWriter, r *http.Request, org, subID uuid.UUID, action string, meta map[string]any) {
	h.writeAudit(r, action, "shop_subscription", subID.String(), org, meta)
	h.answerDetail(w, r, org, subID)
}

// ─────────────────────────────────────────────────────────────────────────────
// Plans
// ─────────────────────────────────────────────────────────────────────────────

func int16s(v []int) ([]int16, bool) {
	out := make([]int16, 0, len(v))
	for _, x := range v {
		if x < -32768 || x > 32767 {
			return nil, false
		}
		out = append(out, int16(x))
	}
	return out, true
}

func smallInt(v int) (int16, bool) {
	if v < -32768 || v > 32767 {
		return 0, false
	}
	return int16(v), true
}

func uuidsOf(v []openapi_types.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(v))
	for _, x := range v {
		out = append(out, uuid.UUID(x))
	}
	return out
}

// mergePlanFields applies the given fields of a create or a change to p;
// present tells whether min_age / gift_variant_id were in the body (null
// clears them). The field name of a value that does not fit is returned.
func mergePlanFields(p *gen.ShopSubscriptionPlanRow, f openapi.ShopSubscriptionPlanFields, present map[string]bool) string {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	set(&p.Slug, f.Slug)
	set(&p.Title, f.Title)
	if f.Description != nil {
		p.Description = *f.Description
	}
	set(&p.State, f.State)
	if f.Currency != nil {
		p.Currency = strings.ToUpper(strings.TrimSpace(*f.Currency))
	}
	set(&p.Timezone, f.Timezone)
	set(&p.ReceiptMode, f.ReceiptMode)
	if f.TermsText != nil {
		p.TermsText = *f.TermsText
	}
	if f.ShippingFeeMinor != nil {
		p.ShippingFeeMinor = *f.ShippingFeeMinor
	}
	if f.MaxCycleMinor != nil {
		p.MaxCycleMinor = *f.MaxCycleMinor
	}
	if f.ShipCountries != nil {
		p.ShipCountries = make([]string, 0, len(*f.ShipCountries))
		for _, c := range *f.ShipCountries {
			p.ShipCountries = append(p.ShipCountries, strings.ToUpper(strings.TrimSpace(c)))
		}
	}
	type small struct {
		name string
		src  *int
		dst  *int16
	}
	for _, s := range []small{{"charge_hour_local", f.ChargeHourLocal, &p.ChargeHourLocal},
		{"max_skips_per_year", f.MaxSkipsPerYear, &p.MaxSkipsPerYear}, {"skip_notice_days", f.SkipNoticeDays, &p.SkipNoticeDays},
		{"link_days", f.LinkDays, &p.LinkDays}, {"token_keep_days", f.TokenKeepDays, &p.TokenKeepDays}} {
		if s.src == nil {
			continue
		}
		v, ok := smallInt(*s.src)
		if !ok {
			return s.name
		}
		*s.dst = v
	}
	if f.BoxSizes != nil {
		v, ok := int16s(*f.BoxSizes)
		if !ok {
			return "box_sizes"
		}
		p.BoxSizes = v
	}
	if f.RetryDays != nil {
		v, ok := int16s(*f.RetryDays)
		if !ok {
			return "retry_days"
		}
		p.RetryDays = v
	}
	if present["min_age"] {
		p.MinAge = nil
		if f.MinAge != nil {
			v, ok := smallInt(*f.MinAge)
			if !ok {
				return "min_age"
			}
			p.MinAge = &v
		}
	}
	if present["gift_variant_id"] {
		p.GiftVariantID = nil
		if f.GiftVariantId != nil {
			id := uuid.UUID(*f.GiftVariantId)
			p.GiftVariantID = &id
		}
	}
	return ""
}

// planBody reads a plan body strictly, with the members it carried.
func planBody(w http.ResponseWriter, r *http.Request) (openapi.ShopSubscriptionPlanFields, map[string]bool, bool) {
	var f openapi.ShopSubscriptionPlanFields
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(raw) > maxBodyBytes || strings.TrimSpace(string(raw)) == "" {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "send the plan as a JSON object")
		return f, nil, false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var members map[string]json.RawMessage
	if err := dec.Decode(&f); err != nil || dec.More() || json.Unmarshal(raw, &members) != nil {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body",
			"the request body is not valid JSON for this route, check the field names and types")
		return f, nil, false
	}
	present := make(map[string]bool, len(members))
	for k := range members {
		present[k] = true
	}
	return f, present, true
}

func (h *Handler) planRefused(w http.ResponseWriter, r *http.Request, field string) {
	h.subFail(w, r, "plan", &shopsub.Error{Status: shopsub.ErrInvalidPlan.Status, Code: shopsub.ErrInvalidPlan.Code,
		Message: shopsub.ErrInvalidPlan.Message, Details: map[string]any{"field": field}})
}

// HandleCreateSubscriptionPlan serves POST .../subscription-plans.
func (h *Handler) HandleCreateSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	f, present, ok := planBody(w, r)
	if !ok {
		return
	}
	if f.Slug == nil || f.Title == nil || f.Currency == nil || f.Timezone == nil || f.MaxCycleMinor == nil {
		writeErr(w, r, http.StatusBadRequest, "shop.invalid_body", "slug, title, currency, timezone and max_cycle_minor are required")
		return
	}
	p := gen.ShopSubscriptionPlanRow{OrgID: org, State: shopsub.PlanDraft, BoxSizes: []int16{3, 6, 12}, ChargeHourLocal: 10,
		ShipCountries: []string{"IL"}, MaxSkipsPerYear: 2, SkipNoticeDays: 3, RetryDays: []int16{2, 4}, LinkDays: 5,
		TokenKeepDays: 30, ReceiptMode: "allpay"}
	if bad := mergePlanFields(&p, f, present); bad != "" {
		h.planRefused(w, r, bad)
		return
	}
	var ids []uuid.UUID
	if f.VariantIds != nil {
		ids = uuidsOf(*f.VariantIds)
	}
	row, err := h.subs.CreatePlan(r.Context(), shopsub.PlanInput{Plan: p, VariantIDs: ids})
	if err != nil {
		h.subFail(w, r, "plan", err)
		return
	}
	h.writeAudit(r, auditSubPlanCreate, "shop_subscription_plan", row.ID.String(), org,
		map[string]any{"slug": row.Slug, "state": row.State})
	h.answerPlan(w, r, row, http.StatusCreated)
}

// HandlePatchSubscriptionPlan serves PATCH .../subscription-plans/{plan_id}.
func (h *Handler) HandlePatchSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	cur, ok := h.loadPlan(w, r, org)
	if !ok {
		return
	}
	v, ok := versionOf(w, r)
	if !ok {
		return
	}
	f, present, ok := planBody(w, r)
	if !ok {
		return
	}
	p := cur
	if bad := mergePlanFields(&p, f, present); bad != "" {
		h.planRefused(w, r, bad)
		return
	}
	var ids []uuid.UUID
	if f.VariantIds != nil {
		ids = uuidsOf(*f.VariantIds)
	}
	row, err := h.subs.UpdatePlan(r.Context(), shopsub.PlanInput{Plan: p, VariantIDs: ids}, v)
	if err != nil {
		if errors.Is(err, shopsub.ErrPlanNotFound) {
			err = shopsub.ErrNotFound
		}
		h.subFail(w, r, "plan", err)
		return
	}
	h.writeAudit(r, auditSubPlanUpdate, "shop_subscription_plan", row.ID.String(), org,
		map[string]any{"from_state": cur.State, "state": row.State, "version": row.Version, "terms_version": row.TermsVersion})
	h.answerPlan(w, r, row, http.StatusOK)
}

// ─────────────────────────────────────────────────────────────────────────────
// Stop and resume
// ─────────────────────────────────────────────────────────────────────────────

// operatorCancelChannels are the channels an organizer may record (the
// buyer's page and the system are not theirs).
var operatorCancelChannels = map[string]bool{shopsub.CancelOperatorPhone: true, shopsub.CancelOperatorEmail: true,
	shopsub.CancelOperatorOther: true}

// HandleCancelSubscription serves POST .../subscriptions/{subscription_id}/cancel:
// a cancellation the subscriber asked for by phone, e-mail or otherwise.
func (h *Handler) HandleCancelSubscription(w http.ResponseWriter, r *http.Request) {
	org, sub, _, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionCancelRequest
	if !readBody(w, r, &b, false) {
		return
	}
	channel := strings.TrimSpace(b.Channel)
	if !operatorCancelChannels[channel] {
		h.subFail(w, r, "cancel", &shopsub.Error{Status: http.StatusUnprocessableEntity,
			Code: "shop_subscription.invalid_cancel_channel", Message: "name the channel the cancellation came through: operator_phone, operator_email or operator_other"})
		return
	}
	note := strings.TrimSpace(b.Note)
	if note == "" || len([]rune(note)) > 2000 {
		h.subFail(w, r, "cancel", &shopsub.Error{Status: http.StatusUnprocessableEntity,
			Code: "shop_subscription.cancel_note_required", Message: "an operator cancellation needs a note"})
		return
	}
	req := shopsub.CancelRequest{OrgID: org, SubscriptionID: sub.ID, Actor: operatorActor(r), Channel: channel, Note: note}
	if b.NoticeAt != nil {
		req.NoticeAt = *b.NoticeAt
	}
	res, err := h.subs.Cancel(r.Context(), req)
	if err != nil {
		h.subFail(w, r, "cancel", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubCancel, map[string]any{"channel": channel, "note": note,
		"unsent": res.Unsent, "revoking": res.Revoking, "in_flight": res.InFlight})
}

// HandlePauseSubscription serves POST .../subscriptions/{subscription_id}/pause.
func (h *Handler) HandlePauseSubscription(w http.ResponseWriter, r *http.Request) {
	org, sub, _, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionReasonRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	if _, err := h.subs.Pause(r.Context(), shopsub.PauseRequest{OrgID: org, SubscriptionID: sub.ID,
		Actor: operatorActor(r), Reason: reason}); err != nil {
		h.subFail(w, r, "pause", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubPause, map[string]any{"reason": reason})
}

// HandleResumeSubscription serves POST .../subscriptions/{subscription_id}/resume:
// the organizer resumes on the subscriber's word (the reason says how they
// asked). Nothing of the subscriber's agreement or age confirmation is
// written for them: the resume is allowed only while their stored agreement
// still names the plan's current terms and the current monthly amount (the
// same fingerprint the storefront records) and the age rule did not rise;
// otherwise 409 shop_subscription.buyer_must_resume (they resume on their own
// page). The anchor day they agreed to is kept; payments go on with the saved
// card when it can still be charged, otherwise by payment link.
func (h *Handler) HandleResumeSubscription(w http.ResponseWriter, r *http.Request) {
	org, sub, _, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionReasonRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	ctx := r.Context()
	plan, err := h.subs.Plan(ctx, sub)
	if err != nil {
		h.subFail(w, r, "resume", err)
		return
	}
	total, err := h.latestTotal(ctx, sub)
	if err != nil {
		h.subFail(w, r, "resume", err)
		return
	}
	matches := sub.ConsentTermsVersion == plan.TermsVersion &&
		sub.ConsentTextSHA256 == consentTextSHA256(plan, total, int(sub.AnchorDay))
	req := shopsub.ResumeRequest{OrgID: org, SubscriptionID: sub.ID, Actor: operatorActor(r),
		KeepConsent: true, ConsentMatches: matches, Reason: reason, PaymentChoice: shopsub.PayWithSavedCard}
	if sub.PaymentMode == shopsub.PaymentLink {
		req.PaymentChoice = shopsub.PayWithLink
	}
	res, err := h.subs.Resume(ctx, req)
	if e, isErr := shopsub.AsError(err); isErr && e.Code == shopsub.ErrResumeNoSavedCard.Code {
		req.PaymentChoice = shopsub.PayWithLink
		res, err = h.subs.Resume(ctx, req)
	}
	if err != nil {
		h.subFail(w, r, "resume", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubResume, map[string]any{"reason": reason, "payment_choice": req.PaymentChoice,
		"terms_version": plan.TermsVersion, "consent_kept": true, "page_opened": res.PageURL != ""})
}

// ─────────────────────────────────────────────────────────────────────────────
// Months
// ─────────────────────────────────────────────────────────────────────────────

// HandleSkipSubscriptionCycle serves POST .../cycles/{cycle_id}/skip.
func (h *Handler) HandleSkipSubscriptionCycle(w http.ResponseWriter, r *http.Request) {
	org, sub, _, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	cycle, ok := h.cycleParam(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionSkipRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	res, err := h.subs.Skip(r.Context(), shopsub.SkipInput{OrgID: org, SubscriptionID: sub.ID, CycleID: cycle,
		Actor: operatorActor(r), Channel: ChannelOperator, Counted: b.Counted, Reason: reason})
	if err != nil {
		h.subFail(w, r, "skip", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubSkip, map[string]any{"cycle_id": cycle.String(), "counted": b.Counted,
		"reason": reason, "skips_left": res.Left})
}

// HandleSubscriptionCyclePayLink serves POST .../cycles/{cycle_id}/pay-link:
// the cycle's one link slot (a live link is returned, never a second one).
func (h *Handler) HandleSubscriptionCyclePayLink(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	sub, ok := h.loadOrgSub(w, r, org)
	if !ok {
		return
	}
	cycle, ok := h.cycleParam(w, r)
	if !ok {
		return
	}
	link, err := h.subs.StartCyclePayLink(r.Context(), shopsub.PayLinkRequest{OrgID: org, SubscriptionID: sub.ID,
		CycleID: cycle, Actor: operatorActor(r)})
	if err != nil {
		h.subFail(w, r, "pay link", err)
		return
	}
	h.writeAudit(r, auditSubPayLink, "shop_subscription", sub.ID.String(), org,
		map[string]any{"cycle_id": cycle.String(), "charge_id": link.ChargeID.String()})
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, openapi.ShopSubscriptionPayLink{ChargeId: link.ChargeID,
		PaymentUrl: link.URL, ExpiresAt: link.ExpiresAt})
}

// HandleRetrySubscriptionCycle serves POST .../cycles/{cycle_id}/retry: the
// sweep charges the same card at its next pass (about a minute) instead of on
// the retry day; once a day, and only after a refusal a retry is allowed for.
func (h *Handler) HandleRetrySubscriptionCycle(w http.ResponseWriter, r *http.Request) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return
	}
	sub, ok := h.loadOrgSub(w, r, org)
	if !ok {
		return
	}
	cycle, ok := h.cycleParam(w, r)
	if !ok {
		return
	}
	if err := h.subs.RequestRetry(r.Context(), shopsub.RetryRequest{OrgID: org, SubscriptionID: sub.ID,
		CycleID: cycle, Actor: operatorActor(r)}); err != nil {
		if e, isErr := shopsub.AsError(err); isErr && e.Code == shopsub.ErrRetryNotAllowed.Code {
			w.Header().Set("Retry-After", "3600")
		}
		h.subFail(w, r, "retry", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubRetry, map[string]any{"cycle_id": cycle.String()})
}

// HandleReplaceSubscriptionCycleItem serves POST .../cycles/{cycle_id}/replace-item.
func (h *Handler) HandleReplaceSubscriptionCycleItem(w http.ResponseWriter, r *http.Request) {
	org, sub, v, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	cycle, ok := h.cycleParam(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionReplaceItemRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	if _, err := h.subs.ReplaceCycleItem(r.Context(), shopsub.ReplaceItemRequest{OrgID: org, SubscriptionID: sub.ID,
		CycleID: cycle, ExpectedVersion: v, VariantID: uuid.UUID(b.VariantId), ReplacementID: uuid.UUID(b.ReplacementVariantId),
		Actor: operatorActor(r), Reason: reason}); err != nil {
		h.subFail(w, r, "replace item", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubReplaceItem, map[string]any{"cycle_id": cycle.String(),
		"variant_id": uuid.UUID(b.VariantId).String(), "replacement_variant_id": uuid.UUID(b.ReplacementVariantId).String(),
		"reason": reason})
}

// ─────────────────────────────────────────────────────────────────────────────
// Box and address on the subscriber's behalf
// ─────────────────────────────────────────────────────────────────────────────

// HandlePutSubscriptionItems serves PUT .../subscriptions/{subscription_id}/items.
func (h *Handler) HandlePutSubscriptionItems(w http.ResponseWriter, r *http.Request) {
	org, sub, v, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionItemsChangeRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	res, err := h.subs.SaveItems(r.Context(), shopsub.SaveItemsInput{OrgID: org, SubscriptionID: sub.ID,
		ExpectedVersion: v, ExpectedTotal: b.ExpectedTotal, BoxSize: b.BoxSize, Items: itemChoices(b.Items),
		Actor: operatorActor(r), Channel: ChannelOperator})
	if err != nil {
		h.subFail(w, r, "items", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubItems, map[string]any{"reason": reason, "box_size": b.BoxSize,
		"total_minor": res.Total, "from_cycle_no": res.ItemSet.FromCycleNo})
}

// HandlePutSubscriptionAddress serves PUT .../subscriptions/{subscription_id}/address.
func (h *Handler) HandlePutSubscriptionAddress(w http.ResponseWriter, r *http.Request) {
	org, sub, v, ok := h.subWithVersion(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionAddressChangeRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	res, err := h.subs.SaveAddress(r.Context(), shopsub.SaveAddressInput{OrgID: org, SubscriptionID: sub.ID,
		ExpectedVersion: v, Address: addressInput(b.Address), Actor: operatorActor(r), Channel: ChannelOperator})
	if err != nil {
		h.subFail(w, r, "address", err)
		return
	}
	h.done(w, r, org, sub.ID, auditSubAddress, map[string]any{"reason": reason, "country": res.Address.ShipCountry,
		"from_cycle_no": res.Address.FromCycleNo})
}

// ─────────────────────────────────────────────────────────────────────────────
// Payment attempts that wait for a decision
// ─────────────────────────────────────────────────────────────────────────────

// orgCharge reads {charge_id} of the organization (its subscription id);
// false after answering 404.
func (h *Handler) orgCharge(w http.ResponseWriter, r *http.Request) (uuid.UUID, gen.ShopSubscriptionChargeRef, bool) {
	org, ok := h.orgSubReady(w, r)
	if !ok {
		return org, gen.ShopSubscriptionChargeRef{}, false
	}
	id, ok := h.subPathID(w, r, "charge_id")
	if !ok {
		return org, gen.ShopSubscriptionChargeRef{}, false
	}
	ref, err := h.subQueries().GetShopSubscriptionChargeRef(r.Context(), id, org)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.subNotFound(w, r)
		} else {
			h.subFail(w, r, "charge", err)
		}
		return org, ref, false
	}
	return org, ref, true
}

// HandleResolveSubscriptionCharge serves POST .../subscription-charges/{charge_id}/resolve:
// give late money back (refund) or count it for its month (credit), spec 73
// §5.5. A refund that ended without moving money may be pressed again; a
// month the late success left scheduled or blocked may be credited.
func (h *Handler) HandleResolveSubscriptionCharge(w http.ResponseWriter, r *http.Request) {
	org, ref, ok := h.orgCharge(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionResolveChargeRequest
	if !readBody(w, r, &b, false) {
		return
	}
	decision := strings.TrimSpace(b.Decision)
	if decision != shopsub.LateRefund && decision != shopsub.LateCredit {
		h.subFail(w, r, "resolve", shopsub.ErrLateDecision)
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	ctx, cancel := refundWorkCtx(w, r)
	defer cancel()
	res, err := h.subs.ResolveLateCharge(ctx, shopsub.ResolveLateChargeRequest{OrgID: org, ChargeID: ref.ChargeID,
		Decision: decision, Actor: operatorActor(r), Reason: reason})
	if err != nil {
		h.subFail(w, r, "resolve", err)
		return
	}
	meta := map[string]any{"charge_id": ref.ChargeID.String(), "decision": decision, "reason": reason,
		"replayed": res.Replayed, "cycle_paid": res.CyclePaid}
	if res.Refund != nil {
		meta["refund_id"] = res.Refund.ID.String()
		meta["refund_state"] = res.Refund.State
	}
	h.writeAudit(r, auditSubChargeSolve, "shop_subscription_charge", ref.ChargeID.String(), org, meta)
	h.answerDetail(w, r, org, ref.SubscriptionID)
}

// HandleMarkSubscriptionChargeNotSent serves POST .../subscription-charges/{charge_id}/mark-not-sent.
func (h *Handler) HandleMarkSubscriptionChargeNotSent(w http.ResponseWriter, r *http.Request) {
	org, ref, ok := h.orgCharge(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionReasonRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	if err := h.subs.MarkChargeNotSent(r.Context(), shopsub.MarkChargeNotSentRequest{OrgID: org, ChargeID: ref.ChargeID,
		Actor: operatorActor(r), Reason: reason}); err != nil {
		h.subFail(w, r, "mark not sent", err)
		return
	}
	h.writeAudit(r, auditSubChargeUnsent, "shop_subscription_charge", ref.ChargeID.String(), org,
		map[string]any{"charge_id": ref.ChargeID.String(), "reason": reason})
	h.answerDetail(w, r, org, ref.SubscriptionID)
}

// HandleAcknowledgeSubscriptionChargeRefund serves POST
// .../subscription-charges/{charge_id}/acknowledge-refund: the provider gave
// the money back before arena confirmed the payment (spec 73 §4.4); the
// operator records it, the month's slot is released.
func (h *Handler) HandleAcknowledgeSubscriptionChargeRefund(w http.ResponseWriter, r *http.Request) {
	org, ref, ok := h.orgCharge(w, r)
	if !ok {
		return
	}
	var b openapi.ShopSubscriptionReasonRequest
	if !readBody(w, r, &b, false) {
		return
	}
	reason, ok := h.reasonOf(w, r, b.Reason)
	if !ok {
		return
	}
	if err := h.subs.AcknowledgeRefundedCharge(r.Context(), shopsub.AcknowledgeRefundedRequest{OrgID: org,
		ChargeID: ref.ChargeID, Actor: operatorActor(r), Reason: reason}); err != nil {
		h.subFail(w, r, "acknowledge refund", err)
		return
	}
	h.writeAudit(r, auditSubChargeAck, "shop_subscription_charge", ref.ChargeID.String(), org,
		map[string]any{"charge_id": ref.ChargeID.String(), "reason": reason})
	h.answerDetail(w, r, org, ref.SubscriptionID)
}
