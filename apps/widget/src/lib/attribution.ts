/**
 * attribution.ts — which sales link or utm-tagged address brought the buyer
 * (spec 43 section 5.1).
 *
 * On mount the widget reads `ref` and the `utm_*` labels from the page address.
 * A touch found there is stored in localStorage under `arena_attr:<feedToken>`
 * for 90 days when it names a utm_source or utm_campaign (7 days for a ref-only
 * sales link), so a buyer who scans a poster QR on Monday and buys on Thursday
 * is still attributed. The key is scoped by FEED TOKEN, not by event: one
 * channel is one site, and a touch from an organization-wide poster must
 * survive until a purchase for another event of that site.
 *
 * Rules:
 *   - the widget never strips anything from the address (the page's own query
 *     also carries `checkout_token`);
 *   - every storage read and write sits in try/catch (private window, blocked
 *     storage). Without storage the touch of the address is still returned;
 *   - the last ad wins: a bare fbclid address (no utm_source/utm_campaign)
 *     does not replace a stored Meta campaign touch; only its `ref` is taken;
 *   - the server owns the final say: it cleans the object, checks the
 *     window against its own clock and drops what is invalid, so a bad object
 *     never fails a purchase;
 *   - a touch is something the server also counts: a `ref`, `utm_source` or
 *     `utm_campaign`. An address with only `utm_medium` does not replace a
 *     stored touch.
 */

/** How long a stored touch with a utm_source or utm_campaign lives. */
export const ATTRIBUTION_WINDOW_MS = 90 * 24 * 60 * 60 * 1000;
/** How long a touch that names only a sales link lives. */
export const REF_WINDOW_MS = 7 * 24 * 60 * 60 * 1000;
/** utm_source values that mean "came from Meta" (the server's list). */
const META_SOURCES = new Set(['facebook', 'fb', 'instagram', 'ig', 'meta', 'facebook_ads', 'instagram_ads', 'an', 'msg']);

const KEY_PREFIX = 'arena_attr:';
const VALUE_RE = /^[A-Za-z0-9._~-]{1,64}$/;
const AD_ID_KEYS = ['campaign_id', 'adset_id', 'ad_id'] as const;
const UTM_KEYS = ['utm_source', 'utm_medium', 'utm_campaign', 'utm_content', 'utm_term', ...AD_ID_KEYS] as const;

type UtmKey = (typeof UTM_KEYS)[number];

/** The first touch of a buyer, kept beside the last one (spec 43 section 3). */
export interface AttributionFirst {
  ref?: string;
  utm_source?: string;
  utm_campaign?: string;
  campaign_id?: string;
  adset_id?: string;
  ad_id?: string;
  landed_at?: string;
}

/**
 * The object sent as `attribution` in `POST checkout/start`: exactly the shape
 * of spec 43 section 3. Empty fields are absent; `expires_at` never leaves the
 * browser.
 */
export interface AttributionPayload {
  ref?: string;
  utm_source?: string;
  utm_medium?: string;
  utm_campaign?: string;
  utm_content?: string;
  utm_term?: string;
  campaign_id?: string;
  adset_id?: string;
  ad_id?: string;
  landed_at: string;
  first?: AttributionFirst;
}

/** What is kept in localStorage: the payload plus its own expiry. */
interface StoredAttribution extends AttributionPayload {
  expires_at: string;
}

/** The localStorage key for one feed token. */
export function attributionKey(feedToken: string): string {
  return `${KEY_PREFIX}${feedToken.trim()}`;
}

function cleanValue(raw: string | null | undefined): string {
  const v = (raw ?? '').trim();
  return VALUE_RE.test(v) ? v : '';
}

/**
 * Read the touch carried by an address query string. Returns null when the
 * address names no ref, utm_source or utm_campaign.
 */
export function touchFromSearch(search: string, now: Date): AttributionPayload | null {
  let params: URLSearchParams;
  try {
    params = new URLSearchParams(search);
  } catch {
    return null;
  }
  const out: AttributionPayload = { landed_at: now.toISOString() };
  const ref = cleanValue(params.get('ref')).toLowerCase();
  if (ref) out.ref = ref;
  for (const k of UTM_KEYS) {
    const v = cleanValue(params.get(k));
    if (v) out[k as UtmKey] = v;
  }
  if (!out.ref && !out.utm_source && !out.utm_campaign) return null;
  return out;
}

function str(v: unknown): string {
  return typeof v === 'string' ? v : '';
}

function readFirst(raw: unknown): AttributionFirst | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const r = raw as Record<string, unknown>;
  const f: AttributionFirst = {};
  const ref = cleanValue(str(r['ref'])).toLowerCase();
  const source = cleanValue(str(r['utm_source']));
  const campaign = cleanValue(str(r['utm_campaign']));
  if (ref) f.ref = ref;
  if (source) f.utm_source = source;
  if (campaign) f.utm_campaign = campaign;
  for (const k of AD_ID_KEYS) {
    const v = cleanValue(str(r[k]));
    if (v) f[k] = v;
  }
  if (str(r['landed_at'])) f.landed_at = str(r['landed_at']);
  return f.ref || f.utm_source || f.utm_campaign ? f : undefined;
}

/** Parse a stored record. Null for anything broken or already expired. */
export function parseStored(raw: string | null, now: Date): StoredAttribution | null {
  if (!raw) return null;
  let v: unknown;
  try {
    v = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!v || typeof v !== 'object') return null;
  const r = v as Record<string, unknown>;
  const expires = Date.parse(str(r['expires_at']));
  if (!Number.isFinite(expires) || expires <= now.getTime()) return null;
  if (!Number.isFinite(Date.parse(str(r['landed_at'])))) return null;
  const out: StoredAttribution = { landed_at: str(r['landed_at']), expires_at: str(r['expires_at']) };
  // The record lives in storage anyone can edit: the same value rules as for
  // the address apply to what is read back.
  const ref = cleanValue(str(r['ref'])).toLowerCase();
  if (ref) out.ref = ref;
  for (const k of UTM_KEYS) {
    const v = cleanValue(str(r[k]));
    if (v) out[k as UtmKey] = v;
  }
  if (!out.ref && !out.utm_source && !out.utm_campaign) return null;
  const first = readFirst(r['first']);
  if (first) out.first = first;
  return out;
}

function firstOf(t: AttributionPayload): AttributionFirst {
  const f: AttributionFirst = { landed_at: t.landed_at };
  if (t.ref) f.ref = t.ref;
  if (t.utm_source) f.utm_source = t.utm_source;
  if (t.utm_campaign) f.utm_campaign = t.utm_campaign;
  for (const k of AD_ID_KEYS) {
    const v = t[k];
    if (v) f[k] = v;
  }
  return f;
}

/** The sent object: the stored record without its expiry. */
function toPayload(s: StoredAttribution): AttributionPayload {
  const { expires_at: _expires, ...payload } = s;
  void _expires;
  return payload;
}

/** An address known only by Meta's click id: no utm_source/utm_campaign, or utm_medium=fbclid without a campaign. */
function isBareFbclid(search: string): boolean {
  const q = new URLSearchParams(search);
  if (cleanValue(q.get('utm_campaign'))) return false;
  if (cleanValue(q.get('utm_medium')) === 'fbclid') return true;
  return !!q.get('fbclid')?.trim() && !cleanValue(q.get('utm_source'));
}

function isMetaCampaign(t: AttributionPayload): boolean {
  return !!t.utm_campaign && META_SOURCES.has((t.utm_source ?? '').toLowerCase());
}

/** localStorage, or undefined when the browser refuses even to hand it over. */
function defaultStorage(): Storage | undefined {
  try {
    return typeof localStorage === 'undefined' ? undefined : localStorage;
  } catch {
    return undefined;
  }
}

/**
 * Capture the buyer's attribution when the widget mounts.
 *
 * - The address names a touch: it becomes the stored last touch. When a stored
 *   touch exists and names another `ref` or `utm_source`, that older touch (or
 *   the first touch it already carried) is kept in `first`.
 * - The address is a bare fbclid and the stored touch is a Meta campaign: the
 *   stored touch stays (with the `ref` of the address, if it has one).
 * - The address names nothing: the stored touch is returned, and dropped when
 *   it is past `expires_at`.
 *
 * Returns the object for `checkout/start`, or null when there is none.
 */
export function captureAttribution(
  feedToken: string,
  search: string,
  options: { storage?: Storage | null; now?: Date } = {},
): AttributionPayload | null {
  const token = (feedToken ?? '').trim();
  const now = options.now ?? new Date();
  const storage = options.storage === undefined ? defaultStorage() : (options.storage ?? undefined);
  const key = token ? attributionKey(token) : '';

  let stored: StoredAttribution | null = null;
  if (storage && key) {
    try {
      const raw = storage.getItem(key);
      stored = parseStored(raw, now);
      if (raw && !stored) storage.removeItem(key);
    } catch {
      stored = null;
    }
  }

  const touch = touchFromSearch(search, now);
  const keep = stored !== null && isMetaCampaign(stored) && isBareFbclid(search);
  if (!touch || (keep && !touch.ref)) return stored ? toPayload(stored) : null;

  const lifetime = touch.utm_source || touch.utm_campaign ? ATTRIBUTION_WINDOW_MS : REF_WINDOW_MS;
  let next: StoredAttribution = {
    ...touch,
    expires_at: new Date(now.getTime() + lifetime).toISOString(),
  };
  if (keep && stored) {
    next = { ...stored, ref: touch.ref };
  } else if (stored) {
    // The same three fields the server's MergeTouch compares (spec 43 section 3).
    const otherSource =
      stored.ref !== touch.ref ||
      stored.utm_source !== touch.utm_source ||
      stored.utm_campaign !== touch.utm_campaign;
    if (otherSource) next.first = stored.first ?? firstOf(stored);
    else if (stored.first) next.first = stored.first;
  }

  if (storage && key) {
    try {
      storage.setItem(key, JSON.stringify(next));
    } catch {
      // Storage refused the write: the touch of the address still goes along.
    }
  }
  return toPayload(next);
}
