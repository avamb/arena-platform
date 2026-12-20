-- Org Meta assets: the owner can hide assets that do not belong to the
-- organization (a connection made through the platform's own business
-- portfolio lists every pixel, ad account and page the token sees).
-- A hidden asset is never offered, never selected and never used.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE org_meta_assets ADD COLUMN hidden boolean NOT NULL DEFAULT false;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE org_meta_assets DROP COLUMN hidden;
