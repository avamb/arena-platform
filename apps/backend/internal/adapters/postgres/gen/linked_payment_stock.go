package gen

// LinkedPaymentHoldsStockSQL is the one condition by which a payment attempt
// (alias pi) keeps the goods, and with them the places, of a cart of tickets
// and goods. The hold sweep (hold_close.sql) and every close of the goods
// (internal/platform/shop, linked_shop_close.go) use it; two different answers
// would leave one half of a cart on the shelf and the other held.
//
//   - A payment being processed, accepted or waiting for an operator keeps
//     them without a limit.
//   - An attempt nobody paid yet keeps them until its page has ended plus the
//     15 minutes in which the provider may still report a payment
//     (hfeed.ReconcileMargin). A provider that never answers must not hold a
//     cart for ever. A payment that comes later is a late payment: the goods
//     and places are taken again, or the money goes back.
//
// A page whose end was not recorded is taken to live as long as the longest
// page of the hold's policy, at least holdpolicy.MinProviderPageLifetime
// (1860 s), after the hold ended: the hard limit of
// GetExpiredReservationsHoldAware.
const LinkedPaymentHoldsStockSQL = `(
              pi.state IN ('authorized', 'processing', 'succeeded', 'manual_review')
           OR (pi.state IN ('created', 'requires_action')
               AND COALESCE(
                       pi.page_expires_at,
                       (SELECT page_hold.expires_at + make_interval(secs => GREATEST(
                                   1860,
                                   COALESCE((page_hold.hold_policy ->> 'payment_seconds')::float8, 0)
                                   + COALESCE((page_hold.hold_policy ->> 'extend_seconds')::float8, 0)
                                     * COALESCE((page_hold.hold_policy ->> 'extend_count')::float8, 0)
                                   + COALESCE((page_hold.hold_policy ->> 'paying_seconds')::float8, 0)))
                        FROM   checkout_sessions page_cs
                        JOIN   reservations page_hold ON page_hold.id = page_cs.reservation_id
                        WHERE  page_cs.id = pi.checkout_session_id),
                       pi.created_at + interval '24 hours')
                   + interval '15 minutes' > now())
          )`
