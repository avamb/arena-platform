-- 0252_shop_order_letter_text.sql — the shop owner's own text in the order letter.
--
-- shop_settings.order_letter_text  plain text the buyer reads in the letter
--                                  about a new shop order (and in the goods
--                                  block of the ticket letter for goods bought
--                                  with tickets). Line breaks are kept. NULL:
--                                  the letters carry nothing extra.

-- +goose Up

SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_settings
    ADD COLUMN order_letter_text text NULL
        CONSTRAINT shop_settings_order_letter_text_check
        CHECK (order_letter_text IS NULL OR char_length(order_letter_text) BETWEEN 1 AND 2000);

-- +goose Down

SET LOCAL lock_timeout = '5s';

ALTER TABLE shop_settings
    DROP COLUMN order_letter_text;
