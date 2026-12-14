-- name: SumShopOrderPaymentRefunds :one
-- A standalone shop payment also counts legacy unallocated refunds and cashback.
-- A shared payment only counts refunds explicitly assigned to this shop order.
SELECT
    COALESCE(SUM(r.amount) FILTER (
        WHERE r.state = 'succeeded' AND r.origin <> 'referral_cashback'
    ), 0)::bigint AS accepted,
    COALESCE(SUM(r.amount) FILTER (
        WHERE r.state NOT IN ('failed', 'rejected')
          AND (o.origin IN ('shop', 'ticket_topup') OR (
              NOT (r.state = 'manual_review' AND r.provider_attempts = 0
                   AND r.provider_refund_id IS NULL AND r.provider IS NOT NULL)
              AND NOT (r.state = 'manual_review'
                       AND COALESCE(r.failure_code, '') IN ('reversed_after_success', 'failed_after_acceptance'))
          ))
    ), 0)::bigint AS live,
    COALESCE(SUM(r.amount) FILTER (
        WHERE r.state = 'succeeded' AND r.origin = 'referral_cashback' AND o.origin IN ('shop', 'ticket_topup')
    ), 0)::bigint AS cashback,
    COUNT(*) FILTER (
        WHERE r.state IN ('requested', 'approved', 'provider_pending', 'manual_review')
          AND r.origin <> 'referral_cashback'
    ) AS pending
FROM refunds r
JOIN shop_orders o ON o.payment_intent_id = r.payment_intent_id
WHERE o.id = sqlc.arg(shop_order_id)
  AND (r.shop_order_id = o.id OR o.origin IN ('shop', 'ticket_topup'));
