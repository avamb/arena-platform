/**
 * The sale countdown timer on a product page whose sale ends 40 days away with no countdown
 * shown. setTimeout keeps its delay in 32 bits: a delay above 2^31-1 ms fires at once and the
 * countdown would loop. The timer must be capped at 3_600_000 ms.
 */
import { beforeAll, describe, expect, it, vi } from 'vitest';

const DAY = 86_400_000;
const MAX_32_BIT = 2_147_483_647;
const serverNow = Date.now();
const timerDelays: number[] = [];

const originalSetTimeout = window.setTimeout.bind(window);
vi.spyOn(window, 'setTimeout').mockImplementation(((handler: TimerHandler, ms?: number, ...args: unknown[]) => {
  const delay = Number(ms ?? 0);
  timerDelays.push(delay);
  // A delay beyond the 32-bit range is recorded but not scheduled: the real timer would fire at once.
  if (delay > MAX_32_BIT) return 0;
  return originalSetTimeout(handler, delay, ...args);
}) as typeof window.setTimeout);

const json = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

const catalog = {
  org: { slug: 'einatwinery', name: 'Einat Winery', shop_domain: null },
  settings: { currency: 'ILS', shipping_fee_minor: 5000, country_iso2: 'IL', age_gate_min_age: 18, max_line_qty: 24, contact_email: 'shop@x.test' },
  products: [{
    slug: 'a',
    title: 'A',
    body_html: '<p>x</p>',
    kind: 'physical',
    option_names: [],
    images: [],
    variants: [{
      id: 'a1', title: 'Default Title', price_minor: 2000, available: 3, in_stock: true,
      option1: null, option2: null, option3: null,
      sale: { ends_at: new Date(serverNow + 40 * DAY).toISOString(), show_countdown: false },
    }],
  }],
  pages: [],
  server_now: new Date(serverNow).toISOString(),
};

beforeAll(async () => {
  document.body.innerHTML = '<div id="shop-root"></div>';
  document.documentElement.lang = 'ru';
  window.scrollTo = vi.fn() as unknown as typeof window.scrollTo;
  vi.stubGlobal('fetch', (input: RequestInfo | URL) => Promise.resolve(
    String(input).endsWith('/v1/public/shop/einatwinery')
      ? json(200, catalog)
      : json(404, { error: { code: 'shop.not_found', message: 'nope' } }),
  ));
  history.pushState({}, '', '/einatwinery/products/a');
  await import('../main');
  for (let i = 0; i < 200 && !document.querySelector('[data-sale-boundary]'); i++) {
    await new Promise((r) => originalSetTimeout(r, 10));
  }
});

describe('sale timer', () => {
  it('renders the boundary without a countdown and never asks setTimeout for more than an hour', () => {
    const boundary = document.querySelector<HTMLElement>('[data-sale-boundary]');
    expect(boundary).not.toBeNull();
    expect(boundary?.dataset.countdown).toBeUndefined();
    expect(timerDelays.length).toBeGreaterThan(0);
    expect(Math.max(...timerDelays)).toBeLessThanOrEqual(3_600_000);
    expect(timerDelays).toContain(3_600_000);
  });
});
