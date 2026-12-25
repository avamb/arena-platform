package himports

// import_publish.go — what an import does with the status of the event and of
// its sessions. The rules of publishing are shared with the status route
// (eventpublish).

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	catalogdomain "github.com/abhteam/arena_new/apps/backend/internal/domain/catalog"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventpublish"
)

// publishOutcome is what the import did to the statuses beside the addressed
// session's own.
type publishOutcome struct {
	// EventPublished reports that THIS import published the event.
	EventPublished bool
	// Scheduled are the draft sessions that went on sale with it, the
	// addressed one included when it was created in a published event.
	Scheduled []uuid.UUID
}

// applyStatuses is the last catalog step of an import. publish:true publishes
// the event with every draft session of it. Anything else asks for no
// publication, and in an event that is already published:
//   - a session created by a bundle that leaves publish out goes on sale with
//     the event, as any session of it;
//   - a session created with publish:false is a draft, as the caller said;
//   - a session that existed as a draft stays one, because somebody keeps it so.
//
// A session left a draft there is named by import.session_left_draft.
// A session with nothing to sell never leaves the draft here. The event's
// sessions are locked (gen.LockEventSessions) before anything of this runs.
func (h *Handler) applyStatuses(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan, eventID, sessionID uuid.UUID, created bool, warnings *warningSink) (publishOutcome, error) {
	if plan.Request.Publish {
		return h.applyPublish(ctx, q, tx, plan, eventID, warnings)
	}
	event, err := q.GetEventRaw(ctx, eventID)
	if err != nil {
		return publishOutcome{}, fmt.Errorf("read event status: %w", err)
	}
	if event.Status != "published" {
		return publishOutcome{}, nil
	}
	session, err := q.GetSessionByID(ctx, sessionID, eventID)
	if err != nil {
		return publishOutcome{}, fmt.Errorf("read session status: %w", err)
	}
	if session.Status != "draft" {
		return publishOutcome{}, nil
	}
	sellable, err := eventpublish.Sellable(ctx, q, session)
	if err != nil {
		return publishOutcome{}, err
	}
	if !created || !sellable || !plan.Request.PublishUnset {
		warnings.add(WarnSessionLeftDraft,
			"the event is published but session "+sessionID.String()+" is still a draft; send publish:true to put it on sale")
		return publishOutcome{}, nil
	}
	if plan.Mode.DryRun {
		return publishOutcome{}, nil
	}
	scheduled, err := eventpublish.Schedule(ctx, tx, eventID, []uuid.UUID{sessionID})
	if err != nil {
		return publishOutcome{}, fmt.Errorf("schedule session: %w", err)
	}
	return publishOutcome{Scheduled: scheduled}, nil
}

// applyPublish moves the event to 'published' when the standard publish gate
// (AB-42: at least one session, every session priced or sold by a partner)
// allows it, and its draft sessions to 'scheduled' with it. A refusal is a
// warning, never a failure — the catalog rows imported successfully and the
// operator can publish manually after fixing the cause.
//
// EventPublished tells the transition from a no-op (already published) and
// from a refusal: the caller fires the catalog-change notification by it,
// AFTER the enclosing transaction commits — see handleImport in
// bil24_session.go for why that must not happen here.
func (h *Handler) applyPublish(ctx context.Context, q *gen.Queries, tx pgx.Tx, plan importPlan, eventID uuid.UUID, warnings *warningSink) (publishOutcome, error) {
	event, err := q.GetEventRaw(ctx, eventID)
	if err != nil {
		return publishOutcome{}, fmt.Errorf("read event before publish: %w", err)
	}
	if event.Status == "published" {
		return publishOutcome{}, nil
	}
	if !catalogdomain.IsValidEventTransition(event.Status, "published") {
		warnings.add(WarnPublishSkipped,
			"publish requested but the event cannot move from "+event.Status+" to published")
		return publishOutcome{}, nil
	}
	gate, err := eventpublish.Inspect(ctx, q, eventID)
	if err != nil {
		return publishOutcome{}, fmt.Errorf("publish gate: %w", err)
	}
	if !gate.Open() {
		reason := "the event has no session"
		if len(gate.Unpriced) > 0 {
			reason = "session " + gate.Unpriced[0].String() + " has no ticket tier"
		}
		warnings.add(WarnPublishSkipped, "publish requested but "+reason)
		return publishOutcome{}, nil
	}

	// A dry run stops at the gate: it reports the gate's warnings, never the
	// transition itself.
	if plan.Mode.DryRun {
		return publishOutcome{}, nil
	}
	if _, err := q.UpdateEventStatus(ctx, eventID, plan.OrgID, "published"); err != nil {
		return publishOutcome{}, fmt.Errorf("publish event: %w", err)
	}
	scheduled, err := eventpublish.Schedule(ctx, tx, eventID, gate.Drafts)
	if err != nil {
		return publishOutcome{}, fmt.Errorf("schedule sessions: %w", err)
	}
	return publishOutcome{EventPublished: true, Scheduled: scheduled}, nil
}

// sessionsOnSale names the addressed session and the ones scheduled with it,
// for the notification of a published event.
func (r importResult) sessionsOnSale() []string {
	out := []string{r.SessionID.String()}
	for _, id := range r.Scheduled {
		if id != r.SessionID {
			out = append(out, id.String())
		}
	}
	return out
}
