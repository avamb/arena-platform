import { afterEach, describe, expect, it, vi } from 'vitest';
import { createCheckout, type CheckoutRequest } from '../lib/api';
import { ATTRIBUTION_KEY, captureAttribution, readAttribution, type KeyValueStore } from '../lib/attribution';

function memStore(): KeyValueStore {
  const m = new Map<string, string>();
  return { getItem: (k) => m.get(k) ?? null, setItem: (k, v) => void m.set(k, v) };
}

const NOW = new Date('2026-12-21T10:00:00.000Z');

describe('attribution capture', () => {
  it('keeps every label of an ad link', () => {
    const s = memStore();
    const a = captureAttribution('?utm_source=ig&placement=Instagram_Reels&campaign_id=1&adset_id=2&ad_id=3', s, NOW);
    expect(a).toMatchObject({ utm_source: 'ig', placement: 'Instagram_Reels', campaign_id: '1', adset_id: '2', ad_id: '3', landed_at: NOW.toISOString() });
    expect(a?.first).toEqual({ utm_source: 'ig', campaign_id: '1', adset_id: '2', ad_id: '3', landed_at: NOW.toISOString() });
    expect(readAttribution(s, NOW)).toEqual(a);
    expect(s.getItem(ATTRIBUTION_KEY)).not.toBeNull();
  });

  it('trims and cuts values to 200 characters', () => {
    const a = captureAttribution('?utm_source=%20ig%20&utm_term=' + 'x'.repeat(300), memStore(), NOW);
    expect(a?.utm_source).toBe('ig');
    expect(a?.utm_term).toHaveLength(200);
  });

  it('a link without labels stores nothing and erases nothing', () => {
    const s = memStore();
    expect(captureAttribution('?promo=ANNA', s, NOW)).toBeNull();
    expect(s.getItem(ATTRIBUTION_KEY)).toBeNull();
    const first = captureAttribution('?utm_source=ig&utm_campaign=c1', s, NOW);
    expect(captureAttribution('?promo=ANNA', s, NOW)).toEqual(first);
    expect(readAttribution(s, NOW)).toEqual(first);
  });

  it('a new link with labels replaces the last touch and keeps the first', () => {
    const s = memStore();
    captureAttribution('?utm_source=ig&utm_campaign=c1', s, NOW);
    const later = new Date('2026-12-21T11:00:00.000Z');
    const a = captureAttribution('?utm_source=tg', s, later);
    expect(a?.utm_source).toBe('tg');
    expect(a?.utm_campaign).toBeUndefined();
    expect(a?.first).toEqual({ utm_source: 'ig', utm_campaign: 'c1', landed_at: NOW.toISOString() });
  });

  it('a lone fbclid means facebook / fbclid', () => {
    const a = captureAttribution('?fbclid=abc', memStore(), NOW);
    expect(a).toMatchObject({ utm_source: 'facebook', utm_medium: 'fbclid' });
    const b = captureAttribution('?fbclid=abc&utm_source=ig', memStore(), NOW);
    expect(b?.utm_source).toBe('ig');
    expect(b?.utm_medium).toBeUndefined();
  });
  it('a bare fbclid does not replace a Meta campaign for 90 days', () => {
    const s = memStore();
    const ad = captureAttribution('?utm_source=ig&utm_campaign=c1&campaign_id=1&adset_id=2&ad_id=3', s, NOW);
    const day = 24 * 60 * 60 * 1000;
    const later = new Date(NOW.getTime() + 89 * day);
    expect(captureAttribution('?fbclid=abc', s, later)).toEqual(ad);
    const tg = captureAttribution('?utm_source=tg', s, later);
    expect(tg?.first).toMatchObject({ campaign_id: '1', adset_id: '2', ad_id: '3' });
    const s2 = memStore();
    captureAttribution('?utm_source=ig&utm_campaign=c1', s2, NOW);
    const expired = new Date(NOW.getTime() + 91 * day);
    expect(readAttribution(s2, expired)).toBeNull();
    expect(captureAttribution('?fbclid=abc', s2, expired)?.utm_medium).toBe('fbclid');
  });
});

describe('attribution in the checkout request', () => {
  afterEach(() => vi.unstubAllGlobals());

  const base: CheckoutRequest = {
    items: [{ variant_id: 'v', qty: 1 }],
    buyer: { name: 'A', email: 'a@b.c', phone: '1' },
    locale: 'ru',
    return_url: 'https://x/y',
    age_confirmed: true,
  };

  async function sent(body: CheckoutRequest): Promise<Record<string, unknown>> {
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({ order_token: 't', currency: 'ILS', total: 100 }), { status: 201 }));
    vi.stubGlobal('fetch', fetchMock);
    await createCheckout('shop', body);
    const init = (fetchMock.mock.calls[0] as unknown as [string, RequestInit])[1];
    return JSON.parse(String(init.body));
  }

  it('is sent when there are labels', async () => {
    const a = captureAttribution('?utm_source=ig&placement=Instagram_Reels&campaign_id=1&adset_id=2&ad_id=3', memStore(), NOW)!;
    expect((await sent({ ...base, attribution: a })).attribution).toEqual(a);
  });

  it('is not sent when there are none', async () => {
    const a = captureAttribution('?nothing=1', memStore(), NOW);
    const req = { ...base, ...(a ? { attribution: a } : {}) };
    expect('attribution' in (await sent(req))).toBe(false);
  });
});
