package eventbot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/http/openapi"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/audit"
)

// The ArenaClient half the wizard uses: references, "+ new …" creations,
// the poster upload and the event-bundle import. It implements RefIO.

// Countries lists the geo countries in lang.
func (c *ArenaClient) Countries(ctx context.Context, jwt, lang string) ([]RefItem, error) {
	var out openapi.GeoCountriesResponse
	if err := c.do(ctx, http.MethodGet, "/v1/geo/countries?lang="+url.QueryEscape(NormalizeLocale(lang))+"&limit=250", jwt, nil, &out); err != nil {
		return nil, err
	}
	items := make([]RefItem, 0, len(out.Countries))
	for _, x := range out.Countries {
		items = append(items, RefItem{ID: x.Id.String(), Name: x.Name, ISO2: x.Iso2, Currency: x.Currency, Region: x.Region})
	}
	return items, nil
}

// Cities lists the cities of a country in lang.
func (c *ArenaClient) Cities(ctx context.Context, jwt, countryID, lang string) ([]RefItem, error) {
	var out openapi.GeoCitiesResponse
	q := "/v1/geo/cities?country_id=" + url.QueryEscape(countryID) + "&lang=" + url.QueryEscape(NormalizeLocale(lang)) + "&limit=250"
	if err := c.do(ctx, http.MethodGet, q, jwt, nil, &out); err != nil {
		return nil, err
	}
	items := make([]RefItem, 0, len(out.Cities))
	for _, x := range out.Cities {
		items = append(items, RefItem{ID: x.Id.String(), Name: x.Name, ISO2: x.CountryIso2})
	}
	return items, nil
}

// Venues lists the organization's venues.
func (c *ArenaClient) Venues(ctx context.Context, jwt string, orgID uuid.UUID) ([]VenueRef, error) {
	var out struct {
		Venues []openapi.VenueItem `json:"venues"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/venues", jwt, nil, &out); err != nil {
		return nil, err
	}
	items := make([]VenueRef, 0, len(out.Venues))
	for _, v := range out.Venues {
		if string(v.Status) == "archived" {
			continue
		}
		items = append(items, venueRefFrom(v))
	}
	return items, nil
}

// VenueByID reads one venue, an archived one too.
func (c *ArenaClient) VenueByID(ctx context.Context, jwt, id string) (VenueRef, error) {
	var out struct {
		Venue openapi.VenueItem `json:"venue"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/venues/"+url.PathEscape(id), jwt, nil, &out); err != nil {
		return VenueRef{}, err
	}
	return venueRefFrom(out.Venue), nil
}

func venueRefFrom(v openapi.VenueItem) VenueRef {
	r := VenueRef{ID: v.Id.String(), Name: v.Name}
	if v.CityId != nil {
		r.CityID = v.CityId.String()
	}
	if v.Country != nil {
		r.CountryISO2 = strings.ToUpper(*v.Country)
	}
	if v.Timezone != nil {
		r.Timezone = *v.Timezone
	}
	if v.CapacityDefault != nil {
		r.Capacity = *v.CapacityDefault
	}
	return r
}

// Promoters lists the organization's promoters (archived ones excluded).
func (c *ArenaClient) Promoters(ctx context.Context, jwt string, orgID uuid.UUID) ([]RefItem, error) {
	var out openapi.PromoterListEnvelope
	if err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/promoters", jwt, nil, &out); err != nil {
		return nil, err
	}
	items := make([]RefItem, 0, len(out.Promoters))
	for _, p := range out.Promoters {
		if p.Archived {
			continue
		}
		item := RefItem{ID: p.Id.String(), Name: p.Name}
		if p.Slug != nil {
			item.Slug = *p.Slug
		}
		items = append(items, item)
	}
	return items, nil
}

// Channels lists the organization's sales channels.
func (c *ArenaClient) Channels(ctx context.Context, jwt string, orgID uuid.UUID) ([]RefItem, error) {
	var out struct {
		Channels []openapi.Channel `json:"channels"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/channels", jwt, nil, &out); err != nil {
		return nil, err
	}
	items := make([]RefItem, 0, len(out.Channels))
	for _, ch := range out.Channels {
		items = append(items, RefItem{ID: ch.Id.String(), Name: ch.Name})
	}
	return items, nil
}

// CreateCity adds (or finds) a city of the country by name.
func (c *ArenaClient) CreateCity(ctx context.Context, jwt string, orgID uuid.UUID, countryID, name, lang string) (RefItem, error) {
	loc := NormalizeLocale(lang)
	var out openapi.OrgCityResponse
	body := map[string]any{"country_id": countryID, "name": name, "locale": loc}
	if err := c.do(ctx, http.MethodPost, "/v1/organizations/"+orgID.String()+"/cities", jwt, body, &out); err != nil {
		return RefItem{}, err
	}
	return RefItem{ID: out.City.Id.String(), Name: out.City.Name, ISO2: out.City.CountryIso2}, nil
}

// CreateVenue adds a venue of the organization.
func (c *ArenaClient) CreateVenue(ctx context.Context, jwt string, orgID uuid.UUID, v VenueCreate) (VenueRef, error) {
	body := map[string]any{
		"name":     v.Name,
		"country":  strings.ToUpper(v.CountryISO2),
		"timezone": v.Timezone,
		"status":   "active",
	}
	path := "/v1/organizations/" + orgID.String() + "/venues"
	if v.CityID == "" && v.CityName != "" {
		// A city that is only a name (a country outside the reference, or a
		// city the person typed): the server finds or creates the city, and the
		// country when the reference lacks it, in the venue's own transaction.
		body["country_iso2"] = strings.ToUpper(v.CountryISO2)
		body["city_name"] = v.CityName
		if v.Lang != "" {
			path += "?lang=" + url.QueryEscape(NormalizeLocale(v.Lang))
		}
	} else {
		body["city_id"] = v.CityID
	}
	if v.Address != "" {
		body["address_line1"] = v.Address
	}
	if v.Capacity > 0 {
		body["capacity_default"] = v.Capacity
	}
	var out struct {
		Venue          openapi.VenueItem            `json:"venue"`
		City           *openapi.VenueCreatedCity    `json:"city"`
		CreatedCountry *openapi.VenueCreatedCountry `json:"created_country"`
	}
	if err := c.do(ctx, http.MethodPost, path, jwt, body, &out); err != nil {
		return VenueRef{}, err
	}
	ref := venueRefFrom(out.Venue)
	if out.City != nil {
		ref.NewCity = &RefItem{ID: out.City.Id.String(), Name: out.City.Name, ISO2: out.City.CountryIso2}
	}
	if out.CreatedCountry != nil {
		ref.NewCountry = &RefItem{ID: out.CreatedCountry.Id.String(), Name: out.CreatedCountry.Name,
			ISO2: out.CreatedCountry.Iso2, Currency: out.CreatedCountry.Currency, Region: out.CreatedCountry.Region}
		// The world list says "in reference" for this country from now on.
		c.world.drop()
	}
	return ref, nil
}

// CreatePromoter adds a promoter of the organization.
func (c *ArenaClient) CreatePromoter(ctx context.Context, jwt string, orgID uuid.UUID, name, legalID string) (RefItem, error) {
	body := map[string]any{"name": name}
	if legalID != "" {
		body["legal_id"] = legalID
	}
	var out openapi.PromoterEnvelope
	if err := c.do(ctx, http.MethodPost, "/v1/organizations/"+orgID.String()+"/promoters", jwt, body, &out); err != nil {
		return RefItem{}, err
	}
	return RefItem{ID: out.Promoter.Id.String(), Name: out.Promoter.Name}, nil
}

// UploadedMedia is what POST /v1/media answers.
type UploadedMedia struct {
	ID     string `json:"id"`
	Width  *int32 `json:"width"`
	Height *int32 `json:"height"`
}

// UploadPoster stores the poster bytes as an event_poster media object of
// the organization and returns its id.
func (c *ArenaClient) UploadPoster(ctx context.Context, jwt string, orgID uuid.UUID, filename, contentType string, data []byte) (UploadedMedia, error) {
	return c.UploadMedia(ctx, jwt, orgID, "event_poster", filename, contentType, data)
}

// UploadMedia stores bytes as a media object of the organization under the
// given owner type (event_poster, event_gallery, event_report) and returns it.
func (c *ArenaClient) UploadMedia(ctx context.Context, jwt string, orgID uuid.UUID, ownerType, filename, contentType string, data []byte) (UploadedMedia, error) {
	return c.UploadOwnedMedia(ctx, jwt, orgID, ownerType, "", filename, contentType, data)
}

// UploadOwnedMedia is UploadMedia for an object that belongs to one row (a
// seating plan's SVG names its plan); ownerID may be empty.
func (c *ArenaClient) UploadOwnedMedia(ctx context.Context, jwt string, orgID uuid.UUID, ownerType, ownerID, filename, contentType string, data []byte) (UploadedMedia, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("owner_type", ownerType)
	_ = mw.WriteField("org_id", orgID.String())
	if ownerID != "" {
		_ = mw.WriteField("owner_id", ownerID)
	}
	// The type must travel: CreateFormFile labels the part
	// application/octet-stream, and a poster stored under that type was
	// skipped by the import's side-load ("not an image") until 2026-09-30.
	_ = mw.WriteField("content_type", contentType)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return UploadedMedia{}, err
	}
	if _, err := part.Write(data); err != nil {
		return UploadedMedia{}, err
	}
	if err := mw.Close(); err != nil {
		return UploadedMedia{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/media", &buf)
	if err != nil {
		return UploadedMedia{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+jwt)
	// This request bypasses c.do, so it names the client itself.
	req.Header.Set(audit.HeaderClientChannel, ClientChannel)
	res, err := c.http.Do(req)
	if err != nil {
		return UploadedMedia{}, fmt.Errorf("POST /v1/media: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return UploadedMedia{}, &APIError{Status: res.StatusCode, Code: "media.upload_failed", Message: strings.TrimSpace(string(raw))}
	}
	// The API answers {"media_object": {...}}; until 2026-09-30 this decoded
	// a flat object and the id came back empty, so no bot-created event
	// ever carried its poster into the publish — silently.
	var env struct {
		MediaObject UploadedMedia `json:"media_object"`
	}
	if err := decodeJSON(raw, &env); err != nil {
		return UploadedMedia{}, err
	}
	if env.MediaObject.ID == "" {
		return UploadedMedia{}, fmt.Errorf("POST /v1/media: answer carries no media_object.id: %s", truncate(strings.TrimSpace(string(raw)), 200))
	}
	return env.MediaObject, nil
}

// MediaSignedURL returns a short-lived download URL of a media object, the
// value the event-bundle's bigPosterUrl takes.
func (c *ArenaClient) MediaSignedURL(ctx context.Context, jwt, mediaID string) (string, error) {
	// The object sits under media_object, like every /v1/media answer.
	var out struct {
		MediaObject struct {
			SignedURL string `json:"signed_url"`
		} `json:"media_object"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/media/"+url.PathEscape(mediaID), jwt, nil, &out); err != nil {
		return "", err
	}
	if out.MediaObject.SignedURL == "" {
		return "", fmt.Errorf("GET /v1/media/%s: answer carries no media_object.signed_url", mediaID)
	}
	return out.MediaObject.SignedURL, nil
}

// ImportResult is the event-bundle import response the wizard reads.
type ImportResult struct {
	EventID   string `json:"event_id"`
	SessionID string `json:"session_id"`
	CompatIDs struct {
		ActionID      int64 `json:"action_id"`
		ActionEventID int64 `json:"action_event_id"`
	} `json:"compat_ids"`
	Warnings []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"warnings"`
	// EventUpdatedAt is the event's updated_at as this import left it; the
	// edit wizard takes it as its new "seen" mark, so its own write is never
	// reported as an edit made elsewhere. Nil from an older server.
	EventUpdatedAt *time.Time `json:"event_updated_at"`
}

// ImportEventBundle posts one date of the event.
func (c *ArenaClient) ImportEventBundle(ctx context.Context, jwt string, orgID uuid.UUID, req bil24compat.ImportSessionRequest) (ImportResult, error) {
	var out ImportResult
	err := c.do(ctx, http.MethodPost, "/v1/organizations/"+orgID.String()+"/imports/event-bundle", jwt, req, &out)
	return out, err
}

// OrganizationSlug returns the organization's public slug (its storefront
// path), or "" when it cannot be read.
func (c *ArenaClient) OrganizationSlug(ctx context.Context, jwt string, orgID uuid.UUID) (string, error) {
	var out struct {
		Organization openapi.OrganizationItem `json:"organization"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String(), jwt, nil, &out); err != nil {
		return "", err
	}
	return out.Organization.Slug, nil
}

// GetEvent reads one event (the org-read guarded route).
func (c *ArenaClient) GetEvent(ctx context.Context, jwt string, eventID uuid.UUID) (openapi.EventItem, error) {
	var out openapi.EventEnvelope
	err := c.do(ctx, http.MethodGet, "/v1/events/"+eventID.String(), jwt, nil, &out)
	return out.Event, err
}

// ListTiers lists a session's categories.
func (c *ArenaClient) ListTiers(ctx context.Context, jwt string, orgID, eventID, sessionID uuid.UUID) ([]openapi.TicketTierItem, error) {
	var out openapi.TicketTierListResponse
	path := "/v1/organizations/" + orgID.String() + "/events/" + eventID.String() + "/sessions/" + sessionID.String() + "/tiers"
	if err := c.do(ctx, http.MethodGet, path, jwt, nil, &out); err != nil {
		return nil, err
	}
	return out.Tiers, nil
}

// TiersWithLinks is ListTiers that also fails when the server could not read
// how the session's categories are linked.
func (c *ArenaClient) TiersWithLinks(ctx context.Context, jwt string, orgID, eventID, sessionID uuid.UUID) ([]openapi.TicketTierItem, error) {
	var out openapi.TicketTierListResponse
	if err := c.do(ctx, http.MethodGet, tiersPath(orgID, eventID, sessionID), jwt, nil, &out); err != nil {
		return nil, err
	}
	if out.ChainReadOk != nil && !*out.ChainReadOk {
		return nil, errLinksUnread
	}
	return out.Tiers, nil
}

var errLinksUnread = errors.New("eventbot: the links between the categories could not be read")

// TierPriceSchedule lists a category's scheduled price windows.
func (c *ArenaClient) TierPriceSchedule(ctx context.Context, jwt string, orgID, eventID, sessionID, tierID uuid.UUID) ([]openapi.TierPriceWindow, error) {
	var out openapi.TierPriceScheduleEnvelope
	path := "/v1/organizations/" + orgID.String() + "/events/" + eventID.String() + "/sessions/" + sessionID.String() + "/tiers/" + tierID.String() + "/price-schedule"
	if err := c.do(ctx, http.MethodGet, path, jwt, nil, &out); err != nil {
		return nil, err
	}
	return out.PriceSchedule.Windows, nil
}

// SharedVenues lists the venues of other organizations that the platform
// verified (GET /v1/organizations/{org_id}/shared-venues), narrowed to a city
// and/or a country.
func (c *ArenaClient) SharedVenues(ctx context.Context, jwt string, orgID uuid.UUID, cityID, countryISO2 string) ([]VenueRef, error) {
	var out struct {
		Venues []openapi.VenueItem `json:"venues"`
	}
	q := url.Values{"limit": {"200"}}
	if cityID != "" {
		q.Set("city_id", cityID)
	}
	if countryISO2 != "" {
		q.Set("country", countryISO2)
	}
	if err := c.do(ctx, http.MethodGet, "/v1/organizations/"+orgID.String()+"/shared-venues?"+q.Encode(), jwt, nil, &out); err != nil {
		return nil, err
	}
	items := make([]VenueRef, 0, len(out.Venues))
	for _, v := range out.Venues {
		ref := venueRefFrom(v)
		ref.Shared = true
		items = append(items, ref)
	}
	return items, nil
}
