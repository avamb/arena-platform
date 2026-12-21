/**
 * attribution.ts - ad labels of the landing address, carried in the tab's sessionStorage
 * until the checkout request. The platform cleans the object; the storefront only carries it.
 * A visit with labels replaces the stored ones (the first touch is kept in `first`);
 * a visit without labels changes nothing.
 */

export const ATTRIBUTION_KEY = 'arena_attribution';

const KEYS = ['utm_source', 'utm_medium', 'utm_campaign', 'utm_content', 'utm_term', 'placement', 'campaign_id', 'adset_id', 'ad_id'] as const;
const MAX = 200;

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
  first?: { utm_source?: string; utm_campaign?: string; landed_at?: string };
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

/** The stored labels of this tab, or null. */
export function readAttribution(store: KeyValueStore = sessionStorage): Attribution | null {
  try {
    const raw = store.getItem(ATTRIBUTION_KEY);
    if (!raw) return null;
    const a = JSON.parse(raw);
    return a && typeof a === 'object' ? (a as Attribution) : null;
  } catch {
    return null;
  }
}

/** Records the labels of the address; an address without labels keeps what is stored. */
export function captureAttribution(search: string, store: KeyValueStore = sessionStorage, now: Date = new Date()): Attribution | null {
  const next = attributionFromSearch(search, now);
  const prev = readAttribution(store);
  if (!next) return prev;
  const src = prev?.first ?? prev ?? next;
  const first = {
    ...(src.utm_source ? { utm_source: src.utm_source } : {}),
    ...(src.utm_campaign ? { utm_campaign: src.utm_campaign } : {}),
    ...(src.landed_at ? { landed_at: src.landed_at } : {}),
  };
  const merged: Attribution = { ...next, first };
  try {
    store.setItem(ATTRIBUTION_KEY, JSON.stringify(merged));
  } catch {
    /* best effort */
  }
  return merged;
}
