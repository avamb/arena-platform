// series_materials.go implements the photos and video links of a tour
// (event_series, migration 0255), the model of an event's gallery and videos
// (event_materials.go, task 1-2a).
//
// Endpoints (the tour must belong to the path organization, else 404
// series.not_found; reads need event.read, writes event.update; a write to an
// archived tour is 409 series.archived):
//
//	GET    /v1/organizations/{org_id}/series/{series_id}/photos             — list photos
//	POST   /v1/organizations/{org_id}/series/{series_id}/photos             — add a photo (media_id of this organization, owner type event_series)
//	PUT    /v1/organizations/{org_id}/series/{series_id}/photos/order       — reorder
//	PATCH  /v1/organizations/{org_id}/series/{series_id}/photos/{item_id}   — set or clear the caption
//	DELETE /v1/organizations/{org_id}/series/{series_id}/photos/{item_id}   — remove
//	GET    /v1/organizations/{org_id}/series/{series_id}/videos             — list links
//	POST   /v1/organizations/{org_id}/series/{series_id}/videos             — add a link (parsed, never fetched)
//	PUT    /v1/organizations/{org_id}/series/{series_id}/videos/order       — reorder
//	DELETE /v1/organizations/{org_id}/series/{series_id}/videos/{video_id}  — remove
//
// Limits (30 photos, 10 videos) are enforced by the schema (position CHECK
// plus UNIQUE (series_id, position)); a write picks the lowest free position
// itself and answers 409 when none is left. Every write runs under one
// advisory lock per tour and kind. A reorder is ONE UPDATE statement.
package hcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/eventmaterials"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
)

const (
	seriesPhotosLockKind = "photos"
	seriesVideosLockKind = "videos"

	// seriesPhotoMediaConstraint is the 23505 constraint of a repeated photo.
	seriesPhotoMediaConstraint = "event_series_photos_media_uq"
)

// SeriesPhotoResponse is the JSON shape of one tour photo.
type SeriesPhotoResponse struct {
	ID        string  `json:"id"`
	SeriesID  string  `json:"series_id"`
	MediaID   string  `json:"media_id"`
	URL       string  `json:"url"`
	Position  int     `json:"position"`
	Caption   *string `json:"caption"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// seriesPhotoFromRow renders an event_series_photos row; url is the served
// media file address (signed when a signer is wired), like the tour poster.
func (h *Handler) seriesPhotoFromRow(ctx context.Context, p gen.EventSeriesPhotoRow) SeriesPhotoResponse {
	return SeriesPhotoResponse{
		ID:        p.ID.String(),
		SeriesID:  p.SeriesID.String(),
		MediaID:   p.MediaID.String(),
		URL:       h.mediaFileURL(ctx, p.MediaID),
		Position:  int(p.Position),
		Caption:   p.Caption,
		CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: p.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (h *Handler) seriesPhotoList(ctx context.Context, rows []gen.EventSeriesPhotoRow) map[string]any {
	items := make([]SeriesPhotoResponse, 0, len(rows))
	for _, p := range rows {
		items = append(items, h.seriesPhotoFromRow(ctx, p))
	}
	return map[string]any{"items": items, "max_items": eventmaterials.MaxSeriesPhotos}
}

// SeriesVideoResponse is the JSON shape of one tour video link.
type SeriesVideoResponse struct {
	ID        string  `json:"id"`
	SeriesID  string  `json:"series_id"`
	Provider  string  `json:"provider"`
	VideoID   *string `json:"video_id"`
	URL       string  `json:"url"`
	Position  int     `json:"position"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// SeriesVideoFromRow renders an event_series_videos row.
func SeriesVideoFromRow(v gen.EventSeriesVideoRow) SeriesVideoResponse {
	return SeriesVideoResponse{
		ID:        v.ID.String(),
		SeriesID:  v.SeriesID.String(),
		Provider:  v.Provider,
		VideoID:   v.VideoID,
		URL:       v.URL,
		Position:  int(v.Position),
		CreatedAt: v.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: v.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func seriesVideoList(rows []gen.EventSeriesVideoRow) map[string]any {
	items := make([]SeriesVideoResponse, 0, len(rows))
	for _, v := range rows {
		items = append(items, SeriesVideoFromRow(v))
	}
	return map[string]any{"items": items, "max_items": eventmaterials.MaxSeriesVideos}
}

// seriesMaterialsPrep runs the checks every tour materials route shares:
// dependencies, path ids, membership of the path organization and the tour's
// ownership (GetEventSeries is keyed by tour AND organization, so a foreign
// tour reads as unknown). A write to an archived tour is 409 series.archived.
func (h *Handler) seriesMaterialsPrep(w http.ResponseWriter, r *http.Request, write bool) (orgID, seriesID uuid.UUID, ok bool) {
	if !h.promoterDepsReady(w, r, write) {
		return uuid.Nil, uuid.Nil, false
	}
	orgID, ok = httputil.UUIDPathParam(w, r, "org_id")
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	seriesID, ok = httputil.UUIDPathParam(w, r, "series_id")
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	if !h.requireOrgMembership(w, r, h.eventQueries, orgID) {
		return uuid.Nil, uuid.Nil, false
	}
	s, err := h.eventQueries.GetEventSeries(r.Context(), seriesID, orgID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeSeriesNotFound(w, r)
			return uuid.Nil, uuid.Nil, false
		}
		h.logger.Error("series materials: tour lookup failed", slog.String("error", err.Error()))
		httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope("series.get_failed", "failed to read tour", r))
		return uuid.Nil, uuid.Nil, false
	}
	if write && s.ArchivedAt != nil {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"series.archived", "the tour is archived, its photos and videos cannot be changed", r))
		return uuid.Nil, uuid.Nil, false
	}
	return orgID, seriesID, true
}

// seriesMaterialsTx runs fn in a transaction whose first statement is the
// tour's materials lock. A nil error commits.
func (h *Handler) seriesMaterialsTx(ctx context.Context, seriesID uuid.UUID, kind string, fn func(q *gen.Queries, tx pgx.Tx) error) error {
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return errMaterialsBegin
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := h.eventQueries.WithTx(tx)
	if err := q.LockSeriesMaterials(ctx, seriesID, kind); err != nil {
		return err
	}
	if err := fn(q, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (h *Handler) writeSeriesMaterialsFailure(w http.ResponseWriter, r *http.Request, code, msg string, err error) {
	if errors.Is(err, errMaterialsBegin) {
		httputil.WriteJSON(w, http.StatusServiceUnavailable, httputil.ErrorEnvelope("dependency.database_unavailable", "failed to begin transaction", r))
		return
	}
	h.logger.Error("series materials: "+code, slog.String("error", err.Error()))
	httputil.WriteJSON(w, http.StatusInternalServerError, httputil.ErrorEnvelope(code, msg, r))
}

func writeSeriesInvalidCaption(w http.ResponseWriter, r *http.Request) {
	httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
		"series.invalid_caption", "caption is too long", r,
		map[string]any{"field": "caption", "max_length": eventmaterials.MaxCaptionRunes}))
}

// ─────────────────────────────────────────────────────────────────────────────
// Photos
// ─────────────────────────────────────────────────────────────────────────────

// HandleListSeriesPhotos serves GET .../series/{series_id}/photos.
func (h *Handler) HandleListSeriesPhotos(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, false)
	if !ok {
		return
	}
	rows, err := h.eventQueries.ListEventSeriesPhotos(r.Context(), seriesID)
	if err != nil {
		h.writeSeriesMaterialsFailure(w, r, "series.photos_list_failed", "failed to list the photos", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, h.seriesPhotoList(r.Context(), rows))
}

// HandleAddSeriesPhoto serves POST .../series/{series_id}/photos.
func (h *Handler) HandleAddSeriesPhoto(w http.ResponseWriter, r *http.Request) {
	orgID, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	var req addGalleryItemRequest
	if !readJSONBody(w, r, "series", &req) {
		return
	}
	mediaID, err := uuid.Parse(strings.TrimSpace(req.MediaID))
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"series.invalid_media_id", "media_id must be a UUID", r, map[string]any{"field": "media_id"}))
		return
	}
	var caption *string
	if req.Caption != nil {
		c, ok := NormalizeGalleryCaption(*req.Caption)
		if !ok {
			writeSeriesInvalidCaption(w, r)
			return
		}
		caption = c
	}
	// The foreign key proves only that the media object exists: check that it
	// is this organization's live tour picture before anything is written.
	if !h.requireSeriesPhotoMedia(w, r, orgID, mediaID) {
		return
	}

	var item gen.EventSeriesPhotoRow
	err = h.seriesMaterialsTx(r.Context(), seriesID, seriesPhotosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		row, err := q.InsertEventSeriesPhoto(r.Context(), orgID, seriesID, mediaID, caption, int32(eventmaterials.MaxSeriesPhotos-1))
		if err != nil {
			return err
		}
		item = row
		return h.promoterAudit(r.Context(), tx, r, "v1.series_photo.add", "event_series_photo", row.ID.String(), map[string]any{
			"series_id": seriesID.String(), "media_id": mediaID.String(), "position": int(row.Position),
		})
	})
	switch {
	case err == nil:
		httputil.WriteJSON(w, http.StatusCreated, h.seriesPhotoFromRow(r.Context(), item))
	case errors.Is(err, pgx.ErrNoRows):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"series.gallery_full", "the tour already holds the maximum number of photos", r,
			map[string]any{"max_items": eventmaterials.MaxSeriesPhotos}))
	case isUniqueViolation(err, seriesPhotoMediaConstraint):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"series.gallery_duplicate", "this photo is already a photo of the tour", r))
	case isUniqueViolation(err, ""):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"series.gallery_full", "the photos changed, reload them and try again", r))
	case isForeignKeyViolation(err):
		writeSeriesNotFound(w, r)
	default:
		h.writeSeriesMaterialsFailure(w, r, "series.photo_add_failed", "failed to add the photo", err)
	}
}

// requireSeriesPhotoMedia answers 422 series.invalid_media unless mediaID is a
// live media object of orgID uploaded for a tour (owner type event_series).
// An unknown id, another organization's, a deleted one and one of another
// owner type all read the same, so a foreign id is not confirmed to exist.
func (h *Handler) requireSeriesPhotoMedia(w http.ResponseWriter, r *http.Request, orgID, mediaID uuid.UUID) bool {
	m, err := h.eventQueries.GetMediaObjectOwnership(r.Context(), mediaID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.writeSeriesMaterialsFailure(w, r, "series.media_lookup_failed", "failed to look up the photo", err)
		return false
	}
	if err != nil || m.DeletedAt != nil || m.OrgID == nil || *m.OrgID != orgID || m.OwnerType != eventmaterials.OwnerTypeSeries {
		httputil.WriteJSON(w, http.StatusUnprocessableEntity, httputil.ErrorEnvelopeWithDetails(
			"series.invalid_media", "media_id is not a tour picture of this organization", r,
			map[string]any{"field": "media_id"}))
		return false
	}
	return true
}

// HandleUpdateSeriesPhoto serves PATCH .../photos/{item_id}: only the caption
// changes. The body must carry "caption": a string sets it, null or a blank
// string clears it.
func (h *Handler) HandleUpdateSeriesPhoto(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	itemID, ok := httputil.UUIDPathParam(w, r, "item_id")
	if !ok {
		return
	}
	var req struct {
		Caption json.RawMessage `json:"caption"`
	}
	if !readJSONBody(w, r, "series", &req) {
		return
	}
	if req.Caption == nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"series.invalid_caption", "caption is required (null clears it)", r, map[string]any{"field": "caption"}))
		return
	}
	var caption *string
	if string(req.Caption) != "null" {
		var s string
		if err := json.Unmarshal(req.Caption, &s); err != nil {
			httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
				"series.invalid_caption", "caption must be a string or null", r, map[string]any{"field": "caption"}))
			return
		}
		c, ok := NormalizeGalleryCaption(s)
		if !ok {
			writeSeriesInvalidCaption(w, r)
			return
		}
		caption = c
	}

	var item gen.EventSeriesPhotoRow
	err := h.seriesMaterialsTx(r.Context(), seriesID, seriesPhotosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		row, err := q.UpdateEventSeriesPhotoCaption(r.Context(), itemID, seriesID, caption)
		if err != nil {
			return err
		}
		item = row
		return h.promoterAudit(r.Context(), tx, r, "v1.series_photo.update", "event_series_photo", row.ID.String(), map[string]any{
			"series_id": seriesID.String(), "caption_set": caption != nil,
		})
	})
	switch {
	case err == nil:
		httputil.WriteJSON(w, http.StatusOK, h.seriesPhotoFromRow(r.Context(), item))
	case errors.Is(err, pgx.ErrNoRows):
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("series.photo_not_found", "tour photo not found", r))
	default:
		h.writeSeriesMaterialsFailure(w, r, "series.photo_update_failed", "failed to update the photo", err)
	}
}

// HandleDeleteSeriesPhoto serves DELETE .../photos/{item_id}. The remaining
// photos keep their order and close the gap.
func (h *Handler) HandleDeleteSeriesPhoto(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	itemID, ok := httputil.UUIDPathParam(w, r, "item_id")
	if !ok {
		return
	}
	err := h.seriesMaterialsTx(r.Context(), seriesID, seriesPhotosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		row, err := q.DeleteEventSeriesPhoto(r.Context(), itemID, seriesID)
		if err != nil {
			return err
		}
		if err := q.CompactEventSeriesPhotoPositions(r.Context(), seriesID); err != nil {
			return err
		}
		return h.promoterAudit(r.Context(), tx, r, "v1.series_photo.remove", "event_series_photo", row.ID.String(), map[string]any{
			"series_id": seriesID.String(), "media_id": row.MediaID.String(),
		})
	})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, pgx.ErrNoRows):
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("series.photo_not_found", "tour photo not found", r))
	default:
		h.writeSeriesMaterialsFailure(w, r, "series.photo_delete_failed", "failed to remove the photo", err)
	}
}

// HandleReorderSeriesPhotos serves PUT .../photos/order. item_ids must name
// every photo of the tour exactly once; the list is the new order.
func (h *Handler) HandleReorderSeriesPhotos(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	var req reorderGalleryRequest
	if !readJSONBody(w, r, "series", &req) {
		return
	}
	ids, ok := parseOrderIDs(req.ItemIDs)
	if !ok {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"series.invalid_order", "item_ids must be a list of distinct UUIDs", r, map[string]any{"field": "item_ids"}))
		return
	}
	var items []gen.EventSeriesPhotoRow
	mismatch := false
	err := h.seriesMaterialsTx(r.Context(), seriesID, seriesPhotosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		current, err := q.ListEventSeriesPhotos(r.Context(), seriesID)
		if err != nil {
			return err
		}
		have := make([]uuid.UUID, 0, len(current))
		for _, c := range current {
			have = append(have, c.ID)
		}
		if !sameIDSet(ids, have) {
			mismatch = true
			return errReorderMismatch
		}
		n, err := q.ReorderEventSeriesPhotos(r.Context(), seriesID, ids)
		if err != nil {
			return err
		}
		if n != int64(len(ids)) {
			mismatch = true
			return errReorderMismatch
		}
		if items, err = q.ListEventSeriesPhotos(r.Context(), seriesID); err != nil {
			return err
		}
		return h.promoterAudit(r.Context(), tx, r, "v1.series_photo.reorder", "event_series", seriesID.String(), map[string]any{
			"series_id": seriesID.String(), "count": len(ids),
		})
	})
	if mismatch {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"series.photos_order_mismatch", "item_ids must list every photo of the tour once, reload the photos and try again", r))
		return
	}
	if err != nil {
		h.writeSeriesMaterialsFailure(w, r, "series.photos_reorder_failed", "failed to reorder the photos", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, h.seriesPhotoList(r.Context(), items))
}

// ─────────────────────────────────────────────────────────────────────────────
// Videos
// ─────────────────────────────────────────────────────────────────────────────

// HandleListSeriesVideos serves GET .../series/{series_id}/videos.
func (h *Handler) HandleListSeriesVideos(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, false)
	if !ok {
		return
	}
	rows, err := h.eventQueries.ListEventSeriesVideos(r.Context(), seriesID)
	if err != nil {
		h.writeSeriesMaterialsFailure(w, r, "series.videos_list_failed", "failed to list the videos", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, seriesVideoList(rows))
}

// HandleAddSeriesVideo serves POST .../series/{series_id}/videos. Only the
// link and the id parsed out of it are stored; the link is never fetched.
func (h *Handler) HandleAddSeriesVideo(w http.ResponseWriter, r *http.Request) {
	orgID, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	var req addVideoRequest
	if !readJSONBody(w, r, "series", &req) {
		return
	}
	ref, err := eventmaterials.ParseVideoURL(req.URL)
	if err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"series.invalid_video_url", "url must be an https link without blanks, up to 500 characters", r,
			map[string]any{"field": "url", "max_length": eventmaterials.MaxURLLength}))
		return
	}
	var videoID *string
	if ref.VideoID != "" {
		v := ref.VideoID
		videoID = &v
	}

	var video gen.EventSeriesVideoRow
	err = h.seriesMaterialsTx(r.Context(), seriesID, seriesVideosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		row, err := q.InsertEventSeriesVideo(r.Context(), orgID, seriesID, ref.Provider, videoID, ref.URL, int32(eventmaterials.MaxSeriesVideos-1))
		if err != nil {
			return err
		}
		video = row
		return h.promoterAudit(r.Context(), tx, r, "v1.series_video.add", "event_series_video", row.ID.String(), map[string]any{
			"series_id": seriesID.String(), "provider": row.Provider, "position": int(row.Position),
		})
	})
	switch {
	case err == nil:
		httputil.WriteJSON(w, http.StatusCreated, SeriesVideoFromRow(video))
	case errors.Is(err, pgx.ErrNoRows):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelopeWithDetails(
			"series.videos_full", "the tour already holds the maximum number of videos", r,
			map[string]any{"max_items": eventmaterials.MaxSeriesVideos}))
	case isUniqueViolation(err, ""):
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"series.videos_full", "the videos changed, reload them and try again", r))
	case isForeignKeyViolation(err):
		writeSeriesNotFound(w, r)
	default:
		h.writeSeriesMaterialsFailure(w, r, "series.video_add_failed", "failed to add the video", err)
	}
}

// HandleDeleteSeriesVideo serves DELETE .../series/{series_id}/videos/{video_id}.
func (h *Handler) HandleDeleteSeriesVideo(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	videoID, ok := httputil.UUIDPathParam(w, r, "video_id")
	if !ok {
		return
	}
	err := h.seriesMaterialsTx(r.Context(), seriesID, seriesVideosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		row, err := q.DeleteEventSeriesVideo(r.Context(), videoID, seriesID)
		if err != nil {
			return err
		}
		if err := q.CompactEventSeriesVideoPositions(r.Context(), seriesID); err != nil {
			return err
		}
		return h.promoterAudit(r.Context(), tx, r, "v1.series_video.remove", "event_series_video", row.ID.String(), map[string]any{
			"series_id": seriesID.String(), "provider": row.Provider,
		})
	})
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, pgx.ErrNoRows):
		httputil.WriteJSON(w, http.StatusNotFound, httputil.ErrorEnvelope("series.video_not_found", "video not found", r))
	default:
		h.writeSeriesMaterialsFailure(w, r, "series.video_delete_failed", "failed to remove the video", err)
	}
}

// HandleReorderSeriesVideos serves PUT .../videos/order. video_ids must name
// every video of the tour exactly once; the list is the new order.
func (h *Handler) HandleReorderSeriesVideos(w http.ResponseWriter, r *http.Request) {
	_, seriesID, ok := h.seriesMaterialsPrep(w, r, true)
	if !ok {
		return
	}
	var req reorderVideosRequest
	if !readJSONBody(w, r, "series", &req) {
		return
	}
	ids, ok := parseOrderIDs(req.VideoIDs)
	if !ok {
		httputil.WriteJSON(w, http.StatusBadRequest, httputil.ErrorEnvelopeWithDetails(
			"series.invalid_order", "video_ids must be a list of distinct UUIDs", r, map[string]any{"field": "video_ids"}))
		return
	}
	var videos []gen.EventSeriesVideoRow
	mismatch := false
	err := h.seriesMaterialsTx(r.Context(), seriesID, seriesVideosLockKind, func(q *gen.Queries, tx pgx.Tx) error {
		current, err := q.ListEventSeriesVideos(r.Context(), seriesID)
		if err != nil {
			return err
		}
		have := make([]uuid.UUID, 0, len(current))
		for _, c := range current {
			have = append(have, c.ID)
		}
		if !sameIDSet(ids, have) {
			mismatch = true
			return errReorderMismatch
		}
		n, err := q.ReorderEventSeriesVideos(r.Context(), seriesID, ids)
		if err != nil {
			return err
		}
		if n != int64(len(ids)) {
			mismatch = true
			return errReorderMismatch
		}
		if videos, err = q.ListEventSeriesVideos(r.Context(), seriesID); err != nil {
			return err
		}
		return h.promoterAudit(r.Context(), tx, r, "v1.series_video.reorder", "event_series", seriesID.String(), map[string]any{
			"series_id": seriesID.String(), "count": len(ids),
		})
	})
	if mismatch {
		httputil.WriteJSON(w, http.StatusConflict, httputil.ErrorEnvelope(
			"series.videos_order_mismatch", "video_ids must list every video of the tour once, reload the videos and try again", r))
		return
	}
	if err != nil {
		h.writeSeriesMaterialsFailure(w, r, "series.videos_reorder_failed", "failed to reorder the videos", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, seriesVideoList(videos))
}
