-- +goose Up
-- Names of the Meta campaigns an organization's ads run, remembered from the
-- last read of the ad account (the "what is running in ads" screens) so the
-- sales funnel can show a name next to the utm_campaign id. Not buyer data.
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS meta_campaign_names (
    org_id     uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    meta_id    text        NOT NULL,
    name       text        NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, meta_id)
);

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS meta_campaign_names;
