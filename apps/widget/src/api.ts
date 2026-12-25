/**
 * api.ts — public-surface API client for the Arena Tickets widget.
 *
 * All requests use only unauthenticated public endpoints:
 *   GET /v1/public/feeds/{feed_token}/events/{event_id}
 *   GET /v1/event-sessions/{id}/schema   (ETag-cached, immutable per checksum)
 *   GET /v1/event-sessions/{id}/seat-status[?since_version=N]
 *   POST /v1/public/feeds/{token}/checkout/start   (WID-D)
 *   POST /v1/public/feeds/{token}/checkout/quote   (price + promo code, no hold)
 *   GET  /v1/public/checkout/{token}               (WID-D)
 *   POST /v1/public/checkout/{token}/recover       (WID-D, wraps WID-0c)
 *   POST /v1/public/checkout/{token}/hosted        (embedded payment fallback, spec 65)
 *   POST /v1/public/checkout/{token}/buyer         (attach the buyer to a prepared checkout)
 *   POST /v1/public/checkout/{token}/cancel        (cancel an unfinished checkout)
 *   POST /v1/public/feeds/{token}/sessions/{id}/sale-subscriptions  ("notify me when sales open")
 *   GET  /v1/public/checkout/{token}/referral      ("Refer a friend" code of a paid order)
 *
 * The schema cache is module-level so a single widget instance does not
 * re-download the geometry on every re-render.  It is keyed by session ID
 * and stores the ETag alongside the parsed response for conditional requests.
 */

import type {
  FeedEventDetailResponse,
  FeedEventsListResponse,
  FeedSiteResponse,
  SchemaResponse,
  SeatStatusResponse,
} from './types.js';
import type {
  CheckoutQuotePayload,
  CheckoutQuoteResponse,
  CheckoutStartPayload,
  CheckoutStartResponse,
  PublicShopItem,
  CheckoutStatusResponse,
  CheckoutRecoverResponse,
  CheckoutPreparePayload,
  CheckoutBuyerPayload,
  CheckoutBuyerResponse,
  CheckoutShopItemsPayload,
  CheckoutShopItemsResponse,
} from './lib/checkout.js';
import type { StartAttempts } from './lib/startAttempt.js';
import type { SaleSubscriptionPayload, SaleSubscriptionResponse } from './lib/saleSubscribe.js';
import { applySeatCategoryOverlay } from './lib/seatCategories.js';
import type { ReferralCode } from './lib/referral.js';

// ─── Structured API error ────────────────────────────────────────────────────

/**
 * Error thrown by API helpers when the backend returns a non-2xx response
 * with a structured error body.
 *
 * Still an `Error` (message format is unchanged), but carries the machine-
 * readable fields so UI code can branch on them, e.g. read
 * `err.details.conflicts` after a 409 from `postCheckoutStart`.
 */
export class ApiError extends Error {
  /** HTTP status code of the failed response. */
  readonly status: number;
  /** Machine-readable error code from the response body (or `http_<status>`). */
  readonly code: string;
  /** Structured error details from the response body (e.g. `conflicts`). */
  readonly details: Record<string, unknown>;

  constructor(
    message: string,
    opts: { status: number; code?: string; details?: Record<string, unknown> },
  ) {
    super(message);
    this.name = 'ApiError';
    this.status = opts.status;
    this.code = opts.code ?? `http_${opts.status}`;
    this.details = opts.details ?? {};
  }
}

// ─── Feed event detail ───────────────────────────────────────────────────────

/**
 * Fetch the full event detail (including sessions) from the public feed.
 *
 * @param feedToken  Public feed token.
 * @param eventId    Event UUID.
 * @param apiBase    Optional API base URL (e.g. "https://api.example.com").
 *                   When empty (default) the request uses a relative URL so
 *                   same-origin deployments work without configuration.
 * @throws Error when the response is non-2xx.
 */
export async function fetchFeedEvent(
  feedToken: string,
  eventId: string,
  apiBase = '',
): Promise<FeedEventDetailResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/events/${encodeURIComponent(eventId)}`;
  const res = await fetch(url);
  if (!res.ok) {
    throw new Error(`fetchFeedEvent HTTP ${res.status}: ${res.statusText}`);
  }
  return res.json() as Promise<FeedEventDetailResponse>;
}

/**
 * Fetch the published-events list for a feed token.
 *
 * Used by the widget to resolve which event to load when the embed only
 * provides `feed-token` (+ optionally `session-id`) — the contract the
 * WordPress shortcode emits — without an explicit `event-id` attribute.
 *
 * @param feedToken  Public feed token (path credential).
 * @param apiBase    Optional API base URL (default: relative).
 * @throws Error when the response is non-2xx.
 */
export async function fetchFeedEvents(
  feedToken: string,
  apiBase = '',
): Promise<FeedEventsListResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/events`;
  const res = await fetch(url);
  if (!res.ok) {
    throw new Error(`fetchFeedEvents HTTP ${res.status}: ${res.statusText}`);
  }
  return res.json() as Promise<FeedEventsListResponse>;
}

// ─── Thank-you blocks ────────────────────────────────────────────────────────

/**
 * GET /v1/public/feeds/{token}/site - the organizer's thank-you note and
 * social links. Older servers answer 404; the caller treats any failure as
 * "draw nothing".
 */
export async function fetchFeedSite(feedToken: string, apiBase = ''): Promise<FeedSiteResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/site`;
  const res = await fetch(url);
  if (!res.ok) throw await apiErrorFromResponse(res, 'fetchFeedSite');
  return res.json() as Promise<FeedSiteResponse>;
}

/**
 * POST /v1/public/checkout/{checkoutToken}/marketing - subscribe the paid
 * order's e-mail to the organizer's news (double opt-in).
 *
 * @throws ApiError: 409 `checkout.not_paid`, 429, other non-2xx.
 */
export async function postCheckoutMarketing(
  checkoutToken: string,
  body: { text_version: string; page_url?: string },
  apiBase = '',
): Promise<{ status: 'pending' | 'already_confirmed' }> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/marketing`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutMarketing');
  return res.json().catch(() => ({ status: 'pending' })) as Promise<{ status: 'pending' | 'already_confirmed' }>;
}

// ─── Session schema ──────────────────────────────────────────────────────────

/**
 * Fetch the session geometry schema from the current state, every time.
 *
 * Nothing is cached, neither here nor in the browser (the server answers
 * `Cache-Control: no-store`): the schema carries the tiers' prices and
 * colours and the per-seat categories, which change without a new plan
 * geometry, so a stored copy showed a repainted category's old colour.
 *
 * @param sessionId  Event session UUID.
 * @param apiBase    Optional API base URL (default: relative).
 * @throws Error when the response is non-2xx.
 */
export async function fetchSessionSchema(sessionId: string, apiBase = ''): Promise<SchemaResponse> {
  const url = `${apiBase}/v1/event-sessions/${encodeURIComponent(sessionId)}/schema`;

  const res = await fetch(url, { cache: 'no-store' });
  if (!res.ok) {
    throw new Error(`fetchSessionSchema HTTP ${res.status}: ${res.statusText}`);
  }

  // S1a: fold the per-seat category truth into geometry + category_prices once,
  // so every consumer sees one price per seat.
  return applySeatCategoryOverlay((await res.json()) as SchemaResponse);
}

// ─── Seat status (snapshot + delta) ─────────────────────────────────────────

/**
 * Fetch the full seat-status snapshot for a session.
 *
 * @param sessionId  Event session UUID.
 * @param apiBase    Optional API base URL (default: relative).
 * @throws Error when the response is non-2xx.
 */
export async function fetchSeatStatus(sessionId: string, apiBase = ''): Promise<SeatStatusResponse> {
  const url = `${apiBase}/v1/event-sessions/${encodeURIComponent(sessionId)}/seat-status`;
  const res = await fetch(url);
  if (!res.ok) {
    throw new Error(`fetchSeatStatus HTTP ${res.status}: ${res.statusText}`);
  }
  return res.json() as Promise<SeatStatusResponse>;
}

/**
 * Fetch a seat-status delta since a given version cursor.
 * Returns only rows whose status changed after `sinceVersion`.
 *
 * @param sessionId    Event session UUID.
 * @param sinceVersion Version cursor from the last full/delta fetch.
 * @param apiBase      Optional API base URL (default: relative).
 * @throws Error when the response is non-2xx.
 */
export async function fetchSeatStatusDelta(
  sessionId: string,
  sinceVersion: number,
  apiBase = '',
): Promise<SeatStatusResponse> {
  const url =
    `${apiBase}/v1/event-sessions/${encodeURIComponent(sessionId)}/seat-status` +
    `?since_version=${sinceVersion}`;
  const res = await fetch(url);
  if (!res.ok) {
    throw new Error(`fetchSeatStatusDelta HTTP ${res.status}: ${res.statusText}`);
  }
  return res.json() as Promise<SeatStatusResponse>;
}

// ─── Checkout (WID-D) ────────────────────────────────────────────────────────

/**
 * Build the {@link ApiError} for a non-2xx response, reading the arena error
 * envelope when the body has one. `label` names the call in the message.
 */
export async function apiErrorFromResponse(res: Response, label: string): Promise<ApiError> {
  let detail = '';
  let code: string | undefined;
  let details: Record<string, unknown> | undefined;
  try {
    // Arena backend sends the nested envelope: {"error": {"code": "...", "message": "...", "details": {...}}}
    const body = (await res.json()) as { error?: unknown; message?: string };
    const errBody = body.error;
    if (errBody !== null && typeof errBody === 'object') {
      // Standard arena-backend nested envelope.
      const nested = errBody as { code?: string; message?: string; details?: Record<string, unknown> };
      detail = nested.message ?? '';
      code = nested.code;
      details = nested.details;
    } else if (typeof errBody === 'string') {
      // Legacy flat-string fallback: {"error": "code_string", ...}
      detail = errBody;
      code = errBody || undefined;
      const d = (body as Record<string, unknown>)['details'];
      if (d !== null && d !== undefined && typeof d === 'object') {
        details = d as Record<string, unknown>;
      }
    } else if (typeof body.message === 'string') {
      // Last-resort fallback: {"message": "..."}
      detail = body.message;
    }
  } catch { /* ignore non-JSON error bodies */ }
  return new ApiError(
    `${label} HTTP ${res.status}${detail ? `: ${detail}` : ''}`,
    { status: res.status, code, details },
  );
}

/**
 * POST /v1/public/feeds/{feedToken}/checkout/start
 *
 * Creates a new anonymous checkout session, reserves seats / GA capacity,
 * and returns a `redirect_url` for the payment provider plus a `checkout_token`
 * for subsequent status / recovery calls.
 *
 * @param feedToken  Public feed token.
 * @param payload    Checkout start payload.
 * @param apiBase    Optional API base URL (e.g. "https://api.example.com").
 *                   When empty (default) the request uses a relative URL.
 * @param attempts   The caller's attempts (lib/startAttempt.ts). With them the
 *                   request carries an Idempotency-Key, and a press after a
 *                   lost answer replays the same order. Its answer then has an
 *                   empty `payment.client_secret` (read it from the status).
 * @throws ApiError when the response is non-2xx — carries `status`, `code`,
 *         and `details` (e.g. `details.conflicts` on a 409 seat conflict).
 */
export async function postCheckoutStart(
  feedToken: string,
  payload: CheckoutStartPayload,
  apiBase = '',
  attempts?: StartAttempts,
): Promise<CheckoutStartResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/checkout/start`;
  const attempt = attempts?.take(url, payload);
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...(attempt && { 'Idempotency-Key': attempt.key }) },
    body: attempt?.body ?? JSON.stringify(payload),
  });
  if (!res.ok) {
    if (attempt) attempts?.answered(attempt, res.status);
    throw await apiErrorFromResponse(res, 'postCheckoutStart');
  }
  // A 2xx whose body breaks off is a lost answer too: settled only once read.
  const answer = (await res.json()) as CheckoutStartResponse;
  if (attempt) attempts?.answered(attempt, res.status);
  return answer;
}

/**
 * POST /v1/public/feeds/{feedToken}/checkout/start with `prepare: true`
 * (preload-payment="checkout"): creates the order, the hold and the embedded
 * Stripe session WITHOUT a buyer, while the person still types.
 *
 * @param idempotencyKey  One per prepare attempt: a repeated request with the
 *                        same key never creates a second order.
 * @throws ApiError. 409 / 422 `checkout.prepare_unavailable` means this cart
 *         or channel goes the classic way.
 */
export async function postCheckoutPrepare(
  feedToken: string,
  payload: CheckoutPreparePayload,
  apiBase: string,
  idempotencyKey: string,
): Promise<CheckoutStartResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/checkout/start`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'Idempotency-Key': idempotencyKey },
    body: JSON.stringify(payload),
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutPrepare');
  return res.json() as Promise<CheckoutStartResponse>;
}

/**
 * POST /v1/public/checkout/{checkoutToken}/buyer
 *
 * Attaches the buyer (e-mail, name, phone, consent) to a prepared checkout.
 * Does not call Stripe: the widget gives Stripe the e-mail itself.
 *
 * @throws ApiError. 422 is the buyer's to fix (e-mail, name, phone, consent);
 *         404 / 409 (`checkout.not_payable`, `checkout.buyer_already_set`)
 *         mean the prepared checkout cannot be used.
 */
export async function postCheckoutBuyer(
  checkoutToken: string,
  payload: CheckoutBuyerPayload,
  apiBase = '',
): Promise<CheckoutBuyerResponse> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/buyer`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutBuyer');
  return res.json() as Promise<CheckoutBuyerResponse>;
}

/** Replace shop lines on an unpaid checkout (spec 71 §6.1). */
export async function putCheckoutShopItems(
  checkoutToken: string,
  payload: CheckoutShopItemsPayload,
  apiBase = '',
): Promise<CheckoutShopItemsResponse> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/shop-items`;
  const res = await fetch(url, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'putCheckoutShopItems');
  return res.json() as Promise<CheckoutShopItemsResponse>;
}

/**
 * POST /v1/public/checkout/{checkoutToken}/payment-info
 *
 * AddPaymentInfo for server-side Meta / GA4 (spec 68): the payment details
 * are complete. Empty body, best effort; the caller ignores failures.
 */
export async function postCheckoutPaymentInfo(checkoutToken: string, apiBase = ''): Promise<void> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/payment-info`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: '{}',
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutPaymentInfo');
}

/**
 * POST /v1/public/checkout/{checkoutToken}/cancel
 *
 * Cancels an unfinished checkout: the platform expires its embedded Stripe
 * session first, then cancels the order and releases the places. Sent with
 * `keepalive` so it survives the page being left.
 *
 * @returns The order's status after the call (`cancelled`, `paid`, `expired`,
 *          `needs_help`, `refunded`) and whether it is cancelled; null when the
 *          answer has no readable body.
 * @throws ApiError. 409 `checkout.payment_in_progress`: Stripe refused, the
 *         money is going through.
 */
export async function postCheckoutCancel(
  checkoutToken: string,
  apiBase = '',
  opts: { keepalive?: boolean; keepHold?: boolean } = {},
): Promise<CheckoutCancelResponse | null> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/cancel`;
  // Spec 67 §4.5: `keep_hold` cancels the order and leaves the places in the hold.
  const init: RequestInit = { method: 'POST', keepalive: opts.keepalive === true };
  if (opts.keepHold === true) {
    init.headers = { 'Content-Type': 'application/json' };
    init.body = JSON.stringify({ keep_hold: true });
  }
  const res = await fetch(url, init);
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutCancel');
  try {
    return (await res.json()) as CheckoutCancelResponse;
  } catch {
    return null;
  }
}

/** Response of POST /v1/public/checkout/{checkoutToken}/cancel. */
export interface CheckoutCancelResponse {
  checkout_token?: string;
  status?: string;
  /** True when the order is cancelled (now or by an earlier call). */
  cancelled?: boolean;
}

/**
 * POST /v1/public/feeds/{feedToken}/checkout/quote
 *
 * Prices the cart (with an optional promo code) WITHOUT holding anything:
 * no seat, no capacity, no order. The amounts are the ones checkout/start will
 * store and send to the payment page.
 *
 * @param signal  Aborts the request; the promo controller uses it to bound the
 *                wait, so a hung quote can never hold the buyer's cart.
 * @throws ApiError when the response is non-2xx. A code that does not fit the
 *         order is a 422 whose `code` starts with `promo.`.
 */
export async function postCheckoutQuote(
  feedToken: string,
  payload: CheckoutQuotePayload,
  apiBase = '',
  signal?: AbortSignal,
): Promise<CheckoutQuoteResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/checkout/quote`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
    signal,
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutQuote');
  return res.json() as Promise<CheckoutQuoteResponse>;
}

/**
 * GET /v1/public/checkout/{checkoutToken}
 *
 * Poll the anonymous order status.  No JWT required — the `checkout_token` in
 * the URL is the bearer credential.
 *
 * Possible statuses:
 *   pending  — payment in progress (keep polling)
 *   paid     — order complete; `tickets` array is populated
 *   expired  — hold expired; call `postCheckoutRecover` if recoverable
 *   failed   — payment abandoned; terminal
 *
 * @param checkoutToken  Anonymous checkout token from checkout/start.
 * @param apiBase        Optional API base URL (e.g. "https://api.example.com").
 *                       When empty (default) the request uses a relative URL.
 * @throws Error when the response is non-2xx.
 */
export async function getCheckoutStatus(
  checkoutToken: string,
  apiBase = '',
  opts: { includePayment?: boolean } = {},
): Promise<CheckoutStatusResponse> {
  // `include=payment` asks the platform to re-supply the embedded-payment
  // block while the order is pending (spec 65 §3.7). The answer carries a
  // client secret, so it is never cached.
  const query = opts.includePayment ? '?include=payment' : '';
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}${query}`;
  const res = opts.includePayment ? await fetch(url, { cache: 'no-store' }) : await fetch(url);
  if (!res.ok) {
    let detail = '';
    let code: string | undefined;
    let details: Record<string, unknown> | undefined;
    try {
      // WID-T4: parse the nested envelope just like postCheckoutStart/postCheckoutRecover.
      // Arena backend sends {"error": {"code": "...", "message": "...", "details": {...}}}.
      const body = (await res.json()) as { error?: unknown; message?: string };
      const errBody = body.error;
      if (errBody !== null && typeof errBody === 'object') {
        // Standard arena-backend nested envelope.
        const nested = errBody as { code?: string; message?: string; details?: Record<string, unknown> };
        detail = nested.message ?? '';
        code = nested.code;
        details = nested.details;
      } else if (typeof errBody === 'string') {
        // Legacy flat-string fallback: {"error": "code_string", ...}
        detail = errBody;
        code = errBody || undefined;
        const d = (body as Record<string, unknown>)['details'];
        if (d !== null && d !== undefined && typeof d === 'object') {
          details = d as Record<string, unknown>;
        }
      } else if (typeof body.message === 'string') {
        // Last-resort fallback: {"message": "..."}
        detail = body.message;
      }
    } catch { /* ignore non-JSON bodies */ }
    throw new ApiError(
      `getCheckoutStatus HTTP ${res.status}${detail ? `: ${detail}` : ''}`,
      { status: res.status, code, details },
    );
  }
  const body = (await res.json()) as CheckoutStatusResponse;
  // The platform now also answers needs_help / refunded (spec 62 P-16). This
  // widget has no screen for them: keep its earlier behaviour, where an order
  // parked for review kept spinning and a refunded one showed the generic
  // final screen. cancelled is kept as it is: it is final, and the host page
  // gets it as the reason of arena:order_failed. Pages that render the other
  // states read the raw status.
  const raw = body.status as string;
  if (raw === 'needs_help') body.status = 'pending';
  else if (raw === 'refunded') body.status = 'failed';
  return body;
}

/**
 * POST /v1/public/checkout/{checkoutToken}/hosted
 *
 * The way out when the embedded payment form cannot be used (Stripe.js did
 * not load, the host's CSP forbids it, init failed): the platform expires the
 * Elements session and creates a hosted one on the same hold (spec 65 §3.5).
 *
 * @returns the hosted page address to send the buyer to.
 * @throws ApiError. 409 `checkout.hosted_fallback_unavailable` or
 *         `checkout.not_payable` means the order cannot be paid any more:
 *         start it again. Anything else is a transient failure.
 */
export async function postCheckoutHosted(
  checkoutToken: string,
  apiBase = '',
): Promise<{ redirect_url: string }> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/hosted`;
  const res = await fetch(url, { method: 'POST' });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postCheckoutHosted');
  const body = (await res.json()) as { redirect_url?: string };
  return { redirect_url: body.redirect_url ?? '' };
}

/**
 * POST /v1/public/checkout/{checkoutToken}/recover
 *
 * Attempt to re-capture the same seats/GA when the hold has expired (WID-0c).
 * Returns a fresh `expires_at` timestamp when successful.
 *
 * Should only be called when `getCheckoutStatus` returns `expired`.
 *
 * @param checkoutToken  Anonymous checkout token from checkout/start.
 * @param apiBase        Optional API base URL (e.g. "https://api.example.com").
 *                       When empty (default) the request uses a relative URL.
 * @throws ApiError when the response is non-2xx.  A 409 carries:
 *   - `code = 'reservation.seats_conflict'` with `details.conflicts` (per-seat list)
 *   - `code = 'reservation.over_capacity'`  with `details.tier_id` / `details.requested`
 * These structured errors can be inspected with `parseConflictsFromApiError()`.
 */
export async function postCheckoutRecover(
  checkoutToken: string,
  apiBase = '',
): Promise<CheckoutRecoverResponse> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/recover`;
  const res = await fetch(url, { method: 'POST' });
  if (!res.ok) {
    let detail = '';
    let code: string | undefined;
    let details: Record<string, unknown> | undefined;
    try {
      // Arena backend sends the nested envelope: {"error": {"code": "...", "message": "...", "details": {...}}}
      const body = (await res.json()) as { error?: unknown; message?: string };
      const errBody = body.error;
      if (errBody !== null && typeof errBody === 'object') {
        // Standard arena-backend nested envelope.
        const nested = errBody as { code?: string; message?: string; details?: Record<string, unknown> };
        detail = nested.message ?? '';
        code = nested.code;
        details = nested.details;
      } else if (typeof errBody === 'string') {
        // Legacy flat-string fallback: {"error": "code_string", ...}
        detail = errBody;
        code = errBody || undefined;
        const d = (body as Record<string, unknown>)['details'];
        if (d !== null && d !== undefined && typeof d === 'object') {
          details = d as Record<string, unknown>;
        }
      } else if (typeof body.message === 'string') {
        // Last-resort fallback: {"message": "..."}
        detail = body.message;
      }
    } catch { /* ignore non-JSON error bodies */ }
    throw new ApiError(
      `postCheckoutRecover HTTP ${res.status}${detail ? `: ${detail}` : ''}`,
      { status: res.status, code, details },
    );
  }
  return res.json() as Promise<CheckoutRecoverResponse>;
}

// ─── Sale subscription ("notify me when sales open") ─────────────────────────

/**
 * POST /v1/public/feeds/{feedToken}/sessions/{sessionId}/sale-subscriptions
 *
 * Asks the platform to e-mail the buyer when sales open for a session that is
 * "soon". The answer is 202 `{status: "check_email"}`: nothing is subscribed
 * until the buyer opens the letter and confirms the address.
 *
 * @throws ApiError when the response is non-2xx. The `code` is one of
 *         `subscription.invalid_email`, `.consent_required`, `.consent_outdated`,
 *         `.sales_open`, `.rate_limited` or `feed.rate_limited`.
 */
export async function postSaleSubscription(
  feedToken: string,
  sessionId: string,
  payload: SaleSubscriptionPayload,
  apiBase = '',
): Promise<SaleSubscriptionResponse> {
  const url = `${apiBase}/v1/public/feeds/${encodeURIComponent(feedToken)}/sessions/${encodeURIComponent(sessionId)}/sale-subscriptions`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!res.ok) throw await apiErrorFromResponse(res, 'postSaleSubscription');
  // The 202 is the whole answer; a body that does not parse must not turn it into a failure.
  return res.json().catch(() => ({ status: 'check_email' })) as Promise<SaleSubscriptionResponse>;
}

// ─── Refer a friend ──────────────────────────────────────────────────────────

/**
 * GET /v1/public/checkout/{checkoutToken}/referral
 *
 * The personal "Refer a friend" code of a PAID order. The `checkout_token` is
 * the credential. The platform answers 404 `referral.not_available` for every
 * order that has no code (not paid, no programme, programme over), so a caller
 * treats any failure as "show nothing".
 *
 * @throws ApiError when the response is non-2xx.
 */
export async function getCheckoutReferral(checkoutToken: string, apiBase = ''): Promise<ReferralCode> {
  const url = `${apiBase}/v1/public/checkout/${encodeURIComponent(checkoutToken)}/referral`;
  const res = await fetch(url);
  if (!res.ok) throw await apiErrorFromResponse(res, 'getCheckoutReferral');
  return res.json() as Promise<ReferralCode>;
}
