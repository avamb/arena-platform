-- 0245_shop_stock_refund_once.sql — a refunded shop order goes back on the
-- shelf once (owner decision 2026-12-15).
--
-- When a paid shop order becomes fully refunded, shop.restockRefundedTx puts
-- the quantities its sale took off the shelf back and journals each variant
-- as a 'refund' move. A replayed webhook, a sweep repair or a second
-- projection of the same refund must not add the goods a second time: this
-- index allows ONE refund move per (order, variant), and the restock query
-- only moves stock for the rows its INSERT ... ON CONFLICT DO NOTHING won.
-- The 'refund' reason was never written before this migration, so no
-- existing row can violate the index.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE UNIQUE INDEX shop_stock_moves_refund_once_uq
    ON shop_stock_moves (order_id, variant_id)
    WHERE reason = 'refund';

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS shop_stock_moves_refund_once_uq;
