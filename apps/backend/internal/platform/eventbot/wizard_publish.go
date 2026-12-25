package eventbot

// wizard_publish.go — whether a date added to an event goes on sale at once.
//
// A date joins its event as the event is now: a published event takes it
// published, whatever the draft was told when it was opened or created. The
// status is read right before the date is written, and the person is told
// before the save, never after it.

import (
	"context"
	"errors"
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
	ev, err := readTarget(ctx, io, ws, d)
	if err != nil || ev == nil {
		return false, err
	}
	return d.followStatus(*ev), nil
}

// checkPending compares the publication a stored bundle asks for with the
// event as it is now. When they differ nothing may be sent: the bundle takes
// the event's status, under the same key, and the text for the person is
// returned. The next save then sends what they have read.
func (w *Wizard) checkPending(ctx context.Context, io SaveIO, ws WizSession, d *Draft) (string, error) {
	ev, err := readTarget(ctx, io, ws, d)
	if err != nil || ev == nil {
		return "", err
	}
	published := string(ev.Status) == "published"
	if d.Saved.Pending.Bundle.Publish == published {
		return "", nil
	}
	d.Saved.Pending.Bundle.Publish, d.Publish = published, published
	if published {
		return w.texts.T(ws.Locale, "bot.wz.published_meanwhile", nil), nil
	}
	return w.texts.T(ws.Locale, "bot.wz.unpublished_meanwhile", nil), nil
}

// readTarget reads the event the draft's dates join, nil when there is none yet.
func readTarget(ctx context.Context, io SaveIO, ws WizSession, d *Draft) (*openapi.EventItem, error) {
	id := d.Event.EventID
	if id == "" {
		id = d.Saved.EventID
	}
	site, ok := io.(EditIO)
	if !ok || id == "" {
		return nil, nil
	}
	eventID, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	ev, err := site.GetEvent(ctx, ws.JWT, eventID)
	if err != nil {
		return nil, err
	}
	if ev.Id != eventID {
		return nil, errors.New("eventbot: the answer is not the event that was asked for")
	}
	return &ev, nil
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
