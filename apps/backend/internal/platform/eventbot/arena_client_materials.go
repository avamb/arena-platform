package eventbot

// arena_client_materials.go — the calls behind the bot's "Materials" screens
// (task 7-3, spec 40 §5.7): the photos, videos, "where else to buy" links, map
// point and photo report of an event page. The rules (the limits 6 / 4 / 3 /
// 1 / 30, the video link parser, the partner address check, the coordinate
// ranges, the organization of an uploaded photo) are arena-api's
// (hcatalog/event_materials.go, hmaterials/extras*.go); the bot only carries
// the answers. A photo is uploaded first (POST /v1/media with the owner type
// the section needs) and then attached by its media id.

import (
	"context"
	"net/http"
	"strconv"

	"github.com/google/uuid"
)

// materialSection names one list of an event's page materials.
type materialSection struct {
	Code      string // the callback code: g v p m r
	Path      string // the route segment under .../events/{event_id}/
	OrderKey  string // the key of PUT .../order, "" when the section has no list
	OwnerType string // the media owner type of a photo section, "" otherwise
	Max       int    // the limit the API enforces (it reports its own as max_items)
	// Tour marks a section of a TOUR (event_series): its route sits under
	// .../series/{series_id}/ instead of .../events/{event_id}/.
	Tour bool
}

// The sections, in the order of the menu.
var materialSections = []materialSection{
	{Code: "g", Path: "media-items", OrderKey: "item_ids", OwnerType: "event_gallery", Max: 6},
	{Code: "v", Path: "videos", OrderKey: "video_ids", Max: 4},
	{Code: "p", Path: "partner-links", OrderKey: "link_ids", Max: 3},
	{Code: "m", Path: "map-point", Max: 1},
	{Code: "r", Path: "photo-report", OrderKey: "photo_ids", OwnerType: "event_report", Max: 30},
}

// tourMaterialSections are the two lists of a tour (migration 0253): photos
// and video links, with the same JSON shapes as the event's gallery and
// videos.
var tourMaterialSections = []materialSection{
	{Code: "g", Path: "photos", OrderKey: "item_ids", OwnerType: "event_series", Max: 30, Tour: true},
	{Code: "v", Path: "videos", OrderKey: "video_ids", Max: 10, Tour: true},
}

func materialSectionByCode(code string) (materialSection, bool) {
	return sectionByCode(materialSections, code)
}

func sectionByCode(list []materialSection, code string) (materialSection, bool) {
	for _, s := range list {
		if s.Code == code {
			return s, true
		}
	}
	return materialSection{}, false
}

// isPhoto reports whether the section holds uploaded pictures.
func (s materialSection) isPhoto() bool { return s.OwnerType != "" }

// The API's codes for a refused materials call.
const (
	matCodeGalleryFull    = "event.gallery_full"
	matCodeVideosFull     = "event.videos_full"
	matCodePartnersFull   = "event.partner_links_full"
	matCodeReportFull     = "event.report_photos_full"
	matCodeInvalidMedia   = "event.invalid_media"
	matCodeInvalidReport  = "event.invalid_report_media"
	matCodeInvalidCaption = "event.invalid_caption"
	matCodeInvalidVideo   = "event.invalid_video_url"
	matCodeInvalidPartner = "event.invalid_partner_url"
	matCodeInvalidSeller  = "event.invalid_seller_name"
	matCodeInvalidPoint   = "event.invalid_map_point"
	matCodeMapNotFound    = "event.map_point_not_found"

	// The tour's (migration 0253).
	matCodeSeriesGalleryFull  = "series.gallery_full"
	matCodeSeriesVideosFull   = "series.videos_full"
	matCodeSeriesInvalidMedia = "series.invalid_media"
	matCodeSeriesInvalidVideo = "series.invalid_video_url"
	matCodeSeriesNotFound     = "series.not_found"
	matCodeSeriesArchived     = "series.archived"
)

// MaterialItem is one entry of a materials list. Only the members a section
// has are filled: a photo has a media id and a caption, a video a link and a
// provider, a partner link a link and a seller.
type MaterialItem struct {
	ID         uuid.UUID `json:"id"`
	MediaID    string    `json:"media_id"`
	Caption    *string   `json:"caption"`
	URL        string    `json:"url"`
	SellerName string    `json:"seller_name"`
	Provider   string    `json:"provider"`
}

// MaterialList is the answer of a list route and of a reorder.
type MaterialList struct {
	Items    []MaterialItem `json:"items"`
	MaxItems int            `json:"max_items"`
}

// MapPoint is the event's one map point.
type MapPoint struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Label     *string `json:"label"`
}

// materialsBase is the route of a section; ownerID is the event's id, or the
// tour's for a tour section.
func materialsBase(orgID, ownerID uuid.UUID, sec materialSection) string {
	parent := "/events/"
	if sec.Tour {
		parent = "/series/"
	}
	return "/v1/organizations/" + orgID.String() + parent + ownerID.String() + "/" + sec.Path
}

// MaterialsList reads one section's list (ownerID: the event or the tour).
func (c *ArenaClient) MaterialsList(ctx context.Context, jwt string, orgID, ownerID uuid.UUID, sec materialSection) (MaterialList, error) {
	var out MaterialList
	err := c.do(ctx, http.MethodGet, materialsBase(orgID, ownerID, sec), jwt, nil, &out)
	return out, err
}

// MaterialsAdd appends one entry (POST). The body is the section's own.
func (c *ArenaClient) MaterialsAdd(ctx context.Context, jwt string, orgID, ownerID uuid.UUID, sec materialSection, body map[string]any) (MaterialItem, error) {
	var out MaterialItem
	err := c.do(ctx, http.MethodPost, materialsBase(orgID, ownerID, sec), jwt, body, &out)
	return out, err
}

// MaterialsPatch changes one entry (caption of a photo, seller of a link).
func (c *ArenaClient) MaterialsPatch(ctx context.Context, jwt string, orgID, ownerID uuid.UUID, sec materialSection, id uuid.UUID, body map[string]any) (MaterialItem, error) {
	var out MaterialItem
	err := c.do(ctx, http.MethodPatch, materialsBase(orgID, ownerID, sec)+"/"+id.String(), jwt, body, &out)
	return out, err
}

// MaterialsDelete removes one entry; the API closes the gap in the order.
func (c *ArenaClient) MaterialsDelete(ctx context.Context, jwt string, orgID, ownerID uuid.UUID, sec materialSection, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, materialsBase(orgID, ownerID, sec)+"/"+id.String(), jwt, nil, nil)
}

// MaterialsReorder sets the display order: every id of the section exactly
// once, in the new order.
func (c *ArenaClient) MaterialsReorder(ctx context.Context, jwt string, orgID, ownerID uuid.UUID, sec materialSection, ids []uuid.UUID) (MaterialList, error) {
	var out MaterialList
	list := make([]string, len(ids))
	for i, id := range ids {
		list[i] = id.String()
	}
	err := c.do(ctx, http.MethodPut, materialsBase(orgID, ownerID, sec)+"/order", jwt, map[string]any{sec.OrderKey: list}, &out)
	return out, err
}

// MapPointGet reads the event's map point; nil means the event has none (the
// API answers 404 event.map_point_not_found for that).
func (c *ArenaClient) MapPointGet(ctx context.Context, jwt string, orgID, eventID uuid.UUID) (*MapPoint, error) {
	var out MapPoint
	sec, _ := materialSectionByCode("m")
	if err := c.do(ctx, http.MethodGet, materialsBase(orgID, eventID, sec), jwt, nil, &out); err != nil {
		if APIErrorCode(err) == matCodeMapNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &out, nil
}

// MapPointWarning is one advisory remark of the map point check: the point
// looks far from the event's city or nearer to another one. It never blocks.
type MapPointWarning struct {
	Code             string   `json:"code"`
	City             string   `json:"city"`
	DistanceKm       float64  `json:"distance_km"`
	ThresholdKm      float64  `json:"threshold_km"`
	NearerCity       *string  `json:"nearer_city"`
	NearerDistanceKm *float64 `json:"nearer_distance_km"`
}

// MapPointCheck asks for the advisory verdict on a point (event.read). The
// caller treats any error as "no warning": the check is a helper.
func (c *ArenaClient) MapPointCheck(ctx context.Context, jwt string, orgID, eventID uuid.UUID, lat, lon float64) ([]MapPointWarning, error) {
	var out struct {
		Warnings []MapPointWarning `json:"warnings"`
	}
	sec, _ := materialSectionByCode("m")
	path := materialsBase(orgID, eventID, sec) + "/check?latitude=" + strconv.FormatFloat(lat, 'f', 6, 64) + "&longitude=" + strconv.FormatFloat(lon, 'f', 6, 64)
	if err := c.do(ctx, http.MethodGet, path, jwt, nil, &out); err != nil {
		return nil, err
	}
	return out.Warnings, nil
}

// MapPointSet creates the point or replaces it as a whole.
func (c *ArenaClient) MapPointSet(ctx context.Context, jwt string, orgID, eventID uuid.UUID, lat, lon float64) (MapPoint, error) {
	var out MapPoint
	sec, _ := materialSectionByCode("m")
	err := c.do(ctx, http.MethodPut, materialsBase(orgID, eventID, sec), jwt, map[string]any{"latitude": lat, "longitude": lon}, &out)
	return out, err
}

// MapPointDelete removes the point.
func (c *ArenaClient) MapPointDelete(ctx context.Context, jwt string, orgID, eventID uuid.UUID) error {
	sec, _ := materialSectionByCode("m")
	return c.do(ctx, http.MethodDelete, materialsBase(orgID, eventID, sec), jwt, nil, nil)
}
