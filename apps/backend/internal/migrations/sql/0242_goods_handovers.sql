-- 0242_goods_handovers.sql — organizer record of ticket handover (spec 71 §4.4).

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE goods_handovers (
    ticket_id uuid PRIMARY KEY REFERENCES tickets(id),
    org_id uuid NOT NULL REFERENCES organizations(id),
    handed_at timestamptz NOT NULL DEFAULT now(),
    handed_by uuid REFERENCES users(id),
    via text NOT NULL CHECK (via IN ('web', 'bot', 'scanner'))
);

CREATE INDEX goods_handovers_org_idx ON goods_handovers (org_id);

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP TABLE goods_handovers;
