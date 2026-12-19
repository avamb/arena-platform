-- event_series_materials.sql — photos and video links of a tour (migration 0255).
-- Wrappers are hand-maintained in gen/event_series_materials.sql.go.
--
-- Both tables cap their rows with position CHECK + UNIQUE (series_id, position)
-- DEFERRABLE, which cannot be an ON CONFLICT arbiter: an insert picks the
-- lowest free position itself and an empty result means "full". A handler runs
-- every write for one tour under LockSeriesMaterials so that choice cannot
-- race. A reorder is ONE statement.

-- name: LockSeriesMaterials :exec
SELECT pg_advisory_xact_lock(hashtextextended('series:' || $1::text || ':' || $2::text, 0));

-- name: ListEventSeriesPhotos :many
SELECT id, org_id, series_id, media_id, position, caption, created_at, updated_at
FROM   event_series_photos
WHERE  series_id = $1
ORDER  BY position;

-- name: InsertEventSeriesPhoto :one
-- $5 is the highest allowed position (eventmaterials.MaxSeriesPhotos - 1).
INSERT INTO event_series_photos (org_id, series_id, media_id, position, caption)
SELECT $1::uuid, $2::uuid, $3::uuid, s.pos::smallint, $4::text
FROM   generate_series(0, $5::int) AS s(pos)
WHERE  NOT EXISTS (SELECT 1 FROM event_series_photos p WHERE p.series_id = $2::uuid AND p.position = s.pos)
ORDER  BY s.pos
LIMIT  1
RETURNING id, org_id, series_id, media_id, position, caption, created_at, updated_at;

-- name: UpdateEventSeriesPhotoCaption :one
UPDATE event_series_photos
SET    caption    = $3,
       updated_at = now()
WHERE  id = $1
  AND  series_id = $2
RETURNING id, org_id, series_id, media_id, position, caption, created_at, updated_at;

-- name: DeleteEventSeriesPhoto :one
DELETE FROM event_series_photos
WHERE  id = $1
  AND  series_id = $2
RETURNING id, org_id, series_id, media_id, position, caption, created_at, updated_at;

-- name: CompactEventSeriesPhotoPositions :exec
UPDATE event_series_photos p
SET    position = (r.rn - 1)::smallint
FROM  (SELECT id, row_number() OVER (ORDER BY position) AS rn
       FROM   event_series_photos
       WHERE  series_id = $1) r
WHERE  p.id = r.id
  AND  p.position <> (r.rn - 1)::smallint;

-- name: ReorderEventSeriesPhotos :execrows
UPDATE event_series_photos p
SET    position   = (v.ord - 1)::smallint,
       updated_at = now()
FROM   unnest($2::uuid[]) WITH ORDINALITY AS v(id, ord)
WHERE  p.id = v.id
  AND  p.series_id = $1;

-- name: ListEventSeriesVideos :many
SELECT id, org_id, series_id, provider, video_id, url, position, created_at, updated_at
FROM   event_series_videos
WHERE  series_id = $1
ORDER  BY position;

-- name: InsertEventSeriesVideo :one
-- $6 is the highest allowed position (eventmaterials.MaxSeriesVideos - 1).
INSERT INTO event_series_videos (org_id, series_id, provider, video_id, url, position)
SELECT $1::uuid, $2::uuid, $3::text, $4::text, $5::text, s.pos::smallint
FROM   generate_series(0, $6::int) AS s(pos)
WHERE  NOT EXISTS (SELECT 1 FROM event_series_videos v WHERE v.series_id = $2::uuid AND v.position = s.pos)
ORDER  BY s.pos
LIMIT  1
RETURNING id, org_id, series_id, provider, video_id, url, position, created_at, updated_at;

-- name: DeleteEventSeriesVideo :one
DELETE FROM event_series_videos
WHERE  id = $1
  AND  series_id = $2
RETURNING id, org_id, series_id, provider, video_id, url, position, created_at, updated_at;

-- name: CompactEventSeriesVideoPositions :exec
UPDATE event_series_videos v
SET    position = (r.rn - 1)::smallint
FROM  (SELECT id, row_number() OVER (ORDER BY position) AS rn
       FROM   event_series_videos
       WHERE  series_id = $1) r
WHERE  v.id = r.id
  AND  v.position <> (r.rn - 1)::smallint;

-- name: ReorderEventSeriesVideos :execrows
UPDATE event_series_videos g
SET    position   = (v.ord - 1)::smallint,
       updated_at = now()
FROM   unnest($2::uuid[]) WITH ORDINALITY AS v(id, ord)
WHERE  g.id = v.id
  AND  g.series_id = $1;

-- name: ListPublicSeriesPhotoMedia :many
-- Every given tour in one read; a photo whose media object is deleted is skipped.
SELECT p.series_id, p.media_id
FROM   event_series_photos p
JOIN   media_objects m ON m.id = p.media_id AND m.deleted_at IS NULL
WHERE  p.series_id = ANY($1::uuid[])
ORDER  BY p.series_id, p.position;

-- name: ListPublicSeriesVideos :many
SELECT id, org_id, series_id, provider, video_id, url, position, created_at, updated_at
FROM   event_series_videos
WHERE  series_id = ANY($1::uuid[])
ORDER  BY series_id, position;

-- name: ListFeedMediaSeriesIDs :many
-- Non-archived tours of the organization of the feed token that have at least
-- one photo (media not deleted) or one video, optionally one tour only.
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
ORDER  BY es.id;
