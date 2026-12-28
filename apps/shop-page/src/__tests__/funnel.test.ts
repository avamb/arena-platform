/** lib/funnel.ts and the label rule of funnelLabels. */
import { afterEach, describe, expect, it, vi } from 'vitest';
import { funnelLabels, type Attribution } from '../lib/attribution';
import { reportStep } from '../lib/funnel';

afterEach(() => vi.unstubAllGlobals());

describe('reportStep', () => {
  it('posts only the allowed keys, without cookies, once per step, product and labels', () => {
    const fetch = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(new Response(null, { status: 204 })));
    vi.stubGlobal('fetch', fetch);
    const extra = { utm_source: 'ig', utm_campaign: 'c1', utm_content: 'no', first: {} };
    reportStep('org a', 'add_to_cart', extra, 'soap');
    reportStep('org a', 'add_to_cart', extra, 'soap');
    reportStep('org a', 'shop_view', {});
    reportStep('org a', 'shop_view', { utm_source: '', utm_campaign: '' });
    expect(fetch).toHaveBeenCalledTimes(2);
    const [url, init] = fetch.mock.calls[0];
    expect(url).toBe('/v1/public/shop/org%20a/funnel');
    expect(init).toMatchObject({ method: 'POST', keepalive: true, credentials: 'omit', headers: { 'Content-Type': 'application/json' } });
    expect(JSON.parse(String(init.body))).toEqual({ step: 'add_to_cart', product_slug: 'soap', utm_source: 'ig', utm_campaign: 'c1' });
    expect(JSON.parse(String(fetch.mock.calls[1][1].body))).toEqual({ step: 'shop_view' });
  });

  it('swallows a rejected request and a throwing fetch', async () => {
    vi.stubGlobal('fetch', () => Promise.reject(new Error('down')));
    expect(() => reportStep('o', 'product_view', {}, 'rejected')).not.toThrow();
    vi.stubGlobal('fetch', () => {
      throw new Error('blocked');
    });
    expect(() => reportStep('o', 'product_view', {}, 'thrown')).not.toThrow();
    // An unhandled rejection here would fail the run.
    await new Promise((r) => setTimeout(r, 0));
  });
});

describe('funnelLabels', () => {
  const day = (n: number): string => new Date(Date.UTC(2026, 0, 1 + n)).toISOString();
  const bare = (first: Attribution['first'], at = 90): Attribution => ({ utm_source: 'facebook', utm_medium: 'fbclid', landed_at: day(at), first });
  const meta = { utm_source: ' Instagram ', utm_campaign: 'spring', landed_at: day(0) };

  it('a bare fbclid visit counts to the first Meta campaign for 90 days', () => {
    expect(funnelLabels(bare(meta))).toEqual({ utm_source: ' Instagram ', utm_campaign: 'spring' });
  });

  it('otherwise the last touch', () => {
    const last = { utm_source: 'facebook' };
    expect(funnelLabels(bare(meta, 91))).toEqual(last);
    expect(funnelLabels(bare({ ...meta, utm_source: 'google' }))).toEqual(last);
    expect(funnelLabels(bare({ utm_source: 'ig', landed_at: day(0) }))).toEqual(last);
    expect(funnelLabels(bare(undefined))).toEqual(last);
    expect(funnelLabels({ utm_source: 'news', utm_medium: 'email', first: meta, landed_at: day(1) })).toEqual({ utm_source: 'news' });
    expect(funnelLabels({ ...bare(meta), utm_campaign: 'new' })).toEqual({ utm_source: 'facebook', utm_campaign: 'new' });
    expect(funnelLabels(null)).toEqual({});
  });
});
