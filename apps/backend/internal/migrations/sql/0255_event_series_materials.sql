-- 0255_event_series_materials.sql — photos and video links of a tour
-- (event_series, migration 0222), the same model as the gallery and the
-- videos of an event (migration 0153, task 1-2a):
--
--   event_series_photos    up to 30 photos per tour        (position 0..29)
--   event_series_videos    up to 10 video links per tour   (position 0..9)
--
-- Limits live in the schema twice on purpose: `position` is a smallint
-- CHECKed to 0..N-1 and (series_id, position) is UNIQUE, so no tour can hold
-- more than N rows even when two requests race (a count-then-insert in a
-- handler cannot guarantee that). The Go side names the same numbers in
-- internal/platform/eventmaterials, and a test there reads this file, so
-- raising a limit means one migration plus one constant, never one alone.
-- Because (series_id, position) is the identity of a row, a handler that
-- reorders items must do it in ONE statement (the unique constraints are
-- DEFERRABLE INITIALLY IMMEDIATE). Such a constraint cannot be used as an
-- ON CONFLICT target.
--
-- Photos are media_objects rows (media_id) of the owner type 'event_series'
-- that migration 0222 already allows, so the media CHECK does not change.
-- Every table carries org_id and a composite foreign key
-- (series_id, org_id) -> event_series(id, org_id), so a row can only name a
-- tour of its own organization and disappears with a deleted tour.
--
-- No permission is seeded: tour materials are edited under the existing
-- event.update, so the superadmin parity guard has nothing to check.

-- +goose Up
-- The foreign keys below touch media_objects and event_series: fail fast
-- rather than queue behind a long transaction during a deploy.
SET LOCAL lock_timeout = '5s';

CREATE TABLE event_series_photos (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    org_id     uuid        NOT NULL,
    series_id  uuid        NOT NULL,
    media_id   uuid        NOT NULL REFERENCES media_objects(id),
    position   smallint    NOT NULL,
    caption    text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT event_series_photos_series_fk FOREIGN KEY (series_id, org_id)
        REFERENCES event_series (id, org_id) ON DELETE CASCADE,
    CONSTRAINT event_series_photos_position_check CHECK (position BETWEEN 0 AND 29),
    CONSTRAINT event_series_photos_caption_check
        CHECK (caption IS NULL OR char_length(caption) BETWEEN 1 AND 200),
    CONSTRAINT event_series_photos_position_uq UNIQUE (series_id, position)
        DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT event_series_photos_media_uq UNIQUE (series_id, media_id)
);

CREATE INDEX event_series_photos_org_idx ON event_series_photos (org_id);
CREATE INDEX event_series_photos_media_idx ON event_series_photos (media_id);

-- A video is a LINK: provider plus the id parsed out of it, never the bytes.
-- youtube / vimeo / rutube carry a parsed video_id (the page builds the
-- privacy-friendly embed from it); 'https' is any other https page (a plain
-- link or a direct video file), so it has no id.
CREATE TABLE event_series_videos (
    id         uuid        PRIMARY KEY DEFAULT uuidv7(),
    org_id     uuid        NOT NULL,
    series_id  uuid        NOT NULL,
    provider   text        NOT NULL,
    video_id   text,
    url        text        NOT NULL,
    position   smallint    NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT event_series_videos_series_fk FOREIGN KEY (series_id, org_id)
        REFERENCES event_series (id, org_id) ON DELETE CASCADE,
    CONSTRAINT event_series_videos_position_check CHECK (position BETWEEN 0 AND 9),
    CONSTRAINT event_series_videos_provider_check
        CHECK (provider IN ('youtube', 'vimeo', 'rutube', 'https')),
    CONSTRAINT event_series_videos_id_check CHECK (
        (provider = 'https' AND video_id IS NULL)
        OR (provider <> 'https' AND video_id IS NOT NULL AND char_length(video_id) BETWEEN 1 AND 64)
    ),
    CONSTRAINT event_series_videos_url_check
        CHECK (url ~ '^https://' AND char_length(url) <= 500),
    CONSTRAINT event_series_videos_position_uq UNIQUE (series_id, position)
        DEFERRABLE INITIALLY IMMEDIATE
);

CREATE INDEX event_series_videos_org_idx ON event_series_videos (org_id);

COMMENT ON TABLE event_series_photos IS
    'Up to 30 photos of a tour page. position 0..29 + UNIQUE (series_id, position) cap it.';
COMMENT ON TABLE event_series_videos IS
    'Up to 10 video LINKS of a tour page (provider + parsed id), never bytes.';

-- +goose Down
DROP TABLE IF EXISTS event_series_videos;
DROP TABLE IF EXISTS event_series_photos;
