package shopsub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Journal event kinds (shop_subscription_events.kind).
const (
	EventCreated        = "created"
	EventStatusChanged  = "status_changed"
	EventCycleCreated   = "cycle_created"
	EventCycleState     = "cycle_state"
	EventSkipped        = "skipped"
	EventUnskipped      = "unskipped"
	EventItemsChanged   = "items_changed"
	EventAddressChanged = "address_changed"
)

// Event is one journal entry. Data must never hold the card token: Append
// refuses any key that names a token, at any depth.
type Event struct {
	SubscriptionID uuid.UUID
	Kind           string
	Actor          Actor
	Channel        string
	Data           map[string]any
}

// errTokenInJournal is a programming error: the card token must never reach
// the journal (spec 73 §3.3).
var errTokenInJournal = fmt.Errorf("shopsub: journal data must not carry a token")

// Append writes one journal entry with q, which must be bound to the
// caller's transaction (gen.New(tx) or Queries.WithTx(tx)). The journal is
// INSERT only: the database refuses UPDATE and DELETE (migration 0247).
func Append(ctx context.Context, q *gen.Queries, e Event) error {
	_, err := appendID(ctx, q, e)
	return err
}

// appendID is Append answering the id of the entry it wrote (the event a
// letter is keyed on, letters.go).
func appendID(ctx context.Context, q *gen.Queries, e Event) (uuid.UUID, error) {
	if e.SubscriptionID == uuid.Nil || e.Kind == "" {
		return uuid.Nil, fmt.Errorf("shopsub: journal entry without subscription or kind")
	}
	switch e.Actor.Type {
	case ActorBuyer, ActorOperator, ActorSystem:
	default:
		return uuid.Nil, fmt.Errorf("shopsub: journal entry with actor type %q", e.Actor.Type)
	}
	if mentionsToken(e.Data) {
		return uuid.Nil, errTokenInJournal
	}
	var raw json.RawMessage
	if len(e.Data) > 0 {
		b, err := json.Marshal(e.Data)
		if err != nil {
			return uuid.Nil, fmt.Errorf("shopsub: journal data: %w", err)
		}
		raw = b
	}
	row, err := q.InsertShopSubscriptionEvent(ctx, gen.ShopSubscriptionEventRow{
		SubscriptionID: e.SubscriptionID, Kind: e.Kind, ActorType: e.Actor.Type, ActorID: e.Actor.ID,
		Channel: e.Channel, Data: raw,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("shopsub: journal: %w", err)
	}
	return row.ID, nil
}

// mentionsToken reports a key containing "token" anywhere in v.
func mentionsToken(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if strings.Contains(strings.ToLower(k), "token") || mentionsToken(x) {
				return true
			}
		}
	case []any:
		for _, x := range t {
			if mentionsToken(x) {
				return true
			}
		}
	case []map[string]any:
		for _, x := range t {
			if mentionsToken(x) {
				return true
			}
		}
	}
	return false
}
