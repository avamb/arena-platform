package shopsub

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// specSubscriptionTable is spec 73 §3.8 written out row by row.
var specSubscriptionTable = map[[2]string][]string{
	{StatusPendingPayment, StatusActive}: {ActorSystem},
	{StatusPendingPayment, StatusEnded}:  {ActorSystem, ActorOperator},
	{StatusActive, StatusPastDue}:        {ActorSystem},
	{StatusPastDue, StatusActive}:        {ActorSystem},
	{StatusPastDue, StatusPaused}:        {ActorSystem, ActorOperator},
	{StatusActive, StatusPaused}:         {ActorOperator},
	{StatusActive, StatusCancelled}:      {ActorBuyer, ActorOperator},
	{StatusPastDue, StatusCancelled}:     {ActorBuyer, ActorOperator},
	{StatusPaused, StatusCancelled}:      {ActorBuyer, ActorOperator},
	{StatusPaused, StatusActive}:         {ActorBuyer, ActorOperator},
	{StatusCancelled, StatusActive}:      {ActorBuyer, ActorOperator},
	{StatusActive, StatusEnded}:          {ActorSystem, ActorOperator},
	{StatusPastDue, StatusEnded}:         {ActorSystem, ActorOperator},
	{StatusPaused, StatusEnded}:          {ActorSystem, ActorOperator},
	{StatusCancelled, StatusEnded}:       {ActorSystem, ActorOperator},
}

func TestSubscriptionTransitions_TableIsComplete(t *testing.T) {
	for _, s := range Statuses {
		if _, ok := subscriptionTransitions[s]; !ok {
			t.Errorf("status %s has no row in the transition table", s)
		}
	}
	actors := []string{ActorBuyer, ActorOperator, ActorSystem}
	for _, from := range Statuses {
		for _, to := range Statuses {
			want, inSpec := specSubscriptionTable[[2]string{from, to}]
			if got := CanTransition(from, to); got != inSpec {
				t.Errorf("CanTransition(%s, %s) = %v, spec says %v", from, to, got, inSpec)
			}
			for _, a := range actors {
				allowed := false
				for _, w := range want {
					allowed = allowed || w == a
				}
				if got := ActorMayTransition(from, to, a); got != allowed {
					t.Errorf("ActorMayTransition(%s, %s, %s) = %v, want %v", from, to, a, got, allowed)
				}
			}
		}
	}
	if len(subscriptionTransitions[StatusEnded]) != 0 {
		t.Error("ended must be final")
	}
}

func TestBumpsLifecycle(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{StatusActive, StatusCancelled, true},
		{StatusPastDue, StatusPaused, true},
		{StatusPaused, StatusActive, true},
		{StatusCancelled, StatusActive, true},
		{StatusPendingPayment, StatusActive, false},
		{StatusPastDue, StatusActive, false},
		{StatusActive, StatusPastDue, false},
		{StatusActive, StatusEnded, false},
	}
	for _, c := range cases {
		if got := BumpsLifecycle(c.from, c.to); got != c.want {
			t.Errorf("BumpsLifecycle(%s, %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestOutcomeRule(t *testing.T) {
	cases := []struct {
		name          string
		charge, sub   int32
		status        string
		changesStatus bool
	}{
		{"same lifecycle, active", 3, 3, StatusActive, true},
		{"same lifecycle, past due", 3, 3, StatusPastDue, true},
		{"same lifecycle, first payment", 1, 1, StatusPendingPayment, true},
		{"cancelled after the attempt", 3, 4, StatusCancelled, false},
		{"paused after the attempt", 3, 4, StatusPaused, false},
		{"resumed after the attempt (new lifecycle, active again)", 3, 5, StatusActive, false},
		{"same lifecycle but cancelled (cannot happen, still refused)", 3, 3, StatusCancelled, false},
		{"ended", 3, 3, StatusEnded, false},
	}
	for _, c := range cases {
		if got := OutcomeAppliesToSubscription(c.charge, c.sub, c.status); got != c.changesStatus {
			t.Errorf("%s: OutcomeAppliesToSubscription = %v, want %v", c.name, got, c.changesStatus)
		}
	}
}

func sub(status string) gen.ShopSubscriptionRow {
	next := time.Date(2027, 3, 10, 8, 0, 0, 0, time.UTC)
	return gen.ShopSubscriptionRow{ID: uuid.New(), Status: status, LifecycleNo: 2, Version: 7, NextChargeAt: &next}
}

func TestNextState_CancelThenResumeClearsAndBumps(t *testing.T) {
	now := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	cur := sub(StatusActive)
	p, err := NextState(cur, StatusChange{To: StatusCancelled, Actor: Actor{Type: ActorBuyer}, CancelChannel: CancelBuyerPage, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if p.LifecycleNo != 3 || p.NextChargeAt != nil || p.CancelNoticeAt == nil || !p.CancelNoticeAt.Equal(now) || p.PauseReason != nil {
		t.Fatalf("cancel wrote %+v", p)
	}
	cancelled := cur
	cancelled.Status, cancelled.LifecycleNo = StatusCancelled, p.LifecycleNo
	cancelled.CancelNoticeAt, cancelled.CancelRecordedAt, cancelled.CancelChannel, cancelled.NextChargeAt =
		p.CancelNoticeAt, p.CancelRecordedAt, p.CancelChannel, nil
	next := now.AddDate(0, 1, 0)
	r, err := NextState(cancelled, StatusChange{To: StatusActive, Actor: Actor{Type: ActorOperator, ID: "u1"}, NextChargeAt: &next, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if r.LifecycleNo != 4 || r.CancelNoticeAt != nil || r.CancelChannel != nil || r.CancelRecordedAt != nil || r.NextChargeAt == nil {
		t.Fatalf("resume wrote %+v", r)
	}
}

func TestNextState_OperatorNoticeWindow(t *testing.T) {
	now := time.Date(2027, 3, 5, 12, 0, 0, 0, time.UTC)
	cur := sub(StatusActive)
	ok := StatusChange{To: StatusCancelled, Actor: Actor{Type: ActorOperator, ID: "u"}, CancelChannel: CancelOperatorPhone,
		CancelNoticeAt: now.Add(-48 * time.Hour), CancelNote: "called on Wednesday", Now: now}
	if _, err := NextState(cur, ok); err != nil {
		t.Fatalf("a call two days ago must be accepted: %v", err)
	}
	old := ok
	old.CancelNoticeAt = now.Add(-73 * time.Hour)
	if _, err := NextState(cur, old); err == nil {
		t.Fatal("a notice more than 3 days back must be refused")
	}
	future := ok
	future.CancelNoticeAt = now.Add(time.Minute)
	if _, err := NextState(cur, future); err == nil {
		t.Fatal("a notice in the future must be refused")
	}
	noNote := ok
	noNote.CancelNote = ""
	if _, err := NextState(cur, noNote); err == nil {
		t.Fatal("an operator cancellation needs a note")
	}
}

func TestNextState_PauseReasonFromActor(t *testing.T) {
	cur := sub(StatusPastDue)
	p, err := NextState(cur, StatusChange{To: StatusPaused, Actor: Actor{Type: ActorSystem}})
	if err != nil || p.PauseReason == nil || *p.PauseReason != PauseUnpaid {
		t.Fatalf("system pause: %+v %v", p, err)
	}
	p, err = NextState(cur, StatusChange{To: StatusPaused, Actor: Actor{Type: ActorOperator}, Reason: "buyer asked by phone"})
	if err != nil || p.PauseReason == nil || *p.PauseReason != PauseOperator {
		t.Fatalf("operator pause: %+v %v", p, err)
	}
	if _, err := NextState(sub(StatusActive), StatusChange{To: StatusPaused, Actor: Actor{Type: ActorSystem}}); err == nil {
		t.Fatal("the system pauses only a past-due subscription")
	}
	if _, err := NextState(sub(StatusActive), StatusChange{To: StatusPaused, Actor: Actor{Type: ActorBuyer}, Reason: "x"}); err == nil {
		t.Fatal("a buyer cannot pause in v1")
	}
}

func TestNextState_RefusalIsTyped(t *testing.T) {
	_, err := NextState(sub(StatusEnded), StatusChange{To: StatusActive, Actor: Actor{Type: ActorOperator}})
	e, ok := AsError(err)
	if !ok || e.Code != ErrTransitionRefused.Code || !errors.As(err, &e) {
		t.Fatalf("want a typed refusal, got %v", err)
	}
}
