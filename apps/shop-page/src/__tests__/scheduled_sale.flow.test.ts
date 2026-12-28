import { afterEach, expect, it, vi } from 'vitest';

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it('updates the displayed price when a scheduled sale starts without a countdown', async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'performance'] });
  const serverNow = Date.UTC(2026, 11, 12, 12);
  const start = serverNow + 5000;
  const url = '/test-shop/products/a';
  document.body.innerHTML = '<div id="shop-root"></div>';
  window.scrollTo = vi.fn() as unknown as typeof window.scrollTo;
  history.pushState({}, '', url);
  const fetchCatalog = vi.fn((_: RequestInfo | URL, __?: RequestInit) => {
    const active = performance.now() >= 5000;
    return Promise.resolve(new Response(JSON.stringify({
      server_now: new Date(active ? start : serverNow).toISOString(),
      next_price_change_at: active ? null : new Date(start).toISOString(),
      settings: { currency: 'ILS', shipping_fee_minor: 0, country_iso2: 'IL' },
      products: [{
        slug: 'a', title: 'Product A', body_html: '', kind: 'physical', option_names: [], images: [],
        variants: [{ id: 'a1', title: 'Default Title', price_minor: active ? 2000 : 3500, available: 3, in_stock: true }],
      }],
      pages: [],
    }), { headers: { 'Content-Type': 'application/json' } }));
  });
  // The funnel's counter is not a catalog read.
  vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) =>
    String(input).endsWith('/funnel') ? Promise.resolve(new Response(null, { status: 204 })) : fetchCatalog(input, init),
  );

  const price = () => document.querySelector('#MainContent .price__regular .price-item--regular')?.textContent;
  await import('../main');
  await vi.waitFor(() => expect(price()).toMatch(/\b35\b/));
  expect(document.querySelector('[data-sale-boundary]')).toBeNull();
  expect(fetchCatalog).toHaveBeenCalledTimes(1);

  // The timer counts from the moment the catalog arrived, which may be later than 0 on a slow machine.
  await vi.advanceTimersByTimeAsync(5000);
  expect(fetchCatalog).toHaveBeenCalledTimes(2);
  expect(fetchCatalog).toHaveBeenLastCalledWith(expect.stringContaining('/v1/public/shop/test-shop'), expect.objectContaining({ cache: 'no-store' }));
  expect(price()).toMatch(/\b20\b/);
  expect(location.pathname).toBe(url);
});
