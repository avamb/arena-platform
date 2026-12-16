package shopsub

// resume.go — resuming a paused or cancelled subscription (spec 73 §6.4,
// stage S5). Only an operator, or the buyer with the code from the letter
// (checked by the caller, stage S6b), may resume; the buyer agrees again, the
// age is confirmed against the plan's CURRENT threshold, the currency and the
// delivery country must still fit, and the payments go on with the saved
// card (when it can still be charged), a new card (a capture page) or a
// payment link. The cancel and pause fields are cleared (their values stay in
// the journal), the lifecycle moves on, the anchor day is the day of the
// resume (at most 28) and the first month is charged on the schedule — or at
// once ("pay now", the buyer only). No gift is given again.

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Resume refusals.
var (
	ErrResumeConsentRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.consent_required",
		"resuming needs the buyer's agreement to the current terms")
	ErrResumeAgeRequired = newErr(http.StatusUnprocessableEntity, "shop_subscription.age_confirmation_required",
		"resuming needs the buyer's age confirmed against the plan's current minimum")
	ErrResumeResubscribe = newErr(http.StatusConflict, "shop_subscription.resubscribe_required",
		"the shop's currency changed since this subscription started; subscribe again instead")
	ErrResumeCountryNotAllowed = newErr(http.StatusUnprocessableEntity, "shop_subscription.country_not_allowed",
		"the plan no longer delivers to this address; change the address first")
	ErrResumePlanClosed = newErr(http.StatusConflict, "shop_subscription.plan_not_active",
		"this plan no longer takes subscribers")
	ErrResumeNoSavedCard = newErr(http.StatusConflict, "shop_subscription.no_saved_card",
		"the saved card can no longer be charged; choose a new card or a payment link")
	ErrResumePaymentChoice = newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_payment_choice",
		"choose the saved card, a new card or a payment link")
	ErrResumePayNowBuyerOnly = newErr(http.StatusUnprocessableEntity, "shop_subscription.pay_now_buyer_only",
		"paying at once is the buyer's own choice on their page")
	// ErrResumeBuyerMustResume: an operator may resume only on the
	// subscriber's existing agreement; the terms, the amount or the age rule
	// changed since, so the subscriber resumes on their own page.
	ErrResumeBuyerMustResume = newErr(http.StatusConflict, "shop_subscription.buyer_must_resume",
		"the terms, the monthly amount or the age rule changed since the subscriber agreed; the subscriber must resume on their own page")
)

// EventResumed is the journal entry of a resume.
const EventResumed = "resumed"

var _ Resumer = (*Service)(nil)

// Resume resumes a paused or cancelled subscription (Resumer).
func (s *Service) Resume(ctx context.Context, req ResumeRequest) (ResumeResult, error) {
	if s == nil || s.o.DB == nil {
		return ResumeResult{}, errors.New("shopsub: the subscription service is not wired")
	}
	switch req.PaymentChoice {
	case PayWithSavedCard, PayWithNewCard, PayWithLink:
	default:
		return ResumeResult{}, ErrResumePaymentChoice
	}
	if req.PayNow && req.Actor.Type != ActorBuyer {
		return ResumeResult{}, ErrResumePayNowBuyerOnly
	}
	if req.KeepConsent && req.Actor.Type != ActorOperator {
		return ResumeResult{}, ErrTransitionRefused
	}
	var res ResumeResult
	var payNowCycle uuid.UUID
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		q := gen.New(tx)
		sub, err := lockSubscription(ctx, q, req.SubscriptionID, req.OrgID)
		if err != nil {
			return err
		}
		if (sub.Status != StatusPaused && sub.Status != StatusCancelled) || !ActorMayTransition(sub.Status, StatusActive, req.Actor.Type) {
			e := *ErrTransitionRefused
			e.Details = map[string]any{"from": sub.Status, "to": StatusActive}
			return &e
		}
		plan, err := q.GetShopSubscriptionPlan(ctx, sub.PlanID, sub.OrgID)
		if err != nil {
			return err
		}
		if req.KeepConsent {
			// The subscriber's own agreement stands for the resume only when it
			// still names the current terms and amount and the age rule did not
			// rise; nothing of it is rewritten.
			req.Consent = Consent{At: sub.ConsentAt, TermsVersion: sub.ConsentTermsVersion,
				TextSHA256: sub.ConsentTextSHA256, IPHash: sub.ConsentIPHash}
			req.AgeConfirmedMin = sub.AgeConfirmedMin
			if err := ResumeRefusal(plan, req); err != nil {
				if errors.Is(err, ErrResumePlanClosed) {
					return err
				}
				return ErrResumeBuyerMustResume
			}
			if !req.ConsentMatches {
				return ErrResumeBuyerMustResume
			}
		} else if err := ResumeRefusal(plan, req); err != nil {
			return err
		}
		if err := checkCurrency(ctx, q, sub, plan); err != nil {
			if errors.Is(err, ErrCurrencyChanged) {
				return ErrResumeResubscribe
			}
			return err
		}
		addr, err := q.GetShopSubscriptionAddressAt(ctx, sub.ID, math.MaxInt32)
		if err != nil {
			return err
		}
		if !PlanShipsTo(plan, addr.ShipCountry) {
			return ErrResumeCountryNotAllowed
		}
		now := s.o.Now()
		mode := PaymentToken
		switch req.PaymentChoice {
		case PayWithLink:
			mode = PaymentLink
		case PayWithSavedCard:
			pending, active, err := liveCardsTx(ctx, q, sub.ID)
			if err != nil {
				return err
			}
			usable := (pending != nil && CardUsable(*pending, now)) || (active != nil && CardUsable(*active, now))
			if !s.o.Vault.Enabled() || !usable {
				return ErrResumeNoSavedCard
			}
		case PayWithNewCard:
			if !s.o.Vault.Enabled() {
				return ErrCardCaptureUnavailable
			}
		}
		loc, err := LoadLocation(plan.Timezone)
		if err != nil {
			return err
		}
		anchor := AnchorDayOf(now, loc)
		if req.KeepConsent {
			anchor = int(sub.AnchorDay) // the day the subscriber agreed to
		}
		next := NextChargeAt(now, anchor, int(plan.ChargeHourLocal), loc)
		if req.PayNow {
			next = now
		}
		actor := req.Actor
		if sub, err = TransitionTx(ctx, tx, sub, StatusChange{To: StatusActive, Actor: actor, NextChargeAt: &next, Now: now}); err != nil {
			return err
		}
		ipHash := strings.TrimSpace(req.Consent.IPHash)
		if req.KeepConsent {
			sub, err = q.ResumeShopSubscriptionKeepConsent(ctx, sub.ID, mode)
		} else {
			sub, err = q.ResumeShopSubscription(ctx, gen.ResumeShopSubscriptionParams{
				ID: sub.ID, AnchorDay: int16(anchor), PaymentMode: mode, //nolint:gosec // AnchorDayOf is 1..28
				AgeConfirmedAt: now, AgeConfirmedMin: req.AgeConfirmedMin,
				ConsentAt: req.Consent.At, ConsentTermsVersion: req.Consent.TermsVersion,
				ConsentTextSHA256: req.Consent.TextSHA256, ConsentIPHash: ipHash,
			})
		}
		if err != nil {
			return err
		}
		if req.PayNow {
			cycle, err := payNowCycleTx(ctx, tx, sub, PeriodMonthOf(now, loc), now, actor)
			if err != nil {
				return err
			}
			payNowCycle = cycle.ID
		}
		res.Subscription = sub
		data := map[string]any{
			"payment_choice": req.PaymentChoice, "payment_mode": mode, "pay_now": req.PayNow, "anchor_day": anchor,
			"consent_terms_version": req.Consent.TermsVersion, "age_confirmed_min": req.AgeConfirmedMin,
		}
		if req.KeepConsent {
			data["consent_kept"] = true
		}
		if r := strings.TrimSpace(req.Reason); r != "" {
			data["reason"] = r
		}
		return Append(ctx, q, Event{SubscriptionID: sub.ID, Kind: EventResumed, Actor: actor, Data: data})
	})
	if err != nil {
		return ResumeResult{}, err
	}
	// The pages are opened after the commit: the subscription is resumed
	// either way, a page that cannot be opened now is asked for again.
	switch {
	case req.PaymentChoice == PayWithNewCard:
		capture, err := s.StartCardCapture(ctx, CardCaptureRequest{OrgID: req.OrgID, SubscriptionID: req.SubscriptionID,
			ReturnURL: req.ReturnURL})
		if err != nil {
			s.o.Logger.Warn("shop subscription: resumed, but the new card's page could not be opened",
				"subscription_id", req.SubscriptionID.String(), "error", err.Error())
			break
		}
		res.PageURL = capture.URL
	case req.PayNow && req.PaymentChoice == PayWithLink:
		link, err := s.StartCyclePayLink(ctx, PayLinkRequest{OrgID: req.OrgID, SubscriptionID: req.SubscriptionID,
			CycleID: payNowCycle, Actor: req.Actor, ReturnURL: req.ReturnURL})
		if err != nil {
			s.o.Logger.Warn("shop subscription: resumed, but the payment link could not be opened yet",
				"subscription_id", req.SubscriptionID.String(), "error", err.Error())
			break
		}
		res.PageURL = link.URL
	}
	return res, nil
}

// ErrResumeMonthNotPayable refuses "pay now" for a month that is paid, waits
// for an operator, or still has a payment under way.
var ErrResumeMonthNotPayable = newErr(http.StatusConflict, "shop_subscription.month_not_payable",
	"this month cannot be paid now: it is paid, waits for a decision, or a payment of it is still under way")

// payNowCycleTx is the month a resume's "pay now" charges at once (spec 73
// §6.4): the current month's cycle when there is one (a month left unpaid by
// the stop is reopened as scheduled, an open one is moved to now), otherwise
// a new cycle. A paid month, one in review, one with money already in, or one
// whose earlier payment is still under way is refused. The caller holds the
// subscription.
func payNowCycleTx(ctx context.Context, tx pgx.Tx, sub gen.ShopSubscriptionRow, periodMonth, now time.Time, actor Actor) (gen.ShopSubscriptionCycleRow, error) {
	q := gen.New(tx)
	cycle, err := q.GetOpenShopSubscriptionCycleOfMonthForUpdate(ctx, sub.ID, periodMonth)
	if isNoRows(err) {
		return CreateCycleTx(ctx, tx, sub, periodMonth, now, actor)
	}
	if err != nil {
		return gen.ShopSubscriptionCycleRow{}, err
	}
	refuse := func() (gen.ShopSubscriptionCycleRow, error) {
		e := *ErrResumeMonthNotPayable
		e.Details = map[string]any{"cycle_id": cycle.ID.String(), "cycle_state": cycle.State}
		return gen.ShopSubscriptionCycleRow{}, &e
	}
	switch cycle.State {
	case CycleUnpaid, CycleScheduled, CycleDunning:
	default:
		return refuse()
	}
	if paid, err := q.ShopSubscriptionCycleHasPaidCharge(ctx, cycle.ID); err != nil {
		return gen.ShopSubscriptionCycleRow{}, err
	} else if paid || cycle.CreditedChargeID != nil {
		return refuse()
	}
	if _, err := q.GetLiveShopSubscriptionChargeOfCycleForUpdate(ctx, cycle.ID); err == nil {
		return refuse() // an old link still being closed holds the slot
	} else if !isNoRows(err) {
		return gen.ShopSubscriptionCycleRow{}, err
	}
	if cycle.State == CycleUnpaid {
		if cycle, err = SetCycleStateTx(ctx, tx, cycle, CycleScheduled, "", actor); err != nil {
			return gen.ShopSubscriptionCycleRow{}, err
		}
	}
	return q.SetShopSubscriptionCycleChargeAt(ctx, cycle.ID, now)
}

// ResumeRefusal checks what a resume needs from the plan (spec 73 §6.4): the
// plan still takes subscribers, the buyer agreed to its CURRENT terms, and
// confirmed an age of at least its current minimum. nil: nothing refuses.
func ResumeRefusal(plan gen.ShopSubscriptionPlanRow, req ResumeRequest) error {
	if plan.State != PlanActive {
		return ErrResumePlanClosed
	}
	c := req.Consent
	if c.At.IsZero() || strings.TrimSpace(c.TextSHA256) == "" || c.TermsVersion != plan.TermsVersion {
		e := *ErrResumeConsentRequired
		e.Details = map[string]any{"terms_version": plan.TermsVersion}
		return &e
	}
	if plan.MinAge != nil && req.AgeConfirmedMin < *plan.MinAge {
		e := *ErrResumeAgeRequired
		e.Details = map[string]any{"min_age": *plan.MinAge}
		return &e
	}
	return nil
}
