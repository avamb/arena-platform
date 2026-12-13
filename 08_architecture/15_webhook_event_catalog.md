# Webhook event catalog (feature S-1)

Short reference table of outbox event types that are dispatched to external
webhook subscribers. Each event is appended to the `outbox` table inside the
same transaction as the domain mutation that produced it (transactional
outbox pattern) and delivered at-least-once by the dispatcher.

Naming convention: `v1.<aggregate>.<verb-past-tense>`.

## Generic catalog events

| Event type             | Aggregate type | Aggregate ID                 | Trigger                                                                                            |
| ---------------------- | -------------- | ---------------------------- | -------------------------------------------------------------------------------------------------- |
| `v1.order.placed`      | `order`        | order / checkout_session UUID | Checkout session transitions to a paid / placed state.                                              |
| `v1.ticket.created`    | `ticket`       | ticket UUID                  | New ticket row issued after successful checkout.                                                    |
| `v1.ticket.refunded`   | `ticket`       | ticket UUID                  | Refund webhook finalizes (`succeeded`) and `CancelTicketsByCheckoutSession` cancels linked tickets. |
| `v1.ticket.revoked`    | `ticket`       | ticket UUID                  | Complimentary issuance revocation (`POST /v1/complimentary/{id}/revoke`).                          |
| `v1.session.cancelled` | `session`      | session UUID                 | Session status transitions to `cancelled` via the session UPDATE endpoint.                          |
| `v1.order.paid`        | `order`        | order UUID                   | The last ticket of a paid order is issued: the sale is complete (`htickets`, the primary source of the MACS and Bil24-site `order.paid` webhooks). |
| `v1.order.cancelled`   | `order`        | order UUID                   | An order is cancelled (`ordering.Cancel`); the Bil24-site dispatcher turns it into `order.cancelled`. |
| `v1.ticket.cancelled`  | `ticket`       | ticket UUID                  | An operator cancels a ticket (`POST /v1/tickets/{id}/cancel`); it stops admitting at once.          |
| `v1.ticket.scanned`    | `ticket`       | ticket UUID                  | A door scan is recorded: arena's own scanner callback (`POST /v1/scanner/scan-events`) or MACS (`POST /v1/macs/scan-events`, task M1). One per new `scan_events` row with a known ticket, admitted or denied; a replayed scan emits nothing. |
| `v1.ticket.reissued`   | `ticket`       | ticket UUID (old ticket)     | A ticket reissue (spec 63) closed the ticket as `transferred`: its codes stop admitting. MACS and the sites hear it as `ticket.refunded` of the old number; no money moved. |
| `v1.ticket.reissue_issued` | `ticket`   | ticket UUID (new ticket)     | The replacement of a reissued ticket, same order and seat, new number and barcode. MACS hears it as `order.paid` of that one ticket. |
| `v1.refund.blocked_scanned` | `ticket`  | ticket UUID                  | A refund of a ticket already scanned at the gate was refused (once per ticket and actor per day). |
| `v1.scanner.double_entry` | `ticket`       | ticket UUID                  | An entry of the door-control app is not the first entry of its ticket (spec 69 MA-18). Payload: `ticket_id`, `session_id`, `event_id`, `org_id`, `scan_record_id` (the conflicting record), `source`. Internal: read by the Telegram sales leg only, once per record. |
| `v1.refund.scan_exception_granted` | `ticket` | ticket UUID          | A platform superadmin allowed one refund of a scanned ticket.                                       |
| `v1.shop.order.paid`   | `shop_order`   | shop order UUID              | A merchandise-shop order is marked paid (payment webhook or a free order); stock is taken off the shelf in the same transaction. |
| `v1.shop.order.shipped` | `shop_order`  | shop order UUID              | An organizer marks a paid order shipped (`POST .../shop/orders/{id}/ship`); a repeat press changes the note and emits nothing. |
| `v1.shop.order.refunded` | `shop_order` | shop order UUID              | The refunded amount of an order grew (a refund reached `succeeded`); one event per increase, so a partial refund followed by the rest emits two. |
| `v1.shop.order.manual_review` | `shop_order` | shop order UUID       | A payment arrived after the hold expired and the goods are gone: the order is parked for the organizer, nothing is oversold. |

## Bil24-shaped scanner events (legacy compatibility)

These events use a Bil24-compatible payload shape and are kept distinct from
the generic catalog so legacy Bil24 scanner software can consume them
unchanged. They share the `scanner.ticket` aggregate type.

| Event type                  | Aggregate type    | Aggregate ID    | Trigger                                                       |
| --------------------------- | ----------------- | --------------- | ------------------------------------------------------------- |
| `v1.scanner.ticket.issued`   | `scanner.ticket` | ticket UUID     | After tickets are issued for a checkout session.              |
| `v1.scanner.ticket.revoked`  | `scanner.ticket` | ticket UUID     | Generic ticket cancellation (non-refund).                     |
| `v1.scanner.ticket.refunded` | `scanner.ticket` | refund UUID     | Refund webhook finalizes and tickets are cancelled.           |

## Payload schemas

All payloads are JSON objects. Timestamps are RFC3339 in UTC. Monetary
amounts are in minor units; the currency is an ISO-4217 string.

### `v1.ticket.refunded`

```json
{
  "ticket_id":           "<uuid>",
  "checkout_session_id": "<uuid>",
  "refund_id":           "<uuid>",
  "amount":              123456,
  "currency":            "EUR",
  "refunded_at":         "2026-06-30T12:34:56Z"
}
```

### `v1.ticket.revoked`

```json
{
  "ticket_id":                 "<uuid>",
  "complimentary_issuance_id": "<uuid>",
  "reason":                    "complimentary_revocation",
  "revoked_at":                "2026-06-30T12:34:56Z"
}
```

The `complimentary_issuance_id` field is omitted when the revocation is not
sourced from a complimentary issuance.

### `v1.session.cancelled`

```json
{
  "session_id":      "<uuid>",
  "event_id":        "<uuid>",
  "status":          "cancelled",
  "previous_status": "scheduled",
  "cancelled_at":    "2026-06-30T12:34:56Z"
}
```

`previous_status` is omitted when not available; `event_id` is included for
routing convenience.

### `v1.ticket.reissued` and `v1.ticket.reissue_issued`

Written in the SAME transaction as the reissue (spec 63): first one
`v1.ticket.reissued` per closed ticket, then one `v1.ticket.reissue_issued` per
new ticket. A consumer may receive them in any order; neither depends on the
other. Neither reaches the sales chat or billing: the order, its money and its
places do not change.

```json
{
  "ticket_id":     "<uuid of the old ticket>",
  "new_ticket_id": "<uuid>",
  "order_id":      "<uuid>",
  "org_id":        "<uuid>",
  "session_id":    "<uuid>",
  "reason":        "reissued"
}
```

```json
{
  "ticket_id":          "<uuid of the new ticket>",
  "replaces_ticket_id": "<uuid>",
  "order_id":           "<uuid>",
  "org_id":             "<uuid>",
  "session_id":         "<uuid>"
}
```

No address is in either payload.

### `v1.ticket.scanned`

Written in the SAME transaction as the `scan_events` row on the MACS route;
arena's own scanner callback still appends it in a separate short
transaction right after the insert.

```json
{
  "ticket_id":       "<uuid>",
  "session_id":      "<uuid>",
  "event_id":        "<uuid>",
  "org_id":          "<uuid>",
  "credential_code": "2100000001231",
  "scanned_at":      "2026-10-15T17:42:05Z",
  "result":          "admitted",
  "gate":            "Main",
  "device_id":       "dev-7",
  "scan_event_id":   "<uuid>"
}
```

A MACS scan adds `source: "macs"`, `scanner_label`, `external_scan_id`,
`subscriber_id`, `macs_result` (`admitted` / `rejected` / `duplicate`; the
latter two are stored as `result: "denied"`), `system_ticket_id` and
`first_admission` (true when this scan stamped `tickets.used_at`) and
`barcode_revoked` (true when the code MACS sent was taken back by the platform:
a cancelled, refunded or replaced ticket; such a scan never stamps
`used_at`, spec 63). A payload
without `source` comes from arena's own scanner. `scanned_at` is the moment
of the scan, which may lie days before the event was written (an offline
scanner's backlog): order by it, not by arrival.

### `v1.shop.order.*`

The merchandise shop (spec `08_architecture/47_merch_shop_module_ru.md`) writes
its events through `shop.Service.appendEvent` inside the transaction of the
order change, with `aggregate_type = "shop_order"`. All four share the same base
payload; money is in minor units of `currency`, and no buyer data is carried.

```json
{
  "order_id":       "<uuid>",
  "org_id":         "<uuid>",
  "number":         1042,
  "status":         "paid",
  "currency":       "ILS",
  "total":          15900,
  "refunded_minor": 0
}
```

`status` is the order status after the change (`paid`, `shipped`,
`partially_refunded`, `refunded`, `manual_review`). Extra fields per type:

| Event type | Extra fields |
| --- | --- |
| `v1.shop.order.paid` | `subtotal`, `shipping_fee` (minor units) |
| `v1.shop.order.shipped` | `tracking_note` (the note typed at dispatch, may be empty) |
| `v1.shop.order.refunded` | `refunded_now` (the increase caused by this refund, minor units); `refunded_minor` is the running total |
| `v1.shop.order.manual_review` | `reason` (`stock_short`), `short_items`: `[{variant_id, ordered, available}]` |

Consumers today: the Telegram leg `salesnotify` (`paid`, `refunded`,
`manual_review` go to subscriptions whose `kinds` contain `shop_sale` (the fact) or
`shop_delivery` (the card), spec 61 section 7a; `shipped` is not announced). The buyer e-mails are queued as `shop.order_email` worker jobs
in the same transaction, not through the outbox. The Bil24-site and MACS dispatchers have no mapping for these types, so a shop
order never reaches a WordPress site.

New event types are added to this catalog in the same PR that starts
emitting them.

## Delivery semantics

- **At-least-once.** Subscribers MUST be idempotent on `(event_type, aggregate_id, occurred_at)`.
- **Ordering.** Within a single aggregate_id the dispatcher delivers in
  insertion order; cross-aggregate ordering is not guaranteed.
- **Best-effort emission.** If the outbox writer or database is unavailable
  when the emitter tries to append, the failure is logged and the HTTP
  caller is not affected. The domain mutation (refund, revocation, session
  update) still succeeds in that case, mirroring the existing scanner
  emitter behaviour. Operators reconcile dropped events out-of-band.
