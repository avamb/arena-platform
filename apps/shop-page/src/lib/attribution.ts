/**
 * attribution.ts - ad labels of the landing address, carried in localStorage for 90 days
 * until the checkout request. The platform cleans the object; the storefront only carries it.
 * A visit with labels replaces the stored ones (the first touch is kept in `first`);
 * a visit without labels changes nothing, and a bare fbclid visit does not replace a
 * stored Meta campaign (the last ad wins).
 */

export const ATTRIBUTION_KEY = 'arena_attribution';

const KEYS = ['utm_source', 'utm_medium', 'utm_campaign', 'utm_content', 'utm_term', 'placement', 'campaign_id', 'adset_id', 'ad_id'] as const;
const MAX = 200;
/** How long stored labels live, counted from their landed_at. */
export const ATTRIBUTION_WINDOW_MS = 90 * 24 * 60 * 60 * 1000;
/** utm_source values that mean "came from Meta" (the server's list). */
const META_SOURCES = new Set(['facebook', 'fb', 'instagram', 'ig', 'meta', 'facebook_ads', 'instagram_ads', 'an', 'msg']);

export interface Attribution {
  utm_source?: string;
  utm_medium?: string;
  utm_campaign?: string;
  utm_content?: string;
  utm_term?: string;
  placement?: string;
  campaign_id?: string;
  adset_id?: string;
  ad_id?: string;
  landed_at?: string;
  first?: {
    utm_source?: string;
    utm_campaign?: string;
    campaign_id?: string;
    adset_id?: string;
    ad_id?: string;
    landed_at?: string;
  };
}

export interface KeyValueStore {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

function clean(v: string | null): string | undefined {
  const s = (v ?? '').trim();
  return s ? s.slice(0, MAX) : undefined;
}

/** The labels an address carries (`search` is a query string), or null when it carries none. */
export function attributionFromSearch(search: string, now: Date = new Date()): Attribution | null {
  const q = new URLSearchParams(search);
  const a: Attribution = {};
  for (const k of KEYS) {
    const v = clean(q.get(k));
    if (v) a[k] = v;
  }
  if (!Object.keys(a).length && q.get('fbclid')?.trim()) {
    a.utm_source = 'facebook';
    a.utm_medium = 'fbclid';
  }
  if (!Object.keys(a).length) return null;
  a.landed_at = now.toISOString();
  return a;
}

/** The stored labels, or null when there are none or they are older than the window. */
export function readAttribution(store?: KeyValueStore, now: Date = new Date()): Attribution | null {
  try {
    const raw = (store ?? localStorage).getItem(ATTRIBUTION_KEY);
    if (!raw) return null;
    const a = JSON.parse(raw);
    if (!a || typeof a !== 'object') return null;
    const landed = Date.parse((a as Attribution).landed_at ?? '');
    return now.getTime() - landed <= ATTRIBUTION_WINDOW_MS ? (a as Attribution) : null;
  } catch {
    return null;
  }
}

/** Records the labels of the address; an address without labels keeps what is stored. */
export function captureAttribution(search: string, store?: KeyValueStore, now: Date = new Date()): Attribution | null {
  const next = attributionFromSearch(search, now);
  const prev = readAttribution(store, now);
  if (!next) return prev;
  const bareFbclid = next.utm_medium === 'fbclid' && !next.utm_campaign;
  if (bareFbclid && prev?.utm_campaign && META_SOURCES.has((prev.utm_source ?? '').trim().toLowerCase())) return prev;
  const src = prev?.first ?? prev ?? next;
  const first = {
    ...(src.utm_source ? { utm_source: src.utm_source } : {}),
    ...(src.utm_campaign ? { utm_campaign: src.utm_campaign } : {}),
    ...(src.campaign_id ? { campaign_id: src.campaign_id } : {}),
    ...(src.adset_id ? { adset_id: src.adset_id } : {}),
    ...(src.ad_id ? { ad_id: src.ad_id } : {}),
    ...(src.landed_at ? { landed_at: src.landed_at } : {}),
  };
  const merged: Attribution = { ...next, first };
  try {
    (store ?? localStorage).setItem(ATTRIBUTION_KEY, JSON.stringify(merged));
  } catch {
    /* best effort */
  }
  return merged;
}

export type FunnelLabels = Pick<Attribution, 'utm_source' | 'utm_campaign'>;

/**
 * The two labels a funnel counter carries, by the server's rule: a bare fbclid visit after a
 * Meta campaign that landed at most the window before it is counted to that campaign;
 * otherwise the last touch.
 */
export function funnelLabels(a: Attribution | null): FunnelLabels {
  if (!a) return {};
  let src: FunnelLabels = a;
  const first = a.first;
  if (
    a.utm_medium === 'fbclid' &&
    !a.utm_campaign &&
    first?.utm_campaign &&
    META_SOURCES.has(String(first.utm_source ?? '').trim().toLowerCase()) &&
    Date.parse(a.landed_at ?? '') - Date.parse(first.landed_at ?? '') <= ATTRIBUTION_WINDOW_MS
  ) {
    src = first;
  }
  return {
    ...(src.utm_source ? { utm_source: src.utm_source } : {}),
    ...(src.utm_campaign ? { utm_campaign: src.utm_campaign } : {}),
  };
}
