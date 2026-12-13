-- 0238_ticket_tier_admits.sql — a category whose tickets do not admit
-- (spec 08_architecture/71 §4.3, stage 0a). An add-on category sold as goods
-- (a bottle of wine next to the ticket) issues an ordinary ticket with a
-- barcode, which is how the goods are handed over, but that ticket must not
-- open the gate.
--
-- ticket_tiers.admits             false: the category's tickets are goods to
--                                 hand over, not entry. Only an add-on
--                                 category may be one (ticket_tiers_admits_
--                                 requires_addon): a main category that does
--                                 not admit would leave a cart without an
--                                 entry ticket. Not the same as is_addon: an
--                                 "extra child" add-on still admits.
-- ticket_tiers.admits_changed_at  the last time the flag changed. The MACS
--                                 revoked list reports a ticket of a
--                                 non-admitting category with this time,
--                                 because its own status stays 'active'.
--
-- Numbers 0229-0237 are reserved by another open release branch.
-- No permission is seeded.

-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE ticket_tiers ADD COLUMN admits boolean NOT NULL DEFAULT true;
ALTER TABLE ticket_tiers ADD COLUMN admits_changed_at timestamptz NULL;
ALTER TABLE ticket_tiers ADD CONSTRAINT ticket_tiers_admits_requires_addon
    CHECK (admits OR is_addon);

COMMENT ON COLUMN ticket_tiers.admits IS
    'false: the category''s tickets are goods to hand over and never admit at the gate; only an add-on category may be one.';
COMMENT ON COLUMN ticket_tiers.admits_changed_at IS
    'When admits last changed; the MACS revoked list reports non-admitting tickets with this time.';

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE ticket_tiers DROP CONSTRAINT ticket_tiers_admits_requires_addon;
ALTER TABLE ticket_tiers DROP COLUMN admits_changed_at;
ALTER TABLE ticket_tiers DROP COLUMN admits;
