// @vitest-environment-options {"url": "http://localhost/einatwinery/checkout/tok-1?utm_source=ig&utm_campaign=spring&utm_content=x"}
/**
 * The funnel counters through main.ts, on a platform host (where the Meta pixel is off):
 * what each page sends, what private pages do not, and a counter that fails every time.
 */
import { beforeAll, describe, expect, it, vi } from 'vitest';
import { ATTRIBUTION_KEY } from '../lib/attribution';

const product = (slug: string): Record<string, unknown> => ({
  slug,
  title: slug.toUpperCase(),
  body_html: '<p>x</p>',
  kind: 'physical',
  option_names: [],
  images: [],
  variants: [{ id: slug + '1', title: 'Default Title', price_minor: 3000, available: null, in_stock: true, option1: null, option2: null, option3: null }],
});

const catalog = {
  org: { slug: 'einatwinery', name: 'Einat Winery' },
  settings: { currency: 'ILS', shipping_fee_minor: 5000, country_iso2: 'IL', age_gate_min_age: 18, max_line_qty: 24, contact_email: 'shop@x.test' },
  products: [product('a'), product('b')],
  pages: [],
};

const json = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

const beacons: Record<string, unknown>[] = [];
const orders: unknown[] = [];

function fakeFetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const url = String(input);
  if (url.endsWith('/funnel')) {
    const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
    beacons.push(body);
    // The counter is broken in both ways a fetch can fail.
    if (body.step === 'add_to_cart' || body.step === 'checkout_open') throw new Error('blocked');
    return Promise.reject(new Error('down'));
  }
  if (init?.method === 'POST' && url.endsWith('/checkout')) {
    orders.push(JSON.parse(String(init.body)));
    return Promise.resolve(json(409, { error: { code: 'shop.too_many_pending', message: 'x' } }));
  }
  if (url.endsWith('/v1/public/shop/einatwinery')) return Promise.resolve(json(200, catalog));
  if (url.includes('/checkout/')) return Promise.resolve(json(200, { status: 'expired' }));
  return Promise.resolve(json(404, { error: { code: 'shop.not_found', message: 'nope' } }));
}

const tick = (ms = 30): Promise<void> => new Promise((r) => setTimeout(r, ms));
async function until(cond: () => boolean, label: string): Promise<void> {
  for (let i = 0; i < 200; i++) {
    if (cond()) return;
    await tick(10);
  }
  throw new Error('timed out waiting for ' + label);
}
const go = async (path: string): Promise<void> => {
  history.pushState({}, '', '/einatwinery' + path);
  window.dispatchEvent(new PopStateEvent('popstate'));
  await tick();
};
const labels = { utm_source: 'ig', utm_campaign: 'spring' };
const addToCart = async (): Promise<void> => {
  const form = document.querySelector('form[data-type="add-to-cart-form"]') as HTMLFormElement;
  form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
  await tick();
};

beforeAll(async () => {
  document.body.innerHTML = '<div id="shop-root"></div>';
  window.scrollTo = vi.fn() as unknown as typeof window.scrollTo;
  vi.stubGlobal('fetch', fakeFetch);
  await import('../main');
  await until(() => document.getElementById('MainContent') !== null, 'the order page');
  await tick();
});

describe('shop funnel counters', () => {
  it('private and after-payment pages send nothing', async () => {
    await go('/subscription');
    await go('/subscribe/club/done');
    await go('/checkout/tok-2');
    expect(beacons).toEqual([]);
  });

  it('the first storefront page and a drawn product are counted once; a missing product is not', async () => {
    await go('/products/a');
    await go('/products/missing');
    await go('/');
    await go('/products/a');
    expect(beacons).toEqual([
      { step: 'shop_view', ...labels },
      { step: 'product_view', product_slug: 'a', ...labels },
    ]);
  });

  it('a failing counter leaves add to cart working, and the labels survive blocked storage', async () => {
    localStorage.removeItem(ATTRIBUTION_KEY);
    await addToCart();
    await addToCart();
    expect(beacons.slice(2)).toEqual([{ step: 'add_to_cart', product_slug: 'a', ...labels }]);
    expect(document.getElementById('cart-notification')?.classList.contains('active')).toBe(true);
    expect(JSON.parse(localStorage.getItem('arena_shop_cart:einatwinery') ?? 'null')).not.toBeNull();
  });

  it('a failing counter leaves checkout working', async () => {
    await go('/checkout');
    await until(() => document.getElementById('checkout-form') !== null, 'the checkout form');
    expect(beacons.slice(3)).toEqual([{ step: 'checkout_open', ...labels }]);
    const form = document.getElementById('checkout-form') as HTMLFormElement;
    const values = { name: 'Anna Levi', email: 'anna@example.com', phone: '0501234567', address1: 'Herzl 1', city: 'Haifa', postal: '1234567' };
    for (const [name, v] of Object.entries(values)) (form.elements.namedItem(name) as HTMLInputElement).value = v;
    (form.elements.namedItem('consent18') as HTMLInputElement).checked = true;
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await until(() => orders.length === 1, 'the order request');
    expect(beacons).toHaveLength(4);
    // Storage lost the labels: the order carries those of this visit, like the counters.
    expect(orders[0]).toMatchObject({ attribution: labels });
  });

  it('"Buy now" counts as putting the product in the cart', async () => {
    await go('/products/b');
    document.querySelector<HTMLElement>('[data-buy-now]')?.click();
    await tick();
    expect(beacons.slice(4)).toEqual([
      { step: 'product_view', product_slug: 'b', ...labels },
      { step: 'add_to_cart', product_slug: 'b', ...labels },
    ]);
  });
});
