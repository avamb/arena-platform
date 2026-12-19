// Hand-maintained typed query wrapper; follows sqlc output conventions.
// source: event_series_materials.sql
//
// Photos and video links of a tour (event_series, migration 0255), the model
// of the event gallery and videos (event_materials_gallery.sql.go). Both
// tables cap their rows by position (CHECK + UNIQUE (series_id, position)
// DEFERRABLE), which cannot be an ON CONFLICT arbiter: an insert picks the
// lowest free position itself and pgx.ErrNoRows means "full". Every write for
// one tour runs under LockSeriesMaterials.

package gen

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// EventSeriesPhotoRow is one event_series_photos row.
type EventSeriesPhotoRow struct {
	ID        uuid.UUID `json:"id"`
	OrgID     uuid.UUID `json:"org_id"`
	SeriesID  uuid.UUID `json:"series_id"`
	MediaID   uuid.UUID `json:"media_id"`
	Position  int16     `json:"position"`
	Caption   *string   `json:"caption"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const eventSeriesPhotoColumns = `id, org_id, series_id, media_id, position, caption, created_at, updated_at`

func scanEventSeriesPhotoRow(row interface{ Scan(dest ...any) error }) (EventSeriesPhotoRow, error) {
	var p EventSeriesPhotoRow
	err := row.Scan(&p.ID, &p.OrgID, &p.SeriesID, &p.MediaID, &p.Position, &p.Caption, &p.CreatedAt, &p.UpdatedAt)
	return p, err
}

// EventSeriesVideoRow is one event_series_videos row.
type EventSeriesVideoRow struct {
	ID        uuid.UUID `json:"id"`
	OrgID     uuid.UUID `json:"org_id"`
	SeriesID  uuid.UUID `json:"series_id"`
	Provider  string    `json:"provider"`
	VideoID   *string   `json:"video_id"`
	URL       string    `json:"url"`
	Position  int16     `json:"position"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const eventSeriesVideoColumns = `id, org_id, series_id, provider, video_id, url, position, created_at, updated_at`

func scanEventSeriesVideoRow(row interface{ Scan(dest ...any) error }) (EventSeriesVideoRow, error) {
	var v EventSeriesVideoRow
	err := row.Scan(&v.ID, &v.OrgID, &v.SeriesID, &v.Provider, &v.VideoID, &v.URL, &v.Position, &v.CreatedAt, &v.UpdatedAt)
	return v, err
}

// ─────────────────────────────────────────────────────────────────────────────
// LockSeriesMaterials
// ─────────────────────────────────────────────────────────────────────────────

const lockSeriesMaterials = `-- name: LockSeriesMaterials :exec
SELECT pg_advisory_xact_lock(hashtextextended('series:' || $1::text || ':' || $2::text, 0))`

// LockSeriesMaterials serializes the writers of one kind of material of one
// tour (kind is "photos" or "videos") until the transaction ends, so a
// free-position pick, a delete with its compaction and a reorder never
// interleave. It must be the first statement of such a transaction.
func (q *Queries) LockSeriesMaterials(ctx context.Context, seriesID uuid.UUID, kind string) error {
	_, err := q.db.Exec(ctx, lockSeriesMaterials, seriesID.String(), kind)
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// Photos
// ─────────────────────────────────────────────────────────────────────────────

const listEventSeriesPhotos = `-- name: ListEventSeriesPhotos :many
SELECT ` + eventSeriesPhotoColumns + `
FROM   event_series_photos
WHERE  series_id = $1
ORDER  BY position`

// ListEventSeriesPhotos returns the tour's photos in display order.
func (q *Queries) ListEventSeriesPhotos(ctx context.Context, seriesID uuid.UUID) ([]EventSeriesPhotoRow, error) {
	rows, err := q.db.Query(ctx, listEventSeriesPhotos, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventSeriesPhotoRow{}
	for rows.Next() {
		p, err := scanEventSeriesPhotoRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const insertEventSeriesPhoto = `-- name: InsertEventSeriesPhoto :one
INSERT INTO event_series_photos (org_id, series_id, media_id, position, caption)
SELECT $1::uuid, $2::uuid, $3::uuid, s.pos::smallint, $4::text
FROM   generate_series(0, $5::int) AS s(pos)
WHERE  NOT EXISTS (SELECT 1 FROM event_series_photos p WHERE p.series_id = $2::uuid AND p.position = s.pos)
ORDER  BY s.pos
LIMIT  1
RETURNING ` + eventSeriesPhotoColumns

// InsertEventSeriesPhoto adds a photo at the lowest free position
// 0..maxPosition. It returns pgx.ErrNoRows when every position is taken. A
// media id that is already a photo of the tour fails with 23505 on
// event_series_photos_media_uq.
func (q *Queries) InsertEventSeriesPhoto(ctx context.Context, orgID, seriesID, mediaID uuid.UUID, caption *string, maxPosition int32) (EventSeriesPhotoRow, error) {
	return scanEventSeriesPhotoRow(q.db.QueryRow(ctx, insertEventSeriesPhoto, orgID, seriesID, mediaID, caption, maxPosition))
}

const updateEventSeriesPhotoCaption = `-- name: UpdateEventSeriesPhotoCaption :one
UPDATE event_series_photos
SET    caption    = $3,
       updated_at = now()
WHERE  id = $1
  AND  series_id = $2
RETURNING ` + eventSeriesPhotoColumns

// UpdateEventSeriesPhotoCaption sets or clears (nil) a photo's caption.
func (q *Queries) UpdateEventSeriesPhotoCaption(ctx context.Context, id, seriesID uuid.UUID, caption *string) (EventSeriesPhotoRow, error) {
	return scanEventSeriesPhotoRow(q.db.QueryRow(ctx, updateEventSeriesPhotoCaption, id, seriesID, caption))
}

const deleteEventSeriesPhoto = `-- name: DeleteEventSeriesPhoto :one
DELETE FROM event_series_photos
WHERE  id = $1
  AND  series_id = $2
RETURNING ` + eventSeriesPhotoColumns

// DeleteEventSeriesPhoto removes a photo and returns the deleted row. The
// media object itself is left alone.
func (q *Queries) DeleteEventSeriesPhoto(ctx context.Context, id, seriesID uuid.UUID) (EventSeriesPhotoRow, error) {
	return scanEventSeriesPhotoRow(q.db.QueryRow(ctx, deleteEventSeriesPhoto, id, seriesID))
}

const compactEventSeriesPhotoPositions = `-- name: CompactEventSeriesPhotoPositions :exec
UPDATE event_series_photos p
SET    position = (r.rn - 1)::smallint
FROM  (SELECT id, row_number() OVER (ORDER BY position) AS rn
       FROM   event_series_photos
       WHERE  series_id = $1) r
WHERE  p.id = r.id
  AND  p.position <> (r.rn - 1)::smallint`

// CompactEventSeriesPhotoPositions closes the hole a delete left, in ONE
// statement, so the next insert appends at the end.
func (q *Queries) CompactEventSeriesPhotoPositions(ctx context.Context, seriesID uuid.UUID) error {
	_, err := q.db.Exec(ctx, compactEventSeriesPhotoPositions, seriesID)
	return err
}

const reorderEventSeriesPhotos = `-- name: ReorderEventSeriesPhotos :execrows
UPDATE event_series_photos p
SET    position   = (v.ord - 1)::smallint,
       updated_at = now()
FROM   unnest($2::uuid[]) WITH ORDINALITY AS v(id, ord)
WHERE  p.id = v.id
  AND  p.series_id = $1`

// ReorderEventSeriesPhotos gives the photos the positions of their place in
// ids, in ONE statement, and returns how many rows were updated.
func (q *Queries) ReorderEventSeriesPhotos(ctx context.Context, seriesID uuid.UUID, ids []uuid.UUID) (int64, error) {
	tag, err := q.db.Exec(ctx, reorderEventSeriesPhotos, seriesID, ids)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Videos
// ─────────────────────────────────────────────────────────────────────────────

const listEventSeriesVideos = `-- name: ListEventSeriesVideos :many
SELECT ` + eventSeriesVideoColumns + `
FROM   event_series_videos
WHERE  series_id = $1
ORDER  BY position`

// ListEventSeriesVideos returns the tour's video links in display order.
func (q *Queries) ListEventSeriesVideos(ctx context.Context, seriesID uuid.UUID) ([]EventSeriesVideoRow, error) {
	rows, err := q.db.Query(ctx, listEventSeriesVideos, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventSeriesVideoRow{}
	for rows.Next() {
		v, err := scanEventSeriesVideoRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

const insertEventSeriesVideo = `-- name: InsertEventSeriesVideo :one
INSERT INTO event_series_videos (org_id, series_id, provider, video_id, url, position)
SELECT $1::uuid, $2::uuid, $3::text, $4::text, $5::text, s.pos::smallint
FROM   generate_series(0, $6::int) AS s(pos)
WHERE  NOT EXISTS (SELECT 1 FROM event_series_videos v WHERE v.series_id = $2::uuid AND v.position = s.pos)
ORDER  BY s.pos
LIMIT  1
RETURNING ` + eventSeriesVideoColumns

// InsertEventSeriesVideo adds a video link at the lowest free position
// 0..maxPosition. It returns pgx.ErrNoRows when every position is taken.
func (q *Queries) InsertEventSeriesVideo(ctx context.Context, orgID, seriesID uuid.UUID, provider string, videoID *string, url string, maxPosition int32) (EventSeriesVideoRow, error) {
	return scanEventSeriesVideoRow(q.db.QueryRow(ctx, insertEventSeriesVideo, orgID, seriesID, provider, videoID, url, maxPosition))
}

const deleteEventSeriesVideo = `-- name: DeleteEventSeriesVideo :one
DELETE FROM event_series_videos
WHERE  id = $1
  AND  series_id = $2
RETURNING ` + eventSeriesVideoColumns

// DeleteEventSeriesVideo removes a video link and returns the deleted row.
func (q *Queries) DeleteEventSeriesVideo(ctx context.Context, id, seriesID uuid.UUID) (EventSeriesVideoRow, error) {
	return scanEventSeriesVideoRow(q.db.QueryRow(ctx, deleteEventSeriesVideo, id, seriesID))
}

const compactEventSeriesVideoPositions = `-- name: CompactEventSeriesVideoPositions :exec
UPDATE event_series_videos v
SET    position = (r.rn - 1)::smallint
FROM  (SELECT id, row_number() OVER (ORDER BY position) AS rn
       FROM   event_series_videos
       WHERE  series_id = $1) r
WHERE  v.id = r.id
  AND  v.position <> (r.rn - 1)::smallint`

// CompactEventSeriesVideoPositions closes the hole a delete left, in ONE
// statement.
func (q *Queries) CompactEventSeriesVideoPositions(ctx context.Context, seriesID uuid.UUID) error {
	_, err := q.db.Exec(ctx, compactEventSeriesVideoPositions, seriesID)
	return err
}

const reorderEventSeriesVideos = `-- name: ReorderEventSeriesVideos :execrows
UPDATE event_series_videos g
SET    position   = (v.ord - 1)::smallint,
       updated_at = now()
FROM   unnest($2::uuid[]) WITH ORDINALITY AS v(id, ord)
WHERE  g.id = v.id
  AND  g.series_id = $1`

// ReorderEventSeriesVideos gives the videos the positions of their place in
// ids, in ONE statement, and returns how many rows were updated.
func (q *Queries) ReorderEventSeriesVideos(ctx context.Context, seriesID uuid.UUID, ids []uuid.UUID) (int64, error) {
	tag, err := q.db.Exec(ctx, reorderEventSeriesVideos, seriesID, ids)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Public reads (the tour feed and the hosted tour page)
// ─────────────────────────────────────────────────────────────────────────────

const listPublicSeriesPhotoMedia = `-- name: ListPublicSeriesPhotoMedia :many
SELECT p.series_id, p.media_id
FROM   event_series_photos p
JOIN   media_objects m ON m.id = p.media_id AND m.deleted_at IS NULL
WHERE  p.series_id = ANY($1::uuid[])
ORDER  BY p.series_id, p.position`

// ListPublicSeriesPhotoMedia returns, per tour, the media ids of its photos
// in display order, for every given tour in ONE read. A photo whose media
// object is deleted is skipped.
func (q *Queries) ListPublicSeriesPhotoMedia(ctx context.Context, seriesIDs []uuid.UUID) (map[uuid.UUID][]uuid.UUID, error) {
	out := map[uuid.UUID][]uuid.UUID{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	rows, err := q.db.Query(ctx, listPublicSeriesPhotoMedia, seriesIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, mid uuid.UUID
		if err := rows.Scan(&sid, &mid); err != nil {
			return nil, err
		}
		out[sid] = append(out[sid], mid)
	}
	return out, rows.Err()
}

const listPublicSeriesVideos = `-- name: ListPublicSeriesVideos :many
SELECT ` + eventSeriesVideoColumns + `
FROM   event_series_videos
WHERE  series_id = ANY($1::uuid[])
ORDER  BY series_id, position`

// ListPublicSeriesVideos returns, per tour, its video links in display order,
// for every given tour in ONE read.
func (q *Queries) ListPublicSeriesVideos(ctx context.Context, seriesIDs []uuid.UUID) (map[uuid.UUID][]EventSeriesVideoRow, error) {
	out := map[uuid.UUID][]EventSeriesVideoRow{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	rows, err := q.db.Query(ctx, listPublicSeriesVideos, seriesIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanEventSeriesVideoRow(rows)
		if err != nil {
			return nil, err
		}
		out[v.SeriesID] = append(out[v.SeriesID], v)
	}
	return out, rows.Err()
}

const listFeedMediaSeriesIDs = `-- name: ListFeedMediaSeriesIDs :many
SELECT es.id
FROM   agent_feed_tokens ft
JOIN   sales_channels sc ON sc.id = ft.sales_channel_id
JOIN   event_series es ON es.org_id = sc.org_id
WHERE  ft.token = $1
  AND  ft.is_active = true
  AND  es.archived_at IS NULL
  AND  ($2::uuid IS NULL OR es.id = $2::uuid)
  AND  (EXISTS (SELECT 1 FROM event_series_photos p
                JOIN media_objects m ON m.id = p.media_id AND m.deleted_at IS NULL
                WHERE p.series_id = es.id)
        OR EXISTS (SELECT 1 FROM event_series_videos v WHERE v.series_id = es.id))
ORDER  BY es.id`

// ListFeedMediaSeriesIDs returns the ids of the non-archived tours of the
// organization that owns the feed token which have at least one photo or one
// video, optionally one tour only. The caller drops the tours that already
// appear through their events.
func (q *Queries) ListFeedMediaSeriesIDs(ctx context.Context, token string, seriesID *uuid.UUID) ([]uuid.UUID, error) {
	rows, err := q.db.Query(ctx, listFeedMediaSeriesIDs, token, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
