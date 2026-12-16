package shopsub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Subscription statuses (shop_subscriptions.status, migration 0246; spec 73
// §3.8).
const (
	StatusPendingPayment = "pending_payment"
	StatusActive         = "active"
	StatusPastDue        = "past_due"
	StatusPaused         = "paused"
	StatusCancelled      = "cancelled"
	StatusEnded          = "ended"
)

// Statuses lists every subscription status.
var Statuses = []string{StatusPendingPayment, StatusActive, StatusPastDue, StatusPaused, StatusCancelled, StatusEnded}

// Pause reasons (shop_subscriptions.pause_reason).
const (
	PauseUnpaid   = "unpaid"
	PauseOperator = "operator"
)

// Cancel channels (shop_subscriptions.cancel_channel).
const (
	CancelBuyerPage     = "buyer_page"
	CancelOperatorPhone = "operator_phone"
	CancelOperatorEmail = "operator_email"
	CancelOperatorOther = "operator_other"
	CancelSystem        = "system"
)

var cancelChannels = map[string]bool{
	CancelBuyerPage: true, CancelOperatorPhone: true, CancelOperatorEmail: true,
	CancelOperatorOther: true, CancelSystem: true,
}

// MaxOperatorNoticeBack is how far back an operator may date the buyer's
// cancellation notice (the time of the phone call), spec 73 §6.2.
const MaxOperatorNoticeBack = 72 * time.Hour

// noticeClockSkew is how far an operator's notice may run ahead of the
// record time and still be taken as "now": the notice comes from an
// application clock, the record from the database clock (cancel.go).
const noticeClockSkew = 5 * time.Second

// Actor types of a change (shop_subscription_events.actor_type).
const (
	ActorBuyer    = "buyer"
	ActorOperator = "operator"
	ActorSystem   = "system"
)

// Actor is who makes a change: Type is ActorBuyer, ActorOperator or
// ActorSystem; ID is the user id of an operator ("" otherwise).
type Actor struct {
	Type string
	ID   string
}

// Error is a refusal the HTTP layer answers as is.
type Error struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func newErr(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

// AsError unwraps a typed refusal.
func AsError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// Common refusals.
var (
	ErrNotFound          = newErr(http.StatusNotFound, "shop_subscription.not_found", "subscription not found")
	ErrVersionConflict   = newErr(http.StatusConflict, "shop_subscription.version_conflict", "the subscription changed in the meantime; reload it and try again")
	ErrTransitionRefused = newErr(http.StatusConflict, "shop_subscription.transition_refused", "this change is not possible in the subscription's current state")
)

// subscriptionTransitions is the table of spec 73 §3.8: from -> to -> who may
// make the change. "ended" is final.
var subscriptionTransitions = map[string]map[string][]string{
	StatusPendingPayment: {
		StatusActive: {ActorSystem},
		StatusEnded:  {ActorSystem, ActorOperator},
	},
	StatusActive: {
		StatusPastDue:   {ActorSystem},
		StatusPaused:    {ActorOperator},
		StatusCancelled: {ActorBuyer, ActorOperator},
		StatusEnded:     {ActorSystem, ActorOperator},
	},
	StatusPastDue: {
		StatusActive:    {ActorSystem},
		StatusPaused:    {ActorSystem, ActorOperator},
		StatusCancelled: {ActorBuyer, ActorOperator},
		StatusEnded:     {ActorSystem, ActorOperator},
	},
	StatusPaused: {
		StatusActive:    {ActorBuyer, ActorOperator},
		StatusCancelled: {ActorBuyer, ActorOperator},
		StatusEnded:     {ActorSystem, ActorOperator},
	},
	StatusCancelled: {
		StatusActive: {ActorBuyer, ActorOperator},
		StatusEnded:  {ActorSystem, ActorOperator},
	},
	StatusEnded: {},
}

// CanTransition tells whether the subscription may move from -> to at all.
func CanTransition(from, to string) bool {
	_, ok := subscriptionTransitions[from][to]
	return ok
}

// ActorMayTransition tells whether actor may move the subscription from -> to.
func ActorMayTransition(from, to, actor string) bool {
	for _, a := range subscriptionTransitions[from][to] {
		if a == actor {
			return true
		}
	}
	return false
}

// BumpsLifecycle tells whether a change starts a new lifecycle: every move
// into cancelled or paused and every resume out of them (spec 73 §3.2).
func BumpsLifecycle(from, to string) bool {
	switch {
	case to == StatusCancelled || to == StatusPaused:
		return true
	case to == StatusActive && (from == StatusPaused || from == StatusCancelled):
		return true
	}
	return false
}

// OutcomeAppliesToSubscription is the outcome rule of spec 73 §3.8: the
// outcome of a payment attempt changes the subscription's status, schedule
// and cards only when the attempt was made in the subscription's CURRENT
// lifecycle and the subscription still waits for payments (pending_payment,
// active or past_due). Otherwise it closes only the attempt, its order and
// its cycle.
func OutcomeAppliesToSubscription(chargeLifecycleNo, subscriptionLifecycleNo int32, subscriptionStatus string) bool {
	if chargeLifecycleNo != subscriptionLifecycleNo {
		return false
	}
	switch subscriptionStatus {
	case StatusPendingPayment, StatusActive, StatusPastDue:
		return true
	}
	return false
}

// StatusChange is one requested move of a subscription.
type StatusChange struct {
	To    string
	Actor Actor
	// Cancellation (To = cancelled): the channel, when the buyer said so (the
	// press on the buyer page is now; an operator may name the time of a
	// call, at most MaxOperatorNoticeBack earlier) and an optional note.
	CancelChannel  string
	CancelNoticeAt time.Time
	CancelNote     string
	// Reason is the operator's reason (pause, end); it goes to the journal.
	Reason string
	// NextChargeAt is the new schedule of a move to active (nil keeps it).
	NextChargeAt *time.Time
	Now          time.Time
}

// NextState computes the row a change writes, or refuses it. It is a pure
// function of the current row; TransitionTx writes its result.
func NextState(cur gen.ShopSubscriptionRow, ch StatusChange) (gen.SetShopSubscriptionStateParams, error) {
	if !CanTransition(cur.Status, ch.To) || !ActorMayTransition(cur.Status, ch.To, ch.Actor.Type) {
		e := *ErrTransitionRefused
		e.Details = map[string]any{"from": cur.Status, "to": ch.To}
		return gen.SetShopSubscriptionStateParams{}, &e
	}
	now := ch.Now
	if now.IsZero() {
		now = time.Now()
	}
	p := gen.SetShopSubscriptionStateParams{
		ID: cur.ID, ExpectedVersion: cur.Version, Status: ch.To, LifecycleNo: cur.LifecycleNo,
		PauseReason: cur.PauseReason, CancelNoticeAt: cur.CancelNoticeAt, CancelRecordedAt: cur.CancelRecordedAt,
		CancelChannel: cur.CancelChannel, CancelNote: cur.CancelNote, NextChargeAt: cur.NextChargeAt,
	}
	if BumpsLifecycle(cur.Status, ch.To) {
		p.LifecycleNo = cur.LifecycleNo + 1
	}
	clearCancel := func() { p.CancelNoticeAt, p.CancelRecordedAt, p.CancelChannel, p.CancelNote = nil, nil, nil, nil }
	switch ch.To {
	case StatusCancelled:
		if !cancelChannels[ch.CancelChannel] {
			return p, newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_cancel_channel", "name the channel the cancellation came through")
		}
		notice := ch.CancelNoticeAt
		if notice.IsZero() || ch.CancelChannel == CancelBuyerPage {
			notice = now
		}
		if notice.After(now) && notice.Sub(now) <= noticeClockSkew {
			// "Now" on the operator's clock, a hair ahead of the database
			// clock the stop is dated by (cancel.go): it is the record time.
			notice = now
		}
		if notice.After(now) || now.Sub(notice) > MaxOperatorNoticeBack {
			return p, newErr(http.StatusUnprocessableEntity, "shop_subscription.invalid_cancel_notice",
				"the cancellation notice time may be at most 3 days back and never in the future")
		}
		if ch.Actor.Type == ActorOperator && ch.CancelNote == "" {
			return p, newErr(http.StatusUnprocessableEntity, "shop_subscription.cancel_note_required",
				"an operator cancellation needs a note")
		}
		rec, channel := now, ch.CancelChannel
		p.CancelNoticeAt, p.CancelRecordedAt, p.CancelChannel = &notice, &rec, &channel
		p.CancelNote = nil
		if ch.CancelNote != "" {
			note := ch.CancelNote
			p.CancelNote = &note
		}
		p.PauseReason, p.NextChargeAt = nil, nil
	case StatusPaused:
		reason := PauseOperator
		if ch.Actor.Type == ActorSystem {
			reason = PauseUnpaid
		} else if ch.Reason == "" {
			return p, newErr(http.StatusUnprocessableEntity, "shop_subscription.reason_required", "a pause needs a reason")
		}
		p.PauseReason, p.NextChargeAt = &reason, nil
		clearCancel()
	case StatusActive:
		if cur.Status == StatusPaused || cur.Status == StatusCancelled {
			// A resume: the earlier cancel and pause values live on in the
			// journal only.
			clearCancel()
			p.PauseReason = nil
			p.NextChargeAt = nil
		}
		if ch.NextChargeAt != nil {
			t := *ch.NextChargeAt
			p.NextChargeAt = &t
		}
	case StatusPastDue:
	case StatusEnded:
		p.PauseReason, p.NextChargeAt = nil, nil
	}
	return p, nil
}

// TransitionTx moves a subscription the caller locked (GetShopSubscriptionForUpdate,
// in the lock order of spec 73 §5.1) and journals the move with the values it
// replaced. ErrVersionConflict when the row moved since it was read.
func TransitionTx(ctx context.Context, tx pgx.Tx, cur gen.ShopSubscriptionRow, ch StatusChange) (gen.ShopSubscriptionRow, error) {
	p, err := NextState(cur, ch)
	if err != nil {
		return gen.ShopSubscriptionRow{}, err
	}
	q := gen.New(tx)
	next, err := q.SetShopSubscriptionState(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.ShopSubscriptionRow{}, ErrVersionConflict
	}
	if err != nil {
		return gen.ShopSubscriptionRow{}, fmt.Errorf("shopsub: set state: %w", err)
	}
	data := map[string]any{
		"from": cur.Status, "to": next.Status,
		"lifecycle_from": cur.LifecycleNo, "lifecycle_to": next.LifecycleNo,
	}
	if ch.Reason != "" {
		data["reason"] = ch.Reason
	}
	// The cancel and pause values a change clears or replaces stay in the
	// journal (spec 73 §3.2).
	if cur.PauseReason != nil {
		data["previous_pause_reason"] = *cur.PauseReason
	}
	if cur.CancelNoticeAt != nil {
		data["previous_cancel_notice_at"] = cur.CancelNoticeAt.UTC()
	}
	if cur.CancelRecordedAt != nil {
		data["previous_cancel_recorded_at"] = cur.CancelRecordedAt.UTC()
	}
	if cur.CancelChannel != nil {
		data["previous_cancel_channel"] = *cur.CancelChannel
	}
	if cur.CancelNote != nil {
		data["previous_cancel_note"] = *cur.CancelNote
	}
	if next.CancelNoticeAt != nil && next.Status == StatusCancelled {
		data["cancel_notice_at"] = next.CancelNoticeAt.UTC()
	}
	if next.NextChargeAt != nil {
		data["next_charge_at"] = next.NextChargeAt.UTC()
	}
	channel := ""
	if next.CancelChannel != nil && next.Status == StatusCancelled {
		channel = *next.CancelChannel
	}
	eventID, err := appendID(ctx, q, Event{SubscriptionID: cur.ID, Kind: EventStatusChanged, Actor: ch.Actor, Channel: channel, Data: data})
	if err != nil {
		return gen.ShopSubscriptionRow{}, err
	}
	queueStatusLettersTx(ctx, tx, cur, next, ch.Reason, eventID)
	return next, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Money actions. They stop payments, so they also touch live attempts, their
// payment intents and orders (spec 73 §6.2-§6.4, §6.1 link protocol). The
// implementations come with stage S5; S1 fixes the contract.
// ─────────────────────────────────────────────────────────────────────────────

// CancelRequest is a cancellation by the buyer (page) or an operator.
type CancelRequest struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	Actor          Actor
	Channel        string
	NoticeAt       time.Time
	Note           string
}

// CancelResult says what the cancellation did to payments already started.
type CancelResult struct {
	Subscription gen.ShopSubscriptionRow
	// Unsent counts prepared attempts withdrawn before any provider call.
	Unsent int
	// Revoking counts payment links whose closing was requested.
	Revoking int
	// InFlight counts attempts already sent; their outcome follows §5.5.
	InFlight int
}

// Canceller cancels a subscription at once for every future payment.
type Canceller interface {
	Cancel(ctx context.Context, req CancelRequest) (CancelResult, error)
}

// PauseRequest is an operator's pause with its reason.
type PauseRequest struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	Actor          Actor
	Reason         string
}

// Pauser pauses a subscription (operator only in v1).
type Pauser interface {
	Pause(ctx context.Context, req PauseRequest) (gen.ShopSubscriptionRow, error)
}

// Payment choices of a resume.
const (
	PayWithSavedCard = "saved_card"
	PayWithNewCard   = "new_card"
	PayWithLink      = "link"
)

// ResumeRequest is a resume by the buyer (with a code) or an operator: a new
// consent, the age confirmed against the plan's current threshold, and how
// the next payments are made.
type ResumeRequest struct {
	OrgID           uuid.UUID
	SubscriptionID  uuid.UUID
	Actor           Actor
	Consent         Consent
	AgeConfirmedMin int16
	PaymentChoice   string
	// PayNow creates a cycle due at once ("pay now", buyer with a code only).
	PayNow bool
	// KeepConsent is an operator's resume on the subscriber's word (spec 73
	// §9): Consent and AgeConfirmedMin are ignored, the subscriber's stored
	// agreement, age confirmation and anchor day stay untouched, and the
	// resume is refused (ErrResumeBuyerMustResume) unless the plan's current
	// terms version and age rule are still what they agreed to. The caller
	// checks the amount (ConsentMatches).
	KeepConsent bool
	// ConsentMatches: the caller found the stored consent fingerprint equal
	// to the one of the current terms, amount and day (KeepConsent only).
	ConsentMatches bool
	// Reason is the operator's reason, written to the resumed entry.
	Reason string
	// ReturnURL is where a new card's page or the payment link sends the
	// buyer back (already checked by the caller against the allowed
	// origins); "" uses the starter's default.
	ReturnURL string
}

// ResumeResult is the resumed subscription and, for a new card or a link,
// the page the buyer continues on.
type ResumeResult struct {
	Subscription gen.ShopSubscriptionRow
	PageURL      string
}

// Resumer resumes a paused or cancelled subscription.
type Resumer interface {
	Resume(ctx context.Context, req ResumeRequest) (ResumeResult, error)
}

// PayLinkRequest asks for the one payment-link slot of a cycle.
type PayLinkRequest struct {
	OrgID          uuid.UUID
	SubscriptionID uuid.UUID
	CycleID        uuid.UUID
	Actor          Actor
	// ReturnURL is where the page sends the buyer back ("" uses the
	// starter's default).
	ReturnURL string
}

// PayLink is the cycle's link slot: ChargeID is the attempt (and the
// provider's order reference); URL is empty while the page is being created.
type PayLink struct {
	ChargeID  uuid.UUID
	URL       string
	ExpiresAt time.Time
}

// PayLinker opens (or returns the live) payment link of a cycle.
type PayLinker interface {
	StartCyclePayLink(ctx context.Context, req PayLinkRequest) (PayLink, error)
}
