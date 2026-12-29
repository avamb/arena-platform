/**
 * checkout.ts — Pure checkout-flow helpers for the Arena Tickets widget (WID-D).
 *
 * All functions are pure and side-effect-free — no DOM, no fetch, no timers.
 * The UI layer calls these to validate buyer input, detect email typos,
 * drive the checkout state machine, and localize all user-facing copy.
 *
 * Responsibilities:
 *  • Email typo-suggestion engine (gmail/outlook/yandex/seznam/yahoo etc.)
 *  • Buyer form validation driven by buyer_fields flags.
 *  • Checkout i18n copy (en / ru / cs / he).
 *  • Types for start/status/recovery API shapes.
 */

import type { components } from '../../../backend/openapi/clients/ts/index.js';

// ─── Types ────────────────────────────────────────────────────────────────────

// ─── Conflict types (WID-R2) ──────────────────────────────────────────────────

/**
 * One entry from the `details.conflicts` array in a 409
 * `reservation.seats_conflict` error response.
 *
 * Backend contract (seat_reservations.go `seatConflicts`):
 *  - `seat_key`: the requested seat key that could not be held
 *  - `status`:   why the seat is unavailable:
 *      "held"        — another session currently holds this seat
 *      "sold"        — seat has been converted to a ticket
 *      "unavailable" — seat is administratively made unavailable (blocked)
 *      "unknown"     — seat_key does not exist in the seating plan
 *      "unavailable" — catch-all used by the defensive hold/link guard
 */
export interface ConflictDetail {
  seat_key: string;
  status: string;
}

/**
 * Parse seat conflicts from an unknown error value that may be an ApiError
 * thrown by `postCheckoutStart` or `postCheckoutRecover`.
 *
 * Uses duck typing so `checkout.ts` stays free of circular imports
 * (ApiError is defined in `api.ts`).  An `ApiError` sets `name = 'ApiError'`
 * and carries `status`, `code`, and `details` — these three fields are
 * sufficient to identify and unpack the conflict payload.
 *
 * Returns an empty array when:
 *  - `err` is not an object (null, string, etc.)
 *  - `name` is not `'ApiError'`
 *  - `status` is not 409
 *  - `code` is not `'reservation.seats_conflict'`
 *  - `details.conflicts` is missing or not an array
 *  - Individual items fail the `{ seat_key: string, status: string }` shape guard
 *
 * @example
 * try {
 *   await postCheckoutStart(token, payload);
 * } catch (err) {
 *   const conflicts = parseConflictsFromApiError(err);
 *   if (conflicts.length > 0) {
 *     // highlight conflicting seats and show inline notice
 *   }
 * }
 */
export function parseConflictsFromApiError(err: unknown): ConflictDetail[] {
  if (err === null || typeof err !== 'object') return [];
  const e = err as Record<string, unknown>;
  if (e['name'] !== 'ApiError') return [];
  if (e['status'] !== 409) return [];
  if (e['code'] !== 'reservation.seats_conflict') return [];

  const details = e['details'];
  if (details === null || typeof details !== 'object') return [];
  const raw = (details as Record<string, unknown>)['conflicts'];
  if (!Array.isArray(raw)) return [];

  const conflicts: ConflictDetail[] = [];
  for (const item of raw) {
    if (
      item !== null &&
      typeof item === 'object' &&
      typeof (item as Record<string, unknown>)['seat_key'] === 'string' &&
      typeof (item as Record<string, unknown>)['status'] === 'string'
    ) {
      conflicts.push({
        seat_key: (item as Record<string, unknown>)['seat_key'] as string,
        status: (item as Record<string, unknown>)['status'] as string,
      });
    }
  }
  return conflicts;
}

/**
 * Build a `Set<string>` of the conflicting seat keys from a `ConflictDetail[]`
 * array (convenience helper for keyed DOM lookups and Set-based filtering).
 */
export function conflictKeySet(conflicts: ConflictDetail[]): Set<string> {
  return new Set(conflicts.map((c) => c.seat_key));
}

/**
 * Return the elements of `seats` that are NOT in `conflictKeys`.
 *
 * Call this to produce the trimmed seat list for a "continue without
 * conflicting seats" one-click action — the remaining non-conflicting
 * seats are passed back to `buildCheckoutPayload` for a fresh attempt.
 *
 * @param seats        Current cart seat keys (from the selection or payload).
 * @param conflictKeys Set of keys to exclude (typically from `conflictKeySet`).
 */
export function filterCartWithoutConflicts(
  seats: ReadonlyArray<string>,
  conflictKeys: ReadonlySet<string>,
): string[] {
  return seats.filter((k) => !conflictKeys.has(k));
}

/** One buyer_fields entry returned by the public feed session. */
export interface BuyerFieldConfig {
  key: 'email' | 'name' | 'phone';
  required: boolean;
  enabled: boolean;
}

/**
 * What the buyer has typed and ticked, kept by the widget for the life of the
 * page (memory only, never stored) so the cart's close button and the payment
 * screen's "Back" do not wipe the form. The form writes into it as the buyer
 * types and starts from it when it opens again.
 */
export interface BuyerDraft {
  email: string;
  name: string;
  phone: string;
  consent: boolean;
  marketing: boolean;
}

export function emptyBuyerDraft(): BuyerDraft {
  return { email: '', name: '', phone: '', consent: false, marketing: false };
}

/** Values captured in the buyer form. */
export interface BuyerFormValues {
  email: string;
  name: string;
  phone: string;
  /**
   * The buyer ticked the checkout consent box (P2). Only set when the session
   * asks for it; never stored anywhere.
   */
  consentAccepted?: boolean;
  /**
   * The buyer ticked the organizer's mailing box (spec 51-1). Only set when
   * the session offers it; never pre-ticked, never stored.
   */
  marketingAccepted?: boolean;
}

/** Per-field validation errors (undefined = no error). */
export interface BuyerFormErrors {
  email?: string;
  name?: string;
  phone?: string;
}

/** GA item for the checkout/start payload. */
export interface PublicGAItem {
  tier_id: string;
  quantity: number;
}

/** Shop item attached to a ticket checkout (spec 71 §6.1). */
export interface PublicShopItem {
  session_id: string;
  variant_id: string;
  qty: number;
}

/** Payload sent to POST /v1/public/feeds/{token}/checkout/start. */
export interface CheckoutStartPayload {
  session_id: string;
  holder_email: string;
  seats?: string[];
  /**
   * Spec 67 §4.4: the key of the hold the buyer took by clicking seats. With it
   * `seats` are NOT sent (422 checkout.hold_and_seats): the places come from the hold.
   */
  hold_token?: string;
  ga_items?: PublicGAItem[];
  shop_items?: PublicShopItem[];
  age_confirmed?: boolean;
  buyer?: {
    email: string;
    name?: string | null;
    phone?: string | null;
  };
  /**
   * The promo code the buyer applied in the cart sheet. Sent as typed (trimmed):
   * the backend matches it without regard to case. Omitted when none is applied.
   */
  promo_code?: string;
  /**
   * Page the hosted payment provider returns the buyer to.
   *
   * The widget sends `origin + pathname` (no query string, no hash) — the
   * backend validates its origin and appends `?checkout_token=<token>` to
   * build Stripe's success_url / cancel_url, which is exactly the parameter
   * `getCheckoutTokenFromSearch` reads on load.
   */
  return_url?: string;
  /**
   * Language the buyer's ticket e-mail and PDF are rendered in.
   *
   * The widget sends its currently active locale (the same value that drives
   * `getCheckoutI18n`). This is NOT the widget's UI language — that stays
   * entirely client-side; it only tells the backend which e-mail template to
   * render. The backend accepts the languages it ships templates for
   * (`cs`, `de`, `en`, `es`, `he`, `ru`) and silently ignores anything else,
   * so any locale tag is safe to send.
   */
  locale?: string;
  /**
   * The buyer's tick on the checkout consent box (P2), sent only when ticked.
   * A session whose `consent.required` is true refuses a body without it
   * (422 `checkout.consent_required`).
   */
  consent?: import('./consent.js').CheckoutConsentPayload;
  /**
   * The buyer's tick on the organizer's mailings (spec 51-1), sent only when
   * ticked. It may earn the organizer's reward code for this order.
   */
  marketing_consent?: import('./marketing.js').MarketingConsentPayload;
  /**
   * The sales link and utm labels that brought the buyer (spec 43), read from
   * the page address and kept for 7 days. Optional; the platform cleans it and
   * a missing or invalid object never fails the purchase. Not sent to
   * checkout/recover.
   */
  attribution?: import('./attribution.js').AttributionPayload;
  /**
   * What this widget can do beyond the redirect. `stripe_elements` says it can
   * pay inside its own page; a server that knows it may then answer with a
   * `payment` block instead of a hosted `redirect_url`. A widget that does not
   * send it always gets the hosted page (spec 65 §3.5).
   */
  capabilities?: string[];
  /**
   * Browser tracking context for server-side Meta CAPI / GA4. Present only
   * when the host page set `tracking-consent` to granted or denied.
   */
  buyer_context?: import('./buyerContext.js').BuyerContextPayload;
  /** The total the sheet showed, minor units: another price is 409 `checkout.price_changed`. */
  expected_total?: number;
}

/**
 * Payload of checkout/start with `prepare: true` (preload-payment="checkout"):
 * the order, the hold and the embedded Stripe session are created when the
 * order sheet opens, WITHOUT a buyer. No buyer, promo code, marketing tick or
 * consent may ride along (422 `checkout.prepare_unavailable`); the buyer comes
 * later through POST /v1/public/checkout/{token}/buyer.
 */
export interface CheckoutPreparePayload {
  session_id: string;
  seats?: string[];
  /** Spec 67 §4.4: the hold's key instead of `seats`. */
  hold_token?: string;
  ga_items?: PublicGAItem[];
  return_url?: string;
  locale?: string;
  attribution?: import('./attribution.js').AttributionPayload;
  /** Must contain `stripe_elements`. */
  capabilities: string[];
  buyer_context?: import('./buyerContext.js').BuyerContextPayload;
  /** The total the sheet showed, minor units: another price is 409 `checkout.price_changed`. */
  expected_total?: number;
  prepare: true;
}

/** Body of POST /v1/public/checkout/{token}/buyer (attach the buyer to a prepared checkout). */
export interface CheckoutBuyerPayload {
  buyer: {
    email: string;
    name?: string | null;
    phone?: string | null;
  };
  consent?: import('./consent.js').CheckoutConsentPayload;
  locale?: string;
}

/** 200 answer of POST /v1/public/checkout/{token}/buyer. */
export interface CheckoutBuyerResponse {
  checkout_token: string;
  status: 'pending';
  expires_at: string;
  payment_expires_at?: string;
}

/** Body and answer of PUT /v1/public/checkout/{token}/shop-items (spec 71 §6.1). */
export interface CheckoutShopItemsPayload {
  shop_items: PublicShopItem[];
  age_confirmed: boolean;
  lines_version: number;
}

export type CheckoutShopPricing = components['schemas']['PublicCheckoutShopPricing'];
export type CheckoutShopItemsResponse = components['schemas']['PublicCheckoutShopItemsResponse'];

/**
 * The block that lets the widget pay on its own page (spec 65 §3.4). Held in
 * memory only: `client_secret` is never logged, never put in storage and never
 * in a URL (§3.7).
 */
export interface PaymentBlock {
  provider: 'stripe';
  mode: 'elements';
  client_secret: string;
  publishable_key: string;
}

/**
 * Payload sent to POST /v1/public/feeds/{token}/checkout/quote: the same lines
 * as checkout/start, the optional promo code, and no buyer details.
 */
export interface CheckoutQuotePayload {
  session_id: string;
  seats?: string[];
  hold_token?: string;
  checkout_token?: string;
  ga_items?: PublicGAItem[];
  shop_items?: PublicShopItem[];
  age_confirmed?: boolean;
  promo_code?: string;
  /** The mailing tick (spec 51-1); ticked, it may earn the organizer's reward code. */
  marketing_consent?: import('./marketing.js').MarketingConsentPayload;
  /**
   * AddToCart for server-side Meta / GA4 (lib/addToCart.ts): sent only with
   * a `buyer_context` whose `tracking_consent` is true.
   */
  buyer_context?: import('./buyerContext.js').BuyerContextPayload;
  /** This cart's id, the AddToCart dedup key ([A-Za-z0-9_-], at most 64). */
  add_to_cart_id?: string;
  /** Distinct seats toggled in this cart plus the GA tickets in it (0..1000). */
  seats_considered?: number;
  /** Which funnel event the tracked quote is: absent or add_to_cart, or initiate_checkout (spec 68). */
  cart_event?: 'add_to_cart' | 'initiate_checkout';
}

/**
 * Response from POST /v1/public/feeds/{token}/checkout/quote.
 *
 * The amounts are in minor units and come from the platform: the sheet shows
 * them as they are and does no price arithmetic on them.
 */
export interface CheckoutQuoteResponse {
  checkout_token?: string;
  lines_version?: number;
  shop?: CheckoutShopPricing;
  pricing: {
    subtotal: number;
    discount: number;
    platform_fee: number;
    total: number;
    currency: string;
  };
  /** True when a promo_code was sent and its discount is in `pricing`. */
  promo_applied?: boolean;
  /** True when the discount in `pricing` is the reward for the mailing tick. */
  marketing_discount_applied?: boolean;
}

/** Response from POST /v1/public/feeds/{token}/checkout/start. */
export interface CheckoutStartResponse {
  shop?: components['schemas']['PublicCheckoutStartShopPricing'];
  checkout_session: Record<string, unknown>;
  /**
   * Absolute URL of the hosted payment page to send the buyer to.
   *
   * For a zero-total order this is the return URL already carrying
   * `?checkout_token=…`, and it is an empty string when no return URL is
   * configured — in that case the widget must NOT navigate and should show
   * the order status for `checkout_token` instead.
   */
  redirect_url: string;
  checkout_token: string;
  expires_at: string;
  /**
   * Present when the platform wants the widget to pay on its own page. Absent
   * means "redirect_url" is the way, as before.
   */
  payment?: PaymentBlock;
  /** The moment the payment form stops taking money (the hold ends a grace later). */
  payment_expires_at?: string;
  /** True on the answer to a `prepare: true` start (no buyer yet). */
  prepared?: boolean;
  /** What the order costs, in minor units, as the payment screen's summary shows it. */
  pricing?: {
    subtotal?: number;
    discount?: number;
    platform_fee?: number;
    total: number;
    currency: string;
  };
}

/** A single cart item in the anonymous order-status response. */
export interface CheckoutStatusItem {
  type: 'seat' | 'general_admission';
  seat_key?: string | null;
  sector?: string | null;
  row?: string | null;
  number?: string | null;
  unit_price?: number | null;
  quantity?: number | null;
}

/** A single issued ticket in the order-status response (status=paid). */
export interface CheckoutStatusTicketItem {
  ticket_id: string;
  sector?: string | null;
  row?: string | null;
  number?: string | null;
  human_code?: string | null;
  pdf_url?: string | null;
}

/**
 * Public-facing order status as the widget handles it. The platform also
 * answers needs_help and refunded; getCheckoutStatus folds those into pending
 * and failed. cancelled (the buyer cancelled through POST .../cancel, or an
 * operator did) is final and shows the closed-order screen. date_cancelled is
 * a needs_help order paid after its date was cancelled: final, no tickets, the
 * organizer decides about the money.
 */
export type CheckoutPublicStatus = 'pending' | 'paid' | 'expired' | 'failed' | 'cancelled' | 'date_cancelled';

/** Response from GET /v1/public/checkout/{token}. */
export interface CheckoutStatusResponse {
  status: CheckoutPublicStatus;
  checkout_token: string;
  checkout_session_id: string;
  /** What became of a payment that came late; organizer_decides makes status date_cancelled. */
  late_payment?: string | null;
  /**
   * The order number the ticket e-mail and the PDF print (orders.system_id).
   * Present once the order exists; the success screen shows it.
   */
  order_number?: number | null;
  expires_at?: string | null;
  /**
   * When the payment form stops taking money. `expires_at` is the HOLD, a grace
   * later: the payment screen's clock counts down to this one.
   */
  payment_expires_at?: string | null;
  subtotal?: number | null;
  discount?: number | null;
  platform_fee?: number | null;
  provider_fee?: number | null;
  tax?: number | null;
  total?: number | null;
  currency?: string | null;
  /**
   * Hosted payment page for a still-pending order whose payment window is
   * still open — lets the buyer resume an abandoned payment. Omitted once the
   * order is paid, expired or failed.
   */
  payment_url?: string | null;
  /**
   * The embedded-payment block, re-supplied by `?include=payment` while the
   * order is pending and its hold is alive; absent otherwise (spec 65 §3.7).
   */
  payment?: PaymentBlock | null;
  items: CheckoutStatusItem[];
  tickets: CheckoutStatusTicketItem[];
  /** What the order is for; absent when the session is gone or on an older platform. */
  event?: { event_id: string; session_id: string; name: string } | null;
  /** The mailing subscription the thank-you page may offer; null or absent when none. */
  marketing_offer?: { org_name: string; text_version: string } | null;
  /** Masked buyer address (a•••@gmail.com) the ticket letter is queued for or was sent to; null or absent: say nothing about a letter. */
  tickets_email?: string | null;
  /** Set by getCheckoutStatus when the platform answered needs_help (status itself reads pending). */
  under_review?: boolean;
}

/** Response from POST /v1/public/checkout/{token}/recover. */
export interface CheckoutRecoverResponse {
  checkout_session: Record<string, unknown>;
  checkout_token: string;
  expires_at: string;
}

// ─── Email typo detection ─────────────────────────────────────────────────────

/**
 * Well-known email provider domains used for typo detection.
 * Ordered by approximate global + regional popularity so the closest
 * match is more likely to be picked first in case of ties.
 */
const KNOWN_DOMAINS: ReadonlyArray<string> = [
  'gmail.com',
  'outlook.com',
  'hotmail.com',
  'yahoo.com',
  'icloud.com',
  'live.com',
  'msn.com',
  'proton.me',
  'protonmail.com',
  // Yandex
  'yandex.ru',
  'yandex.com',
  'ya.ru',
  // Czech
  'seznam.cz',
  'email.cz',
  'centrum.cz',
  // Russian
  'mail.ru',
  'bk.ru',
  'inbox.ru',
  'list.ru',
  // Other
  'me.com',
  'aol.com',
  'gmx.com',
  'web.de',
  'zoho.com',
];

/** Maximum edit distance at which a domain is considered a typo. */
const MAX_TYPO_DISTANCE = 2;

/**
 * Compute Levenshtein edit distance between two strings.
 * Uses the classic DP approach, O(mn) time, O(min(m,n)) space.
 */
export function editDistance(a: string, b: string): number {
  if (a === b) return 0;
  if (a.length === 0) return b.length;
  if (b.length === 0) return a.length;

  // Keep only two rows to minimize allocation.
  let rowA = Array.from({ length: b.length + 1 }, (_, i) => i);
  let rowB = new Array<number>(b.length + 1);

  for (let i = 1; i <= a.length; i++) {
    rowB[0] = i;
    for (let j = 1; j <= b.length; j++) {
      const cost = a[i - 1] === b[j - 1] ? 0 : 1;
      rowB[j] = Math.min(
        rowB[j - 1] + 1,        // insertion
        rowA[j] + 1,            // deletion
        rowA[j - 1] + cost,     // substitution
      );
    }
    // Swap rows.
    const tmp = rowA;
    rowA = rowB;
    rowB = tmp;
  }

  return rowA[b.length];
}

/**
 * Parse an email string into its local and domain parts.
 * Returns null when the input has no "@" or the domain is empty.
 */
function splitEmail(email: string): { local: string; domain: string } | null {
  const at = email.lastIndexOf('@');
  if (at < 0) return null;
  const local = email.slice(0, at);
  const domain = email.slice(at + 1).toLowerCase();
  if (!domain) return null;
  return { local, domain };
}

/**
 * Suggest a corrected email address when the domain looks like a typo.
 *
 * Returns the suggested full email string (e.g. "user@gmail.com") when a
 * known domain is within edit distance ≤ 2, or `null` when the email looks
 * correct (domain is already known) or when no close match exists.
 *
 * Examples:
 *   "alice@gmial.com"   → "alice@gmail.com"   (transposition)
 *   "bob@gmal.com"      → "bob@gmail.com"      (deletion)
 *   "eve@outlok.com"    → "eve@outlook.com"    (deletion)
 *   "me@yandex.ru"      → null                 (already correct)
 *   "x@zzz.xyz"         → null                 (unknown, no near match)
 */
export function suggestEmailFix(email: string): string | null {
  const parsed = splitEmail(email.trim());
  if (!parsed) return null;

  const { local, domain } = parsed;

  // Already a known domain — no suggestion needed.
  if (KNOWN_DOMAINS.includes(domain)) return null;

  let bestDomain: string | null = null;
  let bestDist = Infinity;

  for (const known of KNOWN_DOMAINS) {
    const d = editDistance(domain, known);
    if (d < bestDist) {
      bestDist = d;
      bestDomain = known;
    }
  }

  if (bestDist <= MAX_TYPO_DISTANCE && bestDomain !== null) {
    return `${local}@${bestDomain}`;
  }

  return null;
}

// ─── Email format validation ─────────────────────────────────────────────────

/** One domain label: letters (any script), digits and inner hyphens. */
const DOMAIN_LABEL = /^[\p{L}\p{N}](?:[\p{L}\p{N}-]{0,61}[\p{L}\p{N}])?$/u;
/** The top-level domain: letters only (two or more), or an IDN one as xn--. */
const TLD = /^(?:\p{L}{2,}|xn--[a-z0-9-]+)$/iu;
/** Characters an address never carries: spaces, brackets, quotes, separators. */
const FORBIDDEN = /[\s<>()[\]\\,;:"]/u;

/**
 * E-mail format check — no DNS lookups. Mirrors the backend's rules
 * (internal/platform/emailaddr) so the buyer fixes a typo on the form instead
 * of after the seats were held (F-BR-03): one "@", a local part of up to 64
 * characters, no spaces, a domain of dot-separated labels and a top-level
 * domain of letters only ("comRUN1109-FC" is refused). Surrounding spaces
 * are ignored; the checkout sends the trimmed address.
 */
export function isValidEmail(email: string): boolean {
  const trimmed = email.trim();
  if (!trimmed || trimmed.length > 254 || FORBIDDEN.test(trimmed)) return false;
  const at = trimmed.lastIndexOf('@');
  if (at < 1 || at > 64) return false; // at least one char before @
  if (trimmed.indexOf('@') !== at) return false; // exactly one @
  const local = trimmed.slice(0, at);
  if (local.startsWith('.') || local.endsWith('.') || local.includes('..')) return false;
  const labels = trimmed.slice(at + 1).split('.');
  if (labels.length < 2) return false; // must have a dot
  if (!labels.every((l) => DOMAIN_LABEL.test(l))) return false;
  return TLD.test(labels[labels.length - 1] ?? '');
}

// ─── Buyer form validation ───────────────────────────────────────────────────

/**
 * Validate a buyer form against the session's `buyer_fields` config.
 *
 * Each field is validated only if it is both `enabled` AND `required`.
 * Returns an object with per-field error messages in the specified locale,
 * or an empty object when the form is valid.
 */
export function validateBuyerForm(
  values: BuyerFormValues,
  buyerFields: BuyerFieldConfig[],
  locale: CheckoutLocale = 'en',
): BuyerFormErrors {
  const t = CHECKOUT_I18N[locale] ?? CHECKOUT_I18N.en;
  const errors: BuyerFormErrors = {};
  const fieldMap = new Map(buyerFields.map((f) => [f.key, f]));

  // Email is always validated (it is mandatory for every checkout).
  const emailField = fieldMap.get('email');
  const emailEnabled = emailField?.enabled !== false; // treat absent as enabled
  if (emailEnabled) {
    if (!values.email.trim()) {
      errors.email = t.email_required;
    } else if (!isValidEmail(values.email)) {
      errors.email = t.email_invalid;
    }
  }

  // Name — validate only when the field is enabled AND required.
  const nameField = fieldMap.get('name');
  if (nameField?.enabled && nameField.required && !values.name.trim()) {
    errors.name = t.name_required;
  }

  // Phone — validate only when the field is enabled AND required.
  const phoneField = fieldMap.get('phone');
  if (phoneField?.enabled && phoneField.required && !values.phone.trim()) {
    errors.phone = t.phone_required;
  }

  return errors;
}

/**
 * Return true when the form has no validation errors.
 */
export function isBuyerFormValid(errors: BuyerFormErrors): boolean {
  return !errors.email && !errors.name && !errors.phone;
}

// ─── Checkout payload builder ─────────────────────────────────────────────────

/**
 * Build the `POST checkout/start` payload from the form values + cart contents.
 */
export function buildCheckoutPayload(
  sessionId: string,
  values: BuyerFormValues,
  seats: string[],
  gaItems: PublicGAItem[],
  buyerFields: BuyerFieldConfig[],
  promoCode?: string | null,
): CheckoutStartPayload {
  const fieldMap = new Map(buyerFields.map((f) => [f.key, f]));

  const nameField = fieldMap.get('name');
  const phoneField = fieldMap.get('phone');

  const buyer: CheckoutStartPayload['buyer'] = {
    email: values.email.trim(),
    name: nameField?.enabled ? (values.name.trim() || null) : null,
    phone: phoneField?.enabled ? (values.phone.trim() || null) : null,
  };

  const payload: CheckoutStartPayload = {
    session_id: sessionId,
    holder_email: values.email.trim(),
    buyer,
  };

  if (seats.length > 0) payload.seats = seats;
  if (gaItems.length > 0) payload.ga_items = gaItems;
  const promo = (promoCode ?? '').trim();
  if (promo) payload.promo_code = promo;

  return payload;
}

/**
 * Build the body of `POST checkout/{token}/buyer` from the sheet's values: the
 * same buyer object as checkout/start, plus the ticked consent and the locale.
 */
export function buildBuyerPayload(
  values: BuyerFormValues,
  buyerFields: BuyerFieldConfig[],
  extra: { consent?: import('./consent.js').CheckoutConsentPayload; locale?: string } = {},
): CheckoutBuyerPayload {
  const start = buildCheckoutPayload('', values, [], [], buyerFields);
  const payload: CheckoutBuyerPayload = { buyer: start.buyer! };
  if (extra.consent) payload.consent = extra.consent;
  if (extra.locale) payload.locale = extra.locale;
  return payload;
}

/** Build the `POST checkout/quote` payload for the cart the buyer sees. */
export function buildQuotePayload(
  sessionId: string,
  seats: string[],
  gaItems: PublicGAItem[],
  promoCode?: string | null,
): CheckoutQuotePayload {
  const payload: CheckoutQuotePayload = { session_id: sessionId };
  if (seats.length > 0) payload.seats = seats;
  if (gaItems.length > 0) payload.ga_items = gaItems;
  const promo = (promoCode ?? '').trim();
  if (promo) payload.promo_code = promo;
  return payload;
}

// ─── Price formatting ─────────────────────────────────────────────────────────

/**
 * Format an integer amount (smallest currency unit) as a human-readable price.
 *
 * Assumes 2 decimal places for all supported currencies (kopecks, cents, etc.).
 * A whole amount has no decimals ("€10"), an amount with a fraction has two
 * ("€10.10", "€0.10"). Falls back to a plain integer string when the currency
 * is unknown/empty. `locale` is optional; undefined uses the host locale.
 */
export function formatPrice(amountSmallest: number, currency: string, locale?: string): string {
  if (!currency) return String(amountSmallest);
  const digits = amountSmallest % 100 === 0 ? 0 : 2;
  try {
    return new Intl.NumberFormat(locale, {
      style: 'currency',
      currency: currency.toUpperCase(),
      minimumFractionDigits: digits,
      maximumFractionDigits: 2,
    }).format(amountSmallest / 100);
  } catch {
    return `${(amountSmallest / 100).toFixed(digits)} ${currency.toUpperCase()}`;
  }
}

// ─── Order status helpers ─────────────────────────────────────────────────────

/**
 * Determine whether the checkout status can be polled until it resolves.
 *
 * `pending` is a transient state (payment processing); all others are terminal.
 */
export function isCheckoutPending(status: CheckoutPublicStatus): boolean {
  return status === 'pending';
}

/**
 * Return true when the expired checkout can be recovered (WID-0c).
 * Only `expired` sessions may be recovered; `failed`/`paid` are terminal.
 */
export function isCheckoutRecoverable(status: CheckoutPublicStatus): boolean {
  return status === 'expired';
}

// ─── Internationalization ─────────────────────────────────────────────────────

/**
 * Single source of truth for the widget's supported locales.
 *
 * These are exactly the locales with complete translations in
 * `CHECKOUT_I18N` below (spec set: en / ru / cs / he, with `he` RTL).
 * `utils.ts` re-exports this set for host-attribute parsing; do not add a
 * locale here without adding its translation table.
 */
export const SUPPORTED_LOCALES = ['en', 'ru', 'cs', 'he', 'es'] as const;
export type SupportedLocale = (typeof SUPPORTED_LOCALES)[number];

export type CheckoutLocale = SupportedLocale;

export interface CheckoutI18nStrings {
  // Buyer form
  email_label: string;
  email_placeholder: string;
  email_required: string;
  email_invalid: string;
  /** Template string; replace {suggestion} with the suggested email. */
  email_suggestion: string;
  name_label: string;
  name_placeholder: string;
  name_required: string;
  /** Added after the label of a buyer field that is not required. */
  optional_label: string;
  phone_label: string;
  phone_placeholder: string;
  phone_required: string;
  submit_label: string;
  // Order status
  status_paid: string;
  status_expired: string;
  status_failed: string;
  status_pending: string;
  order_ref_label: string;
  seats_heading: string;
  ticket_heading: string;
  human_code_label: string;
  send_again: string;
  /** Leaves a finished order's success panel and shows the picker again. */
  buy_more: string;
  retry_label: string;
  recover_label: string;
  /** CTA label sending a buyer back to the unfinished hosted payment page. */
  continue_to_payment: string;
  /** Pending order seen after Back, a restored tab or a return without payment: title (no spinner). */
  unpaid_title: string;
  /** Line under that title. */
  unpaid_note: string;
  /** Link back to the open payment page of that order. */
  unpaid_continue: string;
  /** The same view when the order has no payment page to go back to. */
  unpaid_note_ended: string;
  /** Cancels the unpaid order and shows the picker again. */
  unpaid_choose_seats: string;
  /** The expired order's seats are not held any more: shown when recovery is refused. */
  recover_seats_gone: string;
  /** Button to the picker after a refused recovery of numbered seats. */
  recover_choose_again: string;
  /** The same button when the refused order is not known to have numbered seats. */
  recover_choose_tickets: string;
  /** The cancel was refused (409): the payment page of this order is still open. */
  unpaid_payment_open: string;
  /** Label on the date chip of a cancelled session. */
  session_cancelled: string;
  /** Notice shown instead of the picker when the selected date was cancelled. */
  session_cancelled_notice: string;
  download_pdf: string;
  // Generic
  loading: string;
  error_generic: string;
  error_load_event: string;
  error_checkout: string;
  error_order_status: string;
  error_recovery: string;
  // Seat conflict (WID-R2)
  /** Inline notice shown when checkout/start or recover returns 409 seat conflict. */
  conflict_notice: string;
  /** CTA label for the one-click "continue without unavailable seats" action. */
  continue_without_conflicts: string;
  // Cart / MiniCart (WID-S1)
  /** Cart sheet title when reviewing items. */
  cart_title: string;
  /** Cart sheet title when buyer details form is shown. */
  cart_details_title: string;
  /** Shown when the cart has no items. */
  cart_empty: string;
  /** Total row label in the cart summary. */
  cart_total_label: string;
  cart_fee_label: string;
  /** Sub-line of the first-screen cart bar: the total already holds the service fee. */
  cart_fee_included: string;
  legend_fee_note: string;
  /** Back button label inside the cart sheet (goes back to item list). */
  cart_back: string;
  /** Warning suffix shown on the countdown when hold is under 2 min. */
  expires_warn: string;
  /** Singular ticket label in MiniCart bar (e.g. "1 ticket"). */
  ticket_singular: string;
  /** Plural ticket label in MiniCart bar (e.g. "3 tickets"). */
  ticket_plural: string;
  /** "Few" plural form for 3-form pluralization (e.g. Russian "2 билета", Czech "3 vstupenky"). Falls back to ticket_plural when absent. */
  ticket_few?: string;
  /** Full-screen message shown while the widget redirects to the payment page. */
  redirecting_to_payment: string;
  /** Countdown suffix (e.g. "9:05 remaining"). */
  remaining: string;
  // Seat map (PR2-22)
  /** Shown while the seat map SVG schema is loading. */
  seatmap_loading: string;
  /** Default error message when the seat map schema fails to load. */
  seatmap_error_load: string;
  /** Accessible label for the interactive seat map container. */
  seatmap_aria_label: string;
  /** Accessible label for the seat map toolbar (fit/reset buttons). */
  seatmap_controls_label: string;
  /** Tooltip title for the "fit map" button. */
  seatmap_fit_title: string;
  /** Accessible label for the "fit map" button. */
  seatmap_fit_aria: string;
  /** Tooltip title for the "reset view" button. */
  seatmap_reset_title: string;
  /** Accessible label for the "reset view" button. */
  seatmap_reset_aria: string;
  /** Seat map toolbar: "expand to full screen" button text. */
  seatmap_expand: string;
  /** Accessible label of the expand button. */
  seatmap_expand_aria: string;
  /** Seat map toolbar: "close full screen" button text. */
  seatmap_close: string;
  /** Accessible label of the close button. */
  seatmap_close_aria: string;
  /** Seat map toolbar: "rotate plan 90 degrees" button text. */
  seatmap_rotate: string;
  /** Accessible label of the rotate button. */
  seatmap_rotate_aria: string;
  /** Accessible name of the expanded (full screen) seat map dialog. */
  seatmap_dialog_label: string;
  /** Seat card: the word before a sector name. */
  seatcard_sector: string;
  /** Seat card: the word before a row name. */
  seatcard_row: string;
  /** Seat card: the word before a seat number. */
  seatcard_seat: string;
  /** Seat card state line: the seat is sold. */
  seatcard_sold: string;
  /** Seat card state line: another buyer holds the seat. */
  seatcard_held: string;
  /** Seat card state line: the seat is not on sale. */
  seatcard_unavailable: string;
  /** Seat card state line: the buyer has chosen the seat. */
  seatcard_selected: string;
  /** Hint above the plan when every seated category is free. */
  seat_hint_free: string;
  /** Hint above the plan when seated categories cost money. */
  seat_hint_paid: string;
  /** Price label of a free seated category. */
  seat_hint_free_label: string;
}

/** Interpolate {key} placeholders in an i18n string. */
export function interpolate(template: string, vars: Record<string, string>): string {
  return template.replace(/\{(\w+)\}/g, (_, k) => vars[k] ?? `{${k}}`);
}

export const CHECKOUT_I18N: Record<CheckoutLocale, CheckoutI18nStrings> = {
  en: {
    email_label: 'Email',
    email_placeholder: 'your@email.com',
    email_required: 'Email address is required',
    email_invalid: 'Please enter a valid email address',
    email_suggestion: 'Did you mean {suggestion}?',
    name_label: 'First and last name',
    name_placeholder: 'Jane Smith',
    name_required: 'First and last name is required',
    optional_label: '(optional)',
    phone_label: 'Phone',
    phone_placeholder: '+1 555 000 0000',
    phone_required: 'Phone number is required',
    submit_label: 'Continue to payment',
    status_paid: 'Payment successful!',
    status_expired: 'Your reservation has expired',
    status_failed: 'Payment failed',
    status_pending: 'Processing your order…',
    order_ref_label: 'Order',
    seats_heading: 'Your seats',
    ticket_heading: 'Your tickets',
    human_code_label: 'Code',
    send_again: 'Resend tickets',
    buy_more: 'Buy more tickets',
    retry_label: 'Try again',
    recover_label: 'Reclaim seats',
    continue_to_payment: 'Continue to payment',
    unpaid_title: 'Your order is not paid yet',
    unpaid_note: 'You can continue the payment, or cancel the order and choose again.',
    unpaid_note_ended: 'If you have paid, wait for the confirmation. If not, choose the tickets again.',
    unpaid_continue: 'Continue payment',
    unpaid_choose_seats: 'Cancel and choose seats',
    recover_seats_gone: 'Your seats are not held any more. Choose the seats again.',
    recover_choose_again: 'Choose seats again',
    recover_choose_tickets: 'Choose tickets again',
    unpaid_payment_open: 'The payment page of this order is still open. Finish the payment there, or wait until it closes and try again.',
    session_cancelled: 'Cancelled',
    session_cancelled_notice: 'This date has been cancelled.',
    download_pdf: 'Download PDF',
    loading: 'Loading…',
    error_generic: 'Something went wrong. Please try again.',
    error_load_event: 'Failed to load event.',
    error_checkout: 'Checkout failed. Please try again.',
    error_order_status: 'Failed to load order status.',
    error_recovery: 'Recovery failed. Please try again.',
    conflict_notice: 'Some seats in your cart are no longer available.',
    continue_without_conflicts: 'Continue without unavailable seats',
    cart_title: 'Your cart',
    cart_details_title: 'Your details',
    cart_empty: 'Your cart is empty.',
    cart_total_label: 'Total',
    cart_fee_label: 'Service fee',
    cart_fee_included: 'incl. service fee {fee}',
    legend_fee_note: '+ service fee {pct}%',
    cart_back: 'Back',
    expires_warn: 'your seats expire soon!',
    ticket_singular: 'ticket',
    ticket_plural: 'tickets',
    redirecting_to_payment: 'Redirecting to payment…',
    remaining: 'remaining',
    seatmap_loading: 'Loading seat map…',
    seatmap_error_load: 'Failed to load seat map',
    seatmap_aria_label: 'Interactive seat map',
    seatmap_controls_label: 'Seat map controls',
    seatmap_fit_title: 'Fit map to screen',
    seatmap_fit_aria: 'Fit seat map to screen',
    seatmap_reset_title: 'Reset view',
    seatmap_reset_aria: 'Reset seat map view',
    seatmap_expand: 'Expand',
    seatmap_expand_aria: 'Expand the seat map to full screen',
    seatmap_close: 'Close',
    seatmap_close_aria: 'Close the full screen seat map',
    seatmap_rotate: 'Rotate plan',
    seatmap_rotate_aria: 'Rotate the seat map by 90 degrees',
    seatmap_dialog_label: 'Seat map, full screen',
    seatcard_sector: 'Sector',
    seatcard_row: 'Row',
    seatcard_seat: 'Seat',
    seatcard_sold: 'Sold',
    seatcard_held: 'Held by another buyer',
    seatcard_unavailable: 'Not on sale',
    seatcard_selected: 'Selected',
    seat_hint_free: 'Free entry ticket: choose a seat on the seating plan.',
    seat_hint_paid: 'Choose your seats on the seating plan.',
    seat_hint_free_label: 'Free',
  },
  ru: {
    email_label: 'Email',
    email_placeholder: 'ваш@email.ru',
    email_required: 'Введите адрес электронной почты',
    email_invalid: 'Введите корректный адрес электронной почты',
    email_suggestion: 'Вы имели в виду {suggestion}?',
    name_label: 'Имя и фамилия',
    name_placeholder: 'Иван Иванов',
    name_required: 'Введите имя и фамилию',
    optional_label: '(необязательно)',
    phone_label: 'Телефон',
    phone_placeholder: '+7 999 000 0000',
    phone_required: 'Введите номер телефона',
    submit_label: 'Перейти к оплате',
    status_paid: 'Оплата прошла успешно!',
    status_expired: 'Срок бронирования истёк',
    status_failed: 'Ошибка оплаты',
    status_pending: 'Обрабатываем ваш заказ…',
    order_ref_label: 'Заказ',
    seats_heading: 'Ваши места',
    ticket_heading: 'Ваши билеты',
    human_code_label: 'Код',
    send_again: 'Отправить билеты повторно',
    buy_more: 'Купить ещё билеты',
    retry_label: 'Попробовать снова',
    recover_label: 'Восстановить бронирование',
    continue_to_payment: 'Перейти к оплате',
    unpaid_title: 'Заказ ещё не оплачен',
    unpaid_note: 'Можно продолжить оплату или отменить заказ и выбрать заново.',
    unpaid_note_ended: 'Если вы оплатили заказ, дождитесь подтверждения. Если нет, выберите билеты ещё раз.',
    unpaid_continue: 'Продолжить оплату',
    unpaid_choose_seats: 'Отменить и выбрать места',
    recover_seats_gone: 'Ваши места больше не забронированы. Выберите места ещё раз.',
    recover_choose_again: 'Выбрать места снова',
    recover_choose_tickets: 'Выбрать билеты снова',
    unpaid_payment_open: 'Страница оплаты этого заказа ещё открыта. Завершите оплату там или дождитесь, пока она закроется, и попробуйте снова.',
    session_cancelled: 'Отменено',
    session_cancelled_notice: 'Эта дата отменена.',
    download_pdf: 'Скачать PDF',
    loading: 'Загрузка…',
    error_generic: 'Произошла ошибка. Пожалуйста, попробуйте ещё раз.',
    error_load_event: 'Не удалось загрузить событие.',
    error_checkout: 'Не удалось перейти к оплате. Попробуйте ещё раз.',
    error_order_status: 'Не удалось загрузить статус заказа.',
    error_recovery: 'Не удалось восстановить бронирование. Попробуйте ещё раз.',
    conflict_notice: 'Некоторые места в вашей корзине больше недоступны.',
    continue_without_conflicts: 'Продолжить без недоступных мест',
    cart_title: 'Ваша корзина',
    cart_details_title: 'Ваши данные',
    cart_empty: 'Ваша корзина пуста.',
    cart_total_label: 'Итого',
    cart_fee_label: 'Сервисный сбор',
    cart_fee_included: 'включая сервисный сбор {fee}',
    legend_fee_note: '+ сервисный сбор {pct}%',
    cart_back: 'Назад',
    expires_warn: 'ваши места скоро истекут!',
    ticket_singular: 'билет',
    ticket_few: 'билета',
    ticket_plural: 'билетов',
    redirecting_to_payment: 'Переход к оплате…',
    remaining: 'осталось',
    seatmap_loading: 'Загрузка схемы зала…',
    seatmap_error_load: 'Не удалось загрузить схему зала',
    seatmap_aria_label: 'Интерактивная схема зала',
    seatmap_controls_label: 'Управление схемой зала',
    seatmap_fit_title: 'Вписать в экран',
    seatmap_fit_aria: 'Вписать схему зала в экран',
    seatmap_reset_title: 'Сбросить вид',
    seatmap_reset_aria: 'Сбросить вид схемы зала',
    seatmap_expand: 'Развернуть',
    seatmap_expand_aria: 'Развернуть схему зала на весь экран',
    seatmap_close: 'Закрыть',
    seatmap_close_aria: 'Закрыть схему зала на весь экран',
    seatmap_rotate: 'Повернуть схему',
    seatmap_rotate_aria: 'Повернуть схему зала на 90 градусов',
    seatmap_dialog_label: 'Схема зала на весь экран',
    seatcard_sector: 'Сектор',
    seatcard_row: 'Ряд',
    seatcard_seat: 'Место',
    seatcard_sold: 'Продано',
    seatcard_held: 'В брони у другого покупателя',
    seatcard_unavailable: 'Не в продаже',
    seatcard_selected: 'Выбрано',
    seat_hint_free: 'Бесплатный входной билет: выберите место на схеме.',
    seat_hint_paid: 'Выберите места на схеме.',
    seat_hint_free_label: 'Бесплатно',
  },
  cs: {
    email_label: 'E-mail',
    email_placeholder: 'váš@email.cz',
    email_required: 'Zadejte e-mailovou adresu',
    email_invalid: 'Zadejte platnou e-mailovou adresu',
    email_suggestion: 'Mysleli jste {suggestion}?',
    name_label: 'Jméno a příjmení',
    name_placeholder: 'Jan Novák',
    name_required: 'Zadejte jméno a příjmení',
    optional_label: '(nepovinné)',
    phone_label: 'Telefon',
    phone_placeholder: '+420 777 000 000',
    phone_required: 'Zadejte telefonní číslo',
    submit_label: 'Pokračovat k platbě',
    status_paid: 'Platba proběhla úspěšně!',
    status_expired: 'Rezervace vypršela',
    status_failed: 'Platba se nezdařila',
    status_pending: 'Zpracováváme vaši objednávku…',
    order_ref_label: 'Objednávka',
    seats_heading: 'Vaše místa',
    ticket_heading: 'Vaše vstupenky',
    human_code_label: 'Kód',
    send_again: 'Odeslat vstupenky znovu',
    buy_more: 'Koupit další vstupenky',
    retry_label: 'Zkusit znovu',
    recover_label: 'Obnovit rezervaci',
    continue_to_payment: 'Pokračovat k platbě',
    unpaid_title: 'Objednávka zatím není zaplacena',
    unpaid_note: 'Můžete pokračovat v platbě, nebo objednávku zrušit a vybrat znovu.',
    unpaid_note_ended: 'Pokud jste zaplatili, počkejte na potvrzení. Pokud ne, vyberte si vstupenky znovu.',
    unpaid_continue: 'Pokračovat v platbě',
    unpaid_choose_seats: 'Zrušit a vybrat místa',
    recover_seats_gone: 'Vaše místa už nejsou rezervována. Vyberte si místa znovu.',
    recover_choose_again: 'Vybrat místa znovu',
    recover_choose_tickets: 'Vybrat vstupenky znovu',
    unpaid_payment_open: 'Platební stránka této objednávky je stále otevřená. Dokončete platbu tam, nebo počkejte, až se zavře, a zkuste to znovu.',
    session_cancelled: 'Zrušeno',
    session_cancelled_notice: 'Tento termín byl zrušen.',
    download_pdf: 'Stáhnout PDF',
    loading: 'Načítání…',
    error_generic: 'Něco se pokazilo. Zkuste to prosím znovu.',
    error_load_event: 'Nepodařilo se načíst událost.',
    error_checkout: 'Platbu se nepodařilo zahájit. Zkuste to prosím znovu.',
    error_order_status: 'Nepodařilo se načíst stav objednávky.',
    error_recovery: 'Rezervaci se nepodařilo obnovit. Zkuste to prosím znovu.',
    conflict_notice: 'Některá místa ve vašem košíku již nejsou dostupná.',
    continue_without_conflicts: 'Pokračovat bez nedostupných míst',
    cart_title: 'Váš košík',
    cart_details_title: 'Vaše údaje',
    cart_empty: 'Váš košík je prázdný.',
    cart_total_label: 'Celkem',
    cart_fee_label: 'Servisní poplatek',
    cart_fee_included: 'včetně servisního poplatku {fee}',
    legend_fee_note: '+ servisní poplatek {pct} %',
    cart_back: 'Zpět',
    expires_warn: 'vaše místa brzy vyprší!',
    ticket_singular: 'vstupenka',
    ticket_few: 'vstupenky',
    ticket_plural: 'vstupenek',
    redirecting_to_payment: 'Přesměrování na platbu…',
    remaining: 'zbývá',
    seatmap_loading: 'Načítání mapy sedadel…',
    seatmap_error_load: 'Nepodařilo se načíst mapu sedadel',
    seatmap_aria_label: 'Interaktivní mapa sedadel',
    seatmap_controls_label: 'Ovládání mapy sedadel',
    seatmap_fit_title: 'Přizpůsobit obrazovce',
    seatmap_fit_aria: 'Přizpůsobit mapu sedadel obrazovce',
    seatmap_reset_title: 'Obnovit zobrazení',
    seatmap_reset_aria: 'Obnovit zobrazení mapy sedadel',
    seatmap_expand: 'Zvětšit',
    seatmap_expand_aria: 'Zvětšit mapu sedadel na celou obrazovku',
    seatmap_close: 'Zavřít',
    seatmap_close_aria: 'Zavřít mapu sedadel na celou obrazovku',
    seatmap_rotate: 'Otočit plán',
    seatmap_rotate_aria: 'Otočit mapu sedadel o 90 stupňů',
    seatmap_dialog_label: 'Mapa sedadel na celou obrazovku',
    seatcard_sector: 'Sektor',
    seatcard_row: 'Řada',
    seatcard_seat: 'Sedadlo',
    seatcard_sold: 'Prodáno',
    seatcard_held: 'Drží jiný kupující',
    seatcard_unavailable: 'Není v prodeji',
    seatcard_selected: 'Vybráno',
    seat_hint_free: 'Vstupenka zdarma: vyberte místo ve schématu.',
    seat_hint_paid: 'Vyberte místa ve schématu.',
    seat_hint_free_label: 'Zdarma',
  },
  he: {
    email_label: 'דוא"ל',
    email_placeholder: 'your@email.com',
    email_required: 'נדרשת כתובת דוא"ל',
    email_invalid: 'נא להזין כתובת דוא"ל תקינה',
    email_suggestion: 'האם התכוונת ל-{suggestion}?',
    name_label: 'שם פרטי ושם משפחה',
    name_placeholder: 'ישראל ישראלי',
    name_required: 'יש להזין שם פרטי ושם משפחה',
    optional_label: '(אופציונלי)',
    phone_label: 'טלפון',
    phone_placeholder: '050-000-0000',
    phone_required: 'נדרש מספר טלפון',
    submit_label: 'המשך לתשלום',
    status_paid: 'התשלום הצליח!',
    status_expired: 'ההזמנה פגה',
    status_failed: 'התשלום נכשל',
    status_pending: 'מעבד את ההזמנה שלך…',
    order_ref_label: 'הזמנה',
    seats_heading: 'המקומות שלך',
    ticket_heading: 'הכרטיסים שלך',
    human_code_label: 'קוד',
    send_again: 'שלח כרטיסים שוב',
    buy_more: 'לרכוש כרטיסים נוספים',
    retry_label: 'נסה שוב',
    recover_label: 'שחזר הזמנה',
    continue_to_payment: 'המשך לתשלום',
    unpaid_title: 'ההזמנה עדיין לא שולמה',
    unpaid_note: 'אפשר להמשיך בתשלום, או לבטל את ההזמנה ולבחור מחדש.',
    unpaid_note_ended: 'אם שילמת, יש להמתין לאישור. אם לא, יש לבחור את הכרטיסים שוב.',
    unpaid_continue: 'להמשיך בתשלום',
    unpaid_choose_seats: 'לבטל ולבחור מקומות',
    recover_seats_gone: 'המקומות שלך כבר לא שמורים. יש לבחור את המקומות שוב.',
    recover_choose_again: 'לבחור מקומות שוב',
    recover_choose_tickets: 'לבחור כרטיסים שוב',
    unpaid_payment_open: 'דף התשלום של ההזמנה עדיין פתוח. השלימו שם את התשלום, או המתינו עד שייסגר ונסו שוב.',
    session_cancelled: 'בוטל',
    session_cancelled_notice: 'המועד הזה בוטל.',
    download_pdf: 'הורד PDF',
    loading: 'טוען…',
    error_generic: 'משהו השתבש. אנא נסה שוב.',
    error_load_event: 'אירעה שגיאה בטעינת האירוע.',
    error_checkout: 'לא ניתן היה להתחיל את התשלום. נסו שוב.',
    error_order_status: 'לא ניתן היה לטעון את מצב ההזמנה.',
    error_recovery: 'לא ניתן היה לשחזר את ההזמנה. נסו שוב.',
    conflict_notice: 'חלק מהמקומות בסל שלך אינם זמינים יותר.',
    continue_without_conflicts: 'המשך ללא המקומות הלא זמינים',
    cart_title: 'הסל שלך',
    cart_details_title: 'הפרטים שלך',
    cart_empty: 'הסל שלך ריק.',
    cart_total_label: 'סה״כ',
    cart_fee_label: 'דמי שירות',
    cart_fee_included: 'כולל דמי שירות {fee}',
    legend_fee_note: '+ דמי שירות {pct}%',
    cart_back: 'חזרה',
    expires_warn: 'המקומות שלך עומדים לפוג בקרוב!',
    ticket_singular: 'כרטיס',
    ticket_plural: 'כרטיסים',
    redirecting_to_payment: 'מעביר לדף התשלום…',
    remaining: 'נותר',
    seatmap_loading: 'טוען מפת מושבים…',
    seatmap_error_load: 'לא ניתן היה לטעון את מפת המושבים',
    seatmap_aria_label: 'מפת מושבים אינטראקטיבית',
    seatmap_controls_label: 'פקדי מפת המושבים',
    seatmap_fit_title: 'התאם למסך',
    seatmap_fit_aria: 'התאם מפת מושבים למסך',
    seatmap_reset_title: 'אפס תצוגה',
    seatmap_reset_aria: 'אפס תצוגת מפת המושבים',
    seatmap_expand: 'הרחב',
    seatmap_expand_aria: 'הרחב את מפת המושבים למסך מלא',
    seatmap_close: 'סגור',
    seatmap_close_aria: 'סגור את מפת המושבים במסך מלא',
    seatmap_rotate: 'סובב מפה',
    seatmap_rotate_aria: 'סובב את מפת המושבים ב-90 מעלות',
    seatmap_dialog_label: 'מפת מושבים במסך מלא',
    seatcard_sector: 'אזור',
    seatcard_row: 'שורה',
    seatcard_seat: 'מושב',
    seatcard_sold: 'נמכר',
    seatcard_held: 'מוחזק על ידי קונה אחר',
    seatcard_unavailable: 'לא למכירה',
    seatcard_selected: 'נבחר',
    seat_hint_free: 'כרטיס כניסה חינם: בחרו מקום בתרשים.',
    seat_hint_paid: 'בחרו מקומות בתרשים.',
    seat_hint_free_label: 'חינם',
  },
  es: {
    email_label: 'Correo electrónico',
    email_placeholder: 'tu@correo.es',
    email_required: 'Introduce tu correo electrónico',
    email_invalid: 'Introduce un correo electrónico válido',
    email_suggestion: '¿Querías decir {suggestion}?',
    name_label: 'Nombre y apellidos',
    name_placeholder: 'Ana García',
    name_required: 'Introduce tu nombre y apellidos',
    optional_label: '(opcional)',
    phone_label: 'Teléfono',
    phone_placeholder: '+34 600 000 000',
    phone_required: 'Introduce tu número de teléfono',
    submit_label: 'Continuar al pago',
    status_paid: '¡Pago realizado con éxito!',
    status_expired: 'Tu reserva ha caducado',
    status_failed: 'El pago ha fallado',
    status_pending: 'Estamos procesando tu pedido…',
    order_ref_label: 'Pedido',
    seats_heading: 'Tus asientos',
    ticket_heading: 'Tus entradas',
    human_code_label: 'Código',
    send_again: 'Reenviar las entradas',
    buy_more: 'Comprar más entradas',
    retry_label: 'Intentarlo de nuevo',
    recover_label: 'Recuperar los asientos',
    continue_to_payment: 'Continuar al pago',
    unpaid_title: 'Tu pedido aún no está pagado',
    unpaid_note: 'Puedes continuar con el pago, o cancelar el pedido y elegir de nuevo.',
    unpaid_note_ended: 'Si has pagado, espera la confirmación. Si no, elige las entradas de nuevo.',
    unpaid_continue: 'Continuar el pago',
    unpaid_choose_seats: 'Cancelar y elegir asientos',
    recover_seats_gone: 'Tus asientos ya no están reservados. Elige los asientos de nuevo.',
    recover_choose_again: 'Elegir asientos de nuevo',
    recover_choose_tickets: 'Elegir entradas de nuevo',
    unpaid_payment_open: 'La página de pago de este pedido sigue abierta. Termina el pago allí, o espera a que se cierre y vuelve a intentarlo.',
    session_cancelled: 'Cancelada',
    session_cancelled_notice: 'Esta fecha ha sido cancelada.',
    download_pdf: 'Descargar PDF',
    loading: 'Cargando…',
    error_generic: 'Algo ha salido mal. Inténtalo de nuevo.',
    error_load_event: 'No se ha podido cargar el evento.',
    error_checkout: 'No se ha podido iniciar el pago. Inténtalo de nuevo.',
    error_order_status: 'No se ha podido cargar el estado del pedido.',
    error_recovery: 'No se ha podido recuperar la reserva. Inténtalo de nuevo.',
    conflict_notice: 'Algunos asientos de tu carrito ya no están disponibles.',
    continue_without_conflicts: 'Continuar sin los asientos no disponibles',
    cart_title: 'Tu carrito',
    cart_details_title: 'Tus datos',
    cart_empty: 'Tu carrito está vacío.',
    cart_total_label: 'Total',
    cart_fee_label: 'Cargo por servicio',
    cart_fee_included: 'incluye cargo por servicio {fee}',
    legend_fee_note: '+ cargo por servicio {pct}%',
    cart_back: 'Atrás',
    expires_warn: '¡tus asientos caducarán pronto!',
    ticket_singular: 'entrada',
    ticket_plural: 'entradas',
    redirecting_to_payment: 'Redirigiendo al pago…',
    remaining: 'restantes',
    seatmap_loading: 'Cargando el plano de asientos…',
    seatmap_error_load: 'No se ha podido cargar el plano de asientos',
    seatmap_aria_label: 'Plano de asientos interactivo',
    seatmap_controls_label: 'Controles del plano de asientos',
    seatmap_fit_title: 'Ajustar a la pantalla',
    seatmap_fit_aria: 'Ajustar el plano de asientos a la pantalla',
    seatmap_reset_title: 'Restablecer vista',
    seatmap_reset_aria: 'Restablecer la vista del plano de asientos',
    seatmap_expand: 'Ampliar',
    seatmap_expand_aria: 'Ampliar el plano de asientos a pantalla completa',
    seatmap_close: 'Cerrar',
    seatmap_close_aria: 'Cerrar el plano de asientos a pantalla completa',
    seatmap_rotate: 'Girar plano',
    seatmap_rotate_aria: 'Girar el plano de asientos 90 grados',
    seatmap_dialog_label: 'Plano de asientos a pantalla completa',
    seatcard_sector: 'Sector',
    seatcard_row: 'Fila',
    seatcard_seat: 'Asiento',
    seatcard_sold: 'Vendido',
    seatcard_held: 'Reservado por otro comprador',
    seatcard_unavailable: 'No está a la venta',
    seatcard_selected: 'Seleccionado',
    seat_hint_free: 'Entrada gratuita: elige un asiento en el plano.',
    seat_hint_paid: 'Elige tus asientos en el plano.',
    seat_hint_free_label: 'Gratis',
  },
};

/**
 * Get the i18n strings for a given locale, falling back to English.
 */
export function getCheckoutI18n(locale: string): CheckoutI18nStrings {
  const lang = (locale ?? '').trim().toLowerCase().split(/[-_]/)[0] ?? '';
  const key = (lang as CheckoutLocale) in CHECKOUT_I18N
    ? (lang as CheckoutLocale)
    : 'en';
  return CHECKOUT_I18N[key];
}

// ─── Payment commitment copy ─────────────────────────────────────────────────

/**
 * The words around the one press that creates an obligation to pay: the
 * button label (says WHAT is owed and that pressing it pays) and, for
 * date-bound events, the notice that the right of withdrawal does not apply.
 *
 * Kept apart from CHECKOUT_I18N on purpose. That table is the widget's
 * complete-or-nothing UI language set (en/ru/cs/he, every key in every
 * language); legal wording has to read in the buyer's own language even
 * where the rest of the widget still falls back to English, so this table
 * also carries es, de and fr and is looked up by language subtag.
 */
export interface PaymentCommitStrings {
  /** Shown above the pay button when the session sets `show_withdrawal_notice`. */
  withdrawal_notice: string;
  /** Pay button, with the amount: "Pay {amount}". */
  pay_label: string;
  /** Pay button when no amount is known: "Pay now". */
  pay_label_plain: string;
}

export const PAYMENT_COMMIT_I18N: Record<string, PaymentCommitStrings> = {
  en: {
    withdrawal_notice:
      'Tickets for an event on a specific date are not covered by the right of withdrawal. Your order becomes binding when you pay.',
    pay_label: 'Pay {amount}',
    pay_label_plain: 'Pay now',
  },
  ru: {
    withdrawal_notice:
      'На билеты на мероприятие в определённую дату право на отказ от договора не распространяется. Ваш заказ становится окончательным после оплаты.',
    pay_label: 'Оплатить {amount}',
    pay_label_plain: 'Оплатить',
  },
  cs: {
    withdrawal_notice:
      'Na vstupenky na akci konanou v určitém termínu se nevztahuje právo na odstoupení od smlouvy. Objednávka se stává závaznou okamžikem zaplacení.',
    pay_label: 'Zaplatit {amount}',
    pay_label_plain: 'Zaplatit',
  },
  he: {
    withdrawal_notice:
      'על כרטיסים לאירוע במועד קבוע לא חלה זכות הביטול. ההזמנה שלכם הופכת למחייבת עם התשלום.',
    pay_label: 'לתשלום {amount}',
    pay_label_plain: 'לתשלום',
  },
  es: {
    withdrawal_notice:
      'Las entradas para un evento en una fecha concreta no están sujetas al derecho de desistimiento. Tu pedido pasa a ser vinculante al realizar el pago.',
    pay_label: 'Pagar {amount}',
    pay_label_plain: 'Pagar ahora',
  },
  de: {
    withdrawal_notice:
      'Für Eintrittskarten zu einer Veranstaltung an einem bestimmten Termin besteht kein Widerrufsrecht. Ihre Bestellung wird mit der Zahlung verbindlich.',
    pay_label: 'Zahlungspflichtig bestellen: {amount}',
    pay_label_plain: 'Zahlungspflichtig bestellen',
  },
  fr: {
    withdrawal_notice:
      'Les billets pour un événement à une date déterminée ne sont pas soumis au droit de rétractation. Votre commande devient définitive dès le paiement.',
    pay_label: 'Payer {amount}',
    pay_label_plain: 'Payer maintenant',
  },
};

/** Payment-commitment copy for a locale ("es-ES" -> es), English when the
 * language has none. */
export function getPaymentCommitStrings(locale: string): PaymentCommitStrings {
  const lang = locale.trim().toLowerCase().split(/[-_]/)[0] ?? '';
  return PAYMENT_COMMIT_I18N[lang] ?? PAYMENT_COMMIT_I18N.en!;
}

/**
 * Label of the button that sends the buyer to the payment page: "Pay €50"
 * names the amount and the act, so pressing it plainly creates the
 * obligation to pay. Returns undefined for a free order (nothing to pay —
 * the caller keeps its generic label) and the amount-less "Pay now" when
 * the cart carries no currency to format with.
 *
 * @param totalMinor Cart total including the service fee, minor units.
 */
export function payButtonLabel(totalMinor: number, currency: string, locale: string): string | undefined {
  const commit = getPaymentCommitStrings(locale);
  if (totalMinor <= 0) return undefined;
  if (!currency) return commit.pay_label_plain;
  return interpolate(commit.pay_label, { amount: formatPrice(totalMinor, currency) });
}

/**
 * Whether the "no right of withdrawal" notice is shown: the session asks for
 * it AND there is something to pay. A free cart creates no payment
 * obligation, so the notice would only confuse.
 */
export function shouldShowWithdrawalNotice(flag: boolean, totalMinor: number): boolean {
  return flag && totalMinor > 0;
}

/**
 * Pluralize a ticket count using locale-aware Intl.PluralRules.
 *
 * Handles Russian 3-form pluralization (one/few/many) via Intl.PluralRules.
 * Falls back gracefully when locale is invalid or Intl is unavailable.
 *
 * @param count   Number of tickets.
 * @param locale  BCP-47 locale tag (e.g. 'en', 'ru', 'cs').
 * @param strings CheckoutI18nStrings for the active locale.
 */
export function pluralizeTickets(
  count: number,
  locale: string,
  strings: CheckoutI18nStrings,
): string {
  try {
    const pr = new Intl.PluralRules(locale);
    const category = pr.select(count);
    switch (category) {
      case 'one':  return strings.ticket_singular;
      case 'few':  return strings.ticket_few ?? strings.ticket_plural;
      case 'many': return strings.ticket_plural;
      default:     return strings.ticket_plural; // 'other', 'zero', 'two'
    }
  } catch {
    // Fallback if Intl.PluralRules is unavailable or locale is invalid.
    return count === 1 ? strings.ticket_singular : strings.ticket_plural;
  }
}
