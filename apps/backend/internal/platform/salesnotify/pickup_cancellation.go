package salesnotify

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/sessionchange"
)

// handoverListURL is the provisional Event Center path until stage 7.2a.
func handoverListURL(sessionID uuid.UUID) string {
	return "/sessions/" + sessionID.String() + "/handover"
}

// PickupCancellationHandler sends the message only to the organizer's chats.
func (d *Dispatcher) PickupCancellationHandler(eventCenterURL string) func(context.Context, []byte) error {
	base := strings.TrimRight(eventCenterURL, "/")
	if base == "" {
		base = "https://events.arenasoldout.com"
	}
	return func(ctx context.Context, payload []byte) error {
		var p sessionchange.PickupCancellationPayload
		if err := json.Unmarshal(payload, &p); err != nil {
			return fmt.Errorf("sales.notify: read pickup cancellation: %w", err)
		}
		if p.SessionID == uuid.Nil || p.OrgID == uuid.Nil {
			return fmt.Errorf("sales.notify: pickup cancellation needs a session and organization")
		}
		text := fmt.Sprintf("<b>Session cancelled</b>\n%s\nProduct orders awaiting pickup: <b>%d</b>\n<a href=\"%s\">Open the pickup list</a>",
			esc(p.EventName), p.Unclaimed, esc(base+handoverListURL(p.SessionID)))
		chats, delivered, err := d.AnnounceToOrg(ctx, p.OrgID.String(), text)
		if err != nil {
			return err
		}
		if chats > 0 && delivered == 0 {
			return fmt.Errorf("sales.notify: no organizer chat accepted the pickup cancellation")
		}
		return nil
	}
}
