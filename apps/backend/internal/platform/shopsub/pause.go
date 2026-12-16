package shopsub

// pause.go — an operator's pause (spec 73 §6.3, stage S5). The buyer has no
// pause of their own in v1 (О-11: a skip is theirs); the system's pause
// (unpaid) is the end of the retry rules (dunning.go). A pause stops payments
// exactly like a cancellation (cancel.go): months without an attempt are
// cancelled, a prepared attempt is withdrawn, a payment link is closed, a
// charge already sent runs to its end. Only an operator or the buyer with
// a code may resume it (resume.go).

import (
	"context"
	"strings"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

var _ Pauser = (*Service)(nil)

// Pause pauses an active or past-due subscription with the operator's
// reason.
func (s *Service) Pause(ctx context.Context, req PauseRequest) (gen.ShopSubscriptionRow, error) {
	if req.Actor.Type != ActorOperator {
		e := *ErrTransitionRefused
		e.Details = map[string]any{"to": StatusPaused, "actor": req.Actor.Type}
		return gen.ShopSubscriptionRow{}, &e
	}
	res, err := s.stop(ctx, req.OrgID, req.SubscriptionID, StatusChange{
		To: StatusPaused, Actor: req.Actor, Reason: strings.TrimSpace(req.Reason),
	})
	if err != nil {
		return gen.ShopSubscriptionRow{}, err
	}
	return res.Subscription, nil
}
