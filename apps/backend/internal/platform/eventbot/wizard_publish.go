package eventbot

// wizard_publish.go — whether a date added to an event goes on sale at once.
//
// A date joins its event as the event is now: a published event takes it
// published, whatever the draft was told when it was opened or created. The
// status is read right before the date is written, and the person is told
// before the save, never after it.

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
)

// followStatus takes the event's status for the dates the draft adds. A new
// event that is not published keeps the person's choice. It reports that the
// dates go on sale at once and the person was not told so.
func (d *Draft) followStatus(ev openapi.EventItem) (turned bool) {
	published := string(ev.Status) == "published"
	turned = published && !d.Publish
	if published || d.Mode == ModeEdit {
		d.Publish = published
	}
	return turned
}

// readStatus is followStatus with a read of the event, for a date that is
// about to join it. There is nothing to read while the event does not exist.
func (w *Wizard) readStatus(ctx context.Context, io SaveIO, ws WizSession, d *Draft) (turned bool, err error) {
	id := d.Event.EventID
	if id == "" {
		id = d.Saved.EventID
	}
	site, ok := io.(EditIO)
	if !ok || id == "" {
		return false, nil
	}
	eventID, err := uuid.Parse(id)
	if err != nil {
		return false, err
	}
	ev, err := site.GetEvent(ctx, ws.JWT, eventID)
	if err != nil {
		return false, err
	}
	return d.followStatus(ev), nil
}

// datesToAdd is the dates of the plan that are not on the site yet.
func (d *Draft) datesToAdd() []string {
	var out []string
	for i, p := range d.sendPlan() {
		if s := d.Sessions[i]; p && s.SessionID == "" && !s.Gone && !d.savedDone(i) {
			out = append(out, dateLabel(s))
		}
	}
	return out
}

// onSaleNote says which new dates buyers see as soon as they are saved, "" for
// none.
func (w *Wizard) onSaleNote(loc string, d *Draft) string {
	if dates := d.datesToAdd(); d.Publish && len(dates) > 0 {
		return w.texts.T(loc, "bot.wz.preview_on_sale", map[string]any{"List": strings.Join(dates, ", ")})
	}
	return ""
}
