-- +goose Up
ALTER TABLE events ADD COLUMN scanner_privacy boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE events DROP COLUMN scanner_privacy;
