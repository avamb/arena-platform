// @vitest-environment-options {"url": "https://shop.example.test/subscription?login=LOGIN-TOKEN-0123456789#s=00000000-0000-4000-8000-0000000000aa&e=1&m=SIGNATURE"}
/**
 * "My subscription" opened from a letter on a shop domain that has the Meta pixel: the
 * sign-in token and the signed link leave the address bar before anything is counted, and
 * the page itself never sends a PageView (spec 73 §8.2).
 */
import { beforeAll, describe, expect, it, vi } from 'vitest';

vi.mock('../lib/theme', async (importOriginal) => {
  const orig = await importOriginal<typeof import('../lib/theme')>();
  return { ...orig, EINAT_THEME: { ...orig.EINAT_THEME, domains: ['shop.example.test'], metaPixelId: '1000000000000001' } };
});

const catalog = {
  org: { slug: 'shop', name: 'Shop', shop_domain: 'shop.example.test' },
  settings: { currency: 'ILS', shipping_fee_minor: 0, country_iso2: 'IL', age_gate_min_age: null, max_line_qty: 24 },
  products: [],
  pages: [],
};

const json = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

/** Every address a request was made while the page was at; and the bodies sent. */
const seen: { pageUrl: string; url: string; body: string }[] = [];

function fakeFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const url = String(input);
  seen.push({ pageUrl: location.href, url, body: typeof init?.body === 'string' ? init.body : '' });
  if (url.includes('/by-host?host=')) return Promise.resolve(json(200, { org_slug: 'shop' }));
  if (url.endsWith('/v1/public/shop/shop')) return Promise.resolve(json(200, catalog));
  if (url.endsWith('/subscriptions/session')) return Promise.resolve(json(200, { session_token: 'sess', expires_at: '2030-01-01T00:00:00Z' }));
  if (url.includes('/v1/public/shop/subscription')) return Promise.resolve(json(401, { error: { code: 'shop_subscription.unauthorized', message: 'x' } }));
  return Promise.resolve(json(404, { error: { code: 'shop.not_found', message: 'nope' } }));
}

const tick = (ms = 15): Promise<void> => new Promise((r) => setTimeout(r, ms));
const queue = (): unknown[][] => (window as unknown as { fbq?: { queue: unknown[][] } }).fbq?.queue ?? [];

beforeAll(async () => {
  document.body.innerHTML = '<div id="shop-root"></div>';
  window.scrollTo = vi.fn() as unknown as typeof window.scrollTo;
  vi.stubGlobal('fetch', fakeFetch);
  await import('../main');
  for (let i = 0; i < 200 && !seen.some((s) => s.url.endsWith('/subscriptions/session')); i++) await tick(10);
  await tick(50);
});

describe('subscription page privacy', () => {
  it('takes the token and the link out of the address bar before any request', () => {
    expect(location.pathname).toBe('/subscription');
    expect(location.search).toBe('');
    expect(location.hash).toBe('');
    for (const s of seen) {
      expect(s.pageUrl).not.toContain('LOGIN-TOKEN');
      expect(s.pageUrl).not.toContain('SIGNATURE');
      expect(s.url).not.toContain('LOGIN-TOKEN');
    }
  });

  it('still exchanges the token, in the body only', () => {
    const ex = seen.find((s) => s.url.endsWith('/subscriptions/session'));
    expect(ex?.body).toContain('LOGIN-TOKEN-0123456789');
  });

  it('sends no PageView on the subscription page', () => {
    expect(queue().some((c) => c[0] === 'init')).toBe(true);
    expect(queue().filter((c) => c[1] === 'PageView')).toHaveLength(0);
  });
});
