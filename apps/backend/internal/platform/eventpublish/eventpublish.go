// Package eventpublish is what publishing an event means for its sessions:
// which of them stand in the way, and which leave the draft with the event.
// The status route (hcatalog) and the imports (himports) share it, so an event
// is published by one rule whichever way it goes on sale.
package eventpublish

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

// Gate is the state of an event's sessions for the AB-42 publish gate: an
// event may go on sale when it has a session and every session can be sold.
type Gate struct {
	// Sessions is the number of sessions of the event.
	Sessions int
	// Unpriced are the sessions with no ticket tier. A partner box office
	// sells its session itself: that one has no tier by design and is not here.
	Unpriced []uuid.UUID
	// Drafts are the sessions that leave the draft together with the event.
	Drafts []uuid.UUID
}

// Open reports whether the event may be published.
func (g Gate) Open() bool { return g.Sessions > 0 && len(g.Unpriced) == 0 }

// Inspect reads the gate of an event.
func Inspect(ctx context.Context, q *gen.Queries, eventID uuid.UUID) (Gate, error) {
	sessions, err := q.ListSessionsByEvent(ctx, eventID)
	if err != nil {
		return Gate{}, fmt.Errorf("list sessions: %w", err)
	}
	g := Gate{Sessions: len(sessions)}
	for _, s := range sessions {
		sellable, err := Sellable(ctx, q, s)
		if err != nil {
			return Gate{}, err
		}
		if !sellable {
			g.Unpriced = append(g.Unpriced, s.ID)
		}
		if s.Status == "draft" {
			g.Drafts = append(g.Drafts, s.ID)
		}
	}
	return g, nil
}

// Sellable reports whether a session has something to sell: a ticket tier, or
// a partner box office that sells it.
func Sellable(ctx context.Context, q *gen.Queries, s gen.SessionRow) (bool, error) {
	if s.SalesMode == gen.SessionSalesModeExternal {
		return true, nil
	}
	tiers, err := q.ListTicketTiersBySession(ctx, s.ID)
	if err != nil {
		return false, fmt.Errorf("list tiers: %w", err)
	}
	return len(tiers) > 0, nil
}

// Schedule moves the given draft sessions of an event to "scheduled" and
// answers the ones it moved. Other states, deleted sessions and sessions
// outside the event stay as they are. Draft -> scheduled moves nothing a buyer
// sees, so sessionchange queues no letter.
//
// The caller holds the lock of the event's sessions (gen.LockEventSessions),
// or created them in this transaction.
func Schedule(ctx context.Context, tx pgx.Tx, eventID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	q := gen.New(tx)
	var scheduled []uuid.UUID
	for _, id := range ids {
		before, err := sessionchange.Load(ctx, tx, id, false)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if before.EventID != eventID || before.State.Deleted || before.State.Status != "draft" {
			continue
		}
		if _, err := q.UpdateSession(ctx, id, eventID, nil, nil, nil, nil, nil, "scheduled", nil, nil, ""); err != nil {
			return nil, err
		}
		if _, err := sessionchange.Apply(ctx, tx, sessionchange.Input{SessionID: id, Old: before.State, Notice: sessionchange.NoticeFor(ctx, "")}); err != nil {
			return nil, err
		}
		scheduled = append(scheduled, id)
	}
	return scheduled, nil
}
