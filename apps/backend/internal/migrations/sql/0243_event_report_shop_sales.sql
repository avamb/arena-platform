-- +goose Up
ALTER TABLE event_report_lines DROP CONSTRAINT event_report_lines_category_check;
ALTER TABLE event_report_lines ADD CONSTRAINT event_report_lines_category_check CHECK (category IN (
    'sales',
    'refunds',
    'referral_cashback',
    'complimentary',
    'scans',
    'commissions',
    'payouts',
    'shop_sales'
));

-- +goose Down
DELETE FROM event_report_lines WHERE category = 'shop_sales';
ALTER TABLE event_report_lines DROP CONSTRAINT event_report_lines_category_check;
ALTER TABLE event_report_lines ADD CONSTRAINT event_report_lines_category_check CHECK (category IN (
    'sales',
    'refunds',
    'referral_cashback',
    'complimentary',
    'scans',
    'commissions',
    'payouts'
));
