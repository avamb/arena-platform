package eventbot

// wizard_event_save.go — the event's own parts of an edit (name, description,
// poster, age, brand). They are written to the event itself, only the parts
// the person changed, and never travel with a date.

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/richtext"
)

// EventPatch is a partial update of an event: a nil part is left as it is.
type EventPatch struct {
	Name *string `json:"name,omitempty"`
	// Description "" removes the description.
	Description       *string `json:"description,omitempty"`
	DescriptionFormat string  `json:"description_format,omitempty"`
	PosterMediaID     *string `json:"poster_media_id,omitempty"`
	AgeRating         *string `json:"age_rating,omitempty"`
}

func (p EventPatch) empty() bool { return p == EventPatch{} }

// EventWriter writes the event's own parts.
type EventWriter interface {
	PatchEvent(ctx context.Context, jwt string, orgID, eventID uuid.UUID, patch EventPatch) (openapi.EventItem, error)
	// PutEventPromoter sets the event's brand; "" is the organization itself.
	PutEventPromoter(ctx context.Context, jwt string, orgID, eventID uuid.UUID, promoterID string) error
}

func eventPath(orgID, eventID uuid.UUID) string {
	return "/v1/organizations/" + orgID.String() + "/events/" + eventID.String()
}

// PatchEvent changes the given parts of an event and answers it as stored.
func (c *ArenaClient) PatchEvent(ctx context.Context, jwt string, orgID, eventID uuid.UUID, patch EventPatch) (openapi.EventItem, error) {
	var out openapi.EventEnvelope
	err := c.do(ctx, http.MethodPatch, eventPath(orgID, eventID), jwt, patch, &out)
	return out.Event, err
}

// PutEventPromoter links the event to a promoter, or to the organization.
func (c *ArenaClient) PutEventPromoter(ctx context.Context, jwt string, orgID, eventID uuid.UUID, promoterID string) error {
	var value any
	if promoterID != "" {
		value = promoterID
	}
	return c.do(ctx, http.MethodPut, eventPath(orgID, eventID)+"/promoter", jwt, map[string]any{"promoter_id": value}, nil)
}

// eventPatch is the changed parts of an edited event, the brand aside.
func (d *Draft) eventPatch() EventPatch {
	var p EventPatch
	if d.Mode != ModeEdit || d.Loaded == nil {
		return p
	}
	if d.fieldChanged("name") {
		p.Name = &d.Event.Name
	}
	if d.descriptionChanged() {
		text, format := d.bundleDescription()
		if format == "" {
			format = richtext.FormatText
		}
		p.Description, p.DescriptionFormat = &text, format
	}
	if d.fieldChanged("poster") && d.Event.PosterMediaID != "" {
		p.PosterMediaID = &d.Event.PosterMediaID
	}
	if d.fieldChanged("age") {
		p.AgeRating = &d.Event.Age
	}
	return p
}

// saveEventParts writes the changed parts of an edited event. Each write that
// went through is folded into Loaded at once: a retry then sends only what is
// missing, and the "changed elsewhere" check knows the bot's own write.
func (w *Wizard) saveEventParts(ctx context.Context, io EventWriter, ws WizSession, d *Draft) error {
	if d.Mode != ModeEdit || d.Loaded == nil {
		return nil
	}
	patch := d.eventPatch()
	promoter := d.fieldChanged("promoter")
	if patch.empty() && !promoter {
		return nil
	}
	eventID, err := uuid.Parse(d.Event.EventID)
	if err != nil {
		return err
	}
	l := &d.Loaded.Event
	if !patch.empty() {
		ev, err := io.PatchEvent(ctx, ws.JWT, ws.OrgID, eventID, patch)
		if err != nil {
			return err
		}
		l.Name, l.Age = d.Event.Name, d.Event.Age
		l.Description, l.DescriptionFormat = d.Event.Description, d.Event.DescriptionFormat
		l.PosterMediaID, l.PosterW, l.PosterH = d.Event.PosterMediaID, d.Event.PosterW, d.Event.PosterH
		d.recordSavedStamp(&ev.UpdatedAt)
	}
	if promoter {
		if err := io.PutEventPromoter(ctx, ws.JWT, ws.OrgID, eventID, d.Event.PromoterID); err != nil {
			return err
		}
		l.PromoterID, l.PromoterName = d.Event.PromoterID, d.Event.PromoterName
	}
	return nil
}

// draftEventOf reads the event's own parts into the draft's form. The
// description is the canonical text, never a translation.
func draftEventOf(ev openapi.EventItem) DraftEvent {
	e := DraftEvent{
		EventID:           ev.Id.String(),
		UpdatedAt:         editStamp(ev.UpdatedAt),
		Name:              ev.Name,
		Age:               deref(ev.AgeRating),
		PromoterName:      deref(ev.PromoterName),
		Description:       eventDescriptionBase(ev),
		DescriptionFormat: descriptionFormatOf(ev.DescriptionFormat),
	}
	if ev.PromoterId != nil {
		e.PromoterID = ev.PromoterId.String()
	}
	if ev.PosterMediaId != nil {
		e.PosterMediaID = ev.PosterMediaId.String()
	}
	return e
}

// adoptEvent brings the draft up to the event as the site has it now, right
// before a save: a part the person did not change takes the site's value, a
// part they changed stays theirs and is compared with the site's value.
func (d *Draft) adoptEvent(ev openapi.EventItem) {
	if d.Mode != ModeEdit || d.Loaded == nil {
		return
	}
	now := draftEventOf(ev)
	name, desc, poster := d.fieldChanged("name"), d.descriptionChanged(), d.fieldChanged("poster")
	age, promoter := d.fieldChanged("age"), d.fieldChanged("promoter")
	e, l := &d.Event, &d.Loaded.Event
	l.Name, l.Age = now.Name, now.Age
	l.Description, l.DescriptionFormat = now.Description, now.DescriptionFormat
	l.PosterMediaID, l.PromoterID, l.PromoterName = now.PosterMediaID, now.PromoterID, now.PromoterName
	if !name {
		e.Name = now.Name
	}
	if !desc {
		e.Description, e.DescriptionFormat = now.Description, now.DescriptionFormat
	}
	if !poster {
		e.PosterMediaID = now.PosterMediaID
	}
	if !age {
		e.Age = now.Age
	}
	if !promoter {
		e.PromoterID, e.PromoterName = now.PromoterID, now.PromoterName
	}
	e.UpdatedAt, l.UpdatedAt = now.UpdatedAt, now.UpdatedAt
	// A date added now follows what the event is today, not when it was opened.
	d.Publish = string(ev.Status) == "published"
	d.refreshChanged()
}
