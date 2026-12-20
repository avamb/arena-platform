-- +goose Up
-- The partner's site of a counter promo (spec 08_architecture/74): the order
-- letter and the storefront show the partner as a link, so the buyer can go
-- from the code to the partner's site. NULL = no link. The handler checks that
-- it is an absolute http(s) URL; the CHECK only bounds its length.
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_counter_promos
    ADD COLUMN partner_url text CHECK (partner_url IS NULL OR char_length(partner_url) <= 500);

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_counter_promos DROP COLUMN IF EXISTS partner_url;
