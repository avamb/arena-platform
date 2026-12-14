-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE shop_sales (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    org_id uuid NOT NULL REFERENCES organizations(id),
    title text NOT NULL CHECK (char_length(btrim(title)) BETWEEN 1 AND 200),
    state text NOT NULL DEFAULT 'draft' CHECK (state IN ('draft', 'published', 'stopped')),
    discount_kind text NOT NULL CHECK (discount_kind IN ('percent', 'fixed_price')),
    percent smallint,
    scope text NOT NULL CHECK (scope IN ('all', 'selected')),
    starts_at timestamptz,
    ends_at timestamptz,
    show_countdown boolean NOT NULL DEFAULT true,
    badge_text text NOT NULL DEFAULT '' CHECK (char_length(badge_text) <= 40),
    page_slug text CHECK (length(page_slug) BETWEEN 1 AND 200 AND page_slug = lower(page_slug)
        AND page_slug !~ '[/?#[:space:]]'),
    page_title text NOT NULL DEFAULT '',
    page_body text NOT NULL DEFAULT '',
    page_image_media_id uuid REFERENCES media_objects(id) ON DELETE SET NULL,
    version integer NOT NULL DEFAULT 1 CHECK (version > 0),
    created_by uuid REFERENCES users(id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    stopped_at timestamptz,
    CONSTRAINT shop_sales_page_slug_unique UNIQUE (org_id, page_slug),
    CHECK ((discount_kind = 'percent' AND percent IS NOT NULL AND percent BETWEEN 1 AND 90)
        OR (discount_kind = 'fixed_price' AND percent IS NULL AND scope = 'selected')),
    CHECK ((state = 'draft' AND starts_at IS NULL AND ends_at IS NULL)
        OR (starts_at IS NOT NULL AND ends_at IS NOT NULL AND ends_at > starts_at
            AND ends_at - starts_at <= interval '2160 hours')),
    CHECK ((state = 'stopped') = (stopped_at IS NOT NULL))
);

CREATE INDEX shop_sales_published_idx ON shop_sales (org_id, ends_at, starts_at)
    WHERE state = 'published';

CREATE TABLE shop_sale_items (
    sale_id uuid NOT NULL REFERENCES shop_sales(id) ON DELETE CASCADE,
    product_id uuid NOT NULL REFERENCES shop_products(id) ON DELETE CASCADE,
    variant_id uuid REFERENCES shop_variants(id) ON DELETE CASCADE,
    price_minor bigint,
    UNIQUE NULLS NOT DISTINCT (sale_id, product_id, variant_id),
    CHECK ((variant_id IS NULL AND price_minor IS NULL)
        OR (variant_id IS NOT NULL AND price_minor IS NOT NULL AND price_minor >= 0))
);

CREATE INDEX shop_sale_items_product_idx ON shop_sale_items (product_id);
CREATE INDEX shop_sale_items_variant_idx ON shop_sale_items (variant_id) WHERE variant_id IS NOT NULL;

ALTER TABLE shop_settings ADD COLUMN timezone text;

ALTER TABLE shop_order_items
    ADD COLUMN list_price_minor bigint,
    ADD COLUMN sale_id uuid REFERENCES shop_sales(id),
    ADD CONSTRAINT shop_order_items_sale_snapshot_check CHECK (
        (sale_id IS NULL AND list_price_minor IS NULL)
        OR (sale_id IS NOT NULL AND list_price_minor IS NOT NULL AND list_price_minor > unit_price_minor));

CREATE INDEX shop_order_items_sale_idx ON shop_order_items (sale_id) WHERE sale_id IS NOT NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_order_items
    DROP CONSTRAINT shop_order_items_sale_snapshot_check,
    DROP COLUMN sale_id,
    DROP COLUMN list_price_minor;
ALTER TABLE shop_settings DROP COLUMN timezone;
DROP TABLE shop_sale_items;
DROP TABLE shop_sales;
