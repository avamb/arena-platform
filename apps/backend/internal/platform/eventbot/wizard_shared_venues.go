package eventbot

import (
	"context"
	"net/http"

	"github.com/google/uuid"
)

// sharedVenueMark leads the button of a venue another organization owns and
// the platform verified (migration 0182).
const sharedVenueMark = "✓ "

// SharedVenueIO is the optional extension of RefIO that lists the venues the
// platform verified for every organization. A reference source without it
// simply shows the organization's own venues, as before.
type SharedVenueIO interface {
	// SharedVenues lists verified venues of other organizations, narrowed to a
	// city and/or a country (ISO 3166-1 alpha-2); "" means any.
	SharedVenues(ctx context.Context, jwt string, orgID uuid.UUID, cityID, countryISO2 string) ([]VenueRef, error)
}

// sharedVenues is the shared-venue list or nothing: it is a convenience on top
// of the organization's own venues, so a failed read never stops the wizard.
func (w *Wizard) sharedVenues(ctx context.Context, ws WizSession, cityID, countryISO2 string) []VenueRef {
	io, ok := w.refs.(SharedVenueIO)
	if !ok {
		return nil
	}
	venues, err := io.SharedVenues(ctx, ws.JWT, ws.OrgID, cityID, countryISO2)
	if err != nil {
		return nil
	}
	for i := range venues {
		venues[i].Shared = true
	}
	return venues
}

// VenueByIDIO is the optional extension of RefIO that reads one venue by its
// id, whatever its status: an event may stand at a venue the lists leave out.
type VenueByIDIO interface {
	VenueByID(ctx context.Context, jwt, id string) (VenueRef, error)
}

// venuesOf is the venues of the dates of an edited event, by id. A failed read
// is an error, never an empty answer; a venue nobody may show stays out of the
// map, and its zone is then not known.
func (w *Wizard) venuesOf(ctx context.Context, ws WizSession, ids []string) (map[string]VenueRef, error) {
	out := map[string]VenueRef{}
	take := func(venues []VenueRef) {
		for _, v := range venues {
			if v.Timezone != "" || out[v.ID].ID == "" {
				out[v.ID] = v
			}
		}
	}
	missing := func() []string {
		var left []string
		for _, id := range ids {
			if _, ok := zoneOf(out[id]); !ok && !contains(left, id) {
				left = append(left, id)
			}
		}
		return left
	}
	own, err := w.refs.Venues(ctx, ws.JWT, ws.OrgID)
	if err != nil {
		return nil, err
	}
	take(own)
	if len(missing()) == 0 {
		return out, nil
	}
	// An event may sit at a venue another organization owns and the platform
	// verified: its name and zone come from the shared list.
	if io, ok := w.refs.(SharedVenueIO); ok {
		shared, err := io.SharedVenues(ctx, ws.JWT, ws.OrgID, "", "")
		if err != nil {
			return nil, err
		}
		for i := range shared {
			shared[i].Shared = true
		}
		take(shared)
	}
	if io, ok := w.refs.(VenueByIDIO); ok {
		for _, id := range missing() {
			v, err := io.VenueByID(ctx, ws.JWT, id)
			if (IsAPIError(err, http.StatusNotFound) && APIErrorCode(err) == "venue.not_found") || IsAPIError(err, http.StatusForbidden) {
				continue
			}
			if err != nil {
				return nil, err
			}
			take([]VenueRef{v})
		}
	}
	return out, nil
}

func hasVenueID(venues []VenueRef, id string) bool {
	for _, v := range venues {
		if v.ID == id {
			return true
		}
	}
	return false
}
