/**
 * A paid order and a reload — mock e2e.
 *
 * With the on-page payment the address carries no checkout_token, so a reload
 * after "Payment successful" used to open an empty picker and the buyer could
 * pay twice. The confirmation now comes back for one hour in the same tab, with
 * an explicit way to buy again.
 *
 * Every scenario runs on a Pixel 5 and on a desktop viewport. Stripe.js is a
 * fake `window.Stripe`; all /v1 calls are mocked. Prerequisite: `npm run build`.
 */

import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { test, expect, devices, type BrowserContext, type Page } from '@playwright/test';

const FEED_TOKEN = 'exit-feed-token';
const EVENT_ID = 'event-exit-001';
const SESSION_ID = 'exit-session-001';
const OTHER_SESSION_ID = 'exit-session-002';
const TOKEN = 'ck-paid';
const EMAIL = 'buyer@example.com';
const MASKED = 'b•••@example.com';
const DEMO = '/demo/checkout-exit.html';
/** The same page mounted for another date (served from the demo file). */
const OTHER_DEMO = '/demo/paid-reload-other-date.html';
const TOKEN_KEY = `arena_checkout_token:${SESSION_ID}`;
const PAID_KEY = `arena_paid_order:${FEED_TOKEN}:${SESSION_ID}`;
/** The key of a page mounted with the event id: one record for all its dates. */
const EVENT_PAID_KEY = `arena_paid_order:${FEED_TOKEN}:${EVENT_ID}`;
const TICKET = { ticket_id: 'ticket-1', human_code: 'AB12-CD34', pdf_url: `/v1/public/checkout/${TOKEN}/tickets/ticket-1/pdf` };

interface Platform {
  /** The answer to a status read; `httpFailures` go first. */
  answer: Record<string, unknown>;
  httpFailures: number[];
  reads: number;
  starts: number;
  recovers: number;
}

const paid = (over: Record<string, unknown> = {}): Record<string, unknown> => ({
  status: 'paid',
  order_number: 4242,
  total: 2500,
  currency: 'EUR',
  tickets: [TICKET],
  tickets_email: MASKED,
  event: { event_id: EVENT_ID, session_id: SESSION_ID, name: 'Exit Night' },
  ...over,
});

async function mockPlatform(target: Page | BrowserContext): Promise<Platform> {
  const p: Platform = { answer: { status: 'pending' }, httpFailures: [], reads: 0, starts: 0, recovers: 0 };
  const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) });
  const day = (n: number): string => new Date(Date.now() + n * 24 * 3600 * 1000).toISOString();
  const summary = {
    id: EVENT_ID, org_id: 'org-exit', venue_id: 'venue-exit', name: 'Exit Night', description: null, status: 'published',
    start_at: day(7), end_at: day(9), visibility: 'public', image_url: null, created_at: day(-1), updated_at: day(-1),
  };
  const session = (id: string, n: number) => ({
    id, start_at: day(n), end_at: day(n + 0.1), capacity_total: 50, status: 'published', admission_mode: 'general_admission',
    buyer_fields: [], service_fee_percent: '0.00', promo_codes_available: false, consent: { required: false },
    tiers: [{ id: `tier-${id}`, name: 'Standard', pricing_mode: 'fixed', price_amount: 2500, currency: 'EUR', capacity: 50, available: 50, is_open: true, sort_order: 0 }],
  });
  await target.route('**/v1/public/**', (route) => route.fulfill(json({ error: { code: 'not_found', message: 'not found' } }, 404)));
  // Both events have what "You may also like" needs.
  const listed = (over: object) => ({ ...summary, first_session_at: day(7), last_session_at: day(9), ...over });
  await target.route(`**/v1/public/feeds/${FEED_TOKEN}/events`, (route) =>
    route.fulfill(
      json({
        events: [
          listed({ page_url: 'https://site.example/exit-night' }),
          listed({ id: 'event-exit-002', name: 'Another Night', page_url: 'https://site.example/another-night' }),
        ],
      }),
    ),
  );
  await target.route(`**/v1/public/feeds/${FEED_TOKEN}/events/${EVENT_ID}`, (route) =>
    route.fulfill(json({ event: { ...summary, sessions: [session(SESSION_ID, 7), session(OTHER_SESSION_ID, 8)] } })),
  );
  await target.route(`**/v1/public/feeds/${FEED_TOKEN}/checkout/start`, (route) => {
    p.starts += 1;
    const expires = new Date(Date.now() + 30 * 60 * 1000).toISOString();
    return route.fulfill(
      json(
        {
          checkout_session: {}, checkout_token: TOKEN, redirect_url: '', expires_at: expires, payment_expires_at: expires,
          payment: { provider: 'stripe', mode: 'elements', client_secret: 'cs_test_fake_secret', publishable_key: 'pk_test_fake' },
          pricing: { total: 2500, currency: 'EUR' },
        },
        201,
      ),
    );
  });
  await target.route(/\/v1\/public\/checkout\/([^/?]+)(\?.*)?$/, (route) => {
    p.reads += 1;
    const failure = p.httpFailures.shift();
    if (failure !== undefined) return route.fulfill(json({ error: { code: 'x', message: 'x' } }, failure));
    return route.fulfill(json({ checkout_token: TOKEN, checkout_session_id: 'cs-1', items: [], tickets: [], ...p.answer }));
  });
  await target.route(/\/v1\/public\/checkout\/[^/]+\/recover$/, (route) => {
    p.recovers += 1;
    return route.fulfill(json({ error: { code: 'x', message: 'x' } }, 409));
  });
  await servePage(target, OTHER_DEMO, `session-id="${OTHER_SESSION_ID}"`);
  return p;
}

/** Serves the demo page at `path` with other mount attributes, and a second widget when asked. */
async function servePage(target: Page | BrowserContext, path: string, attributes: string, second = ''): Promise<void> {
  const demo = readFileSync(fileURLToPath(new URL('../demo/checkout-exit.html', import.meta.url)), 'utf8');
  const extra = second ? `<arena-tickets id="widget-second" feed-token="${FEED_TOKEN}" ${second}></arena-tickets>` : '';
  const body = demo.replace(`session-id="${SESSION_ID}"`, attributes).replace('</arena-tickets>', `</arena-tickets>${extra}`);
  await target.route((url) => url.pathname === path, (route) => route.fulfill({ status: 200, contentType: 'text/html', body }));
}

/**
 * The buyer comes back from the bank's own page: the checkout was started in
 * this tab (its token is stored under `scope`), the address carries the token.
 */
async function returnFromBank(page: Page, address: string, scope: string): Promise<void> {
  await page.goto(address.split('?')[0]!);
  await plus(page).first().waitFor({ timeout: 15_000 });
  await page.evaluate(([k, t]) => sessionStorage.setItem(k, t), [`arena_checkout_token:${scope}`, TOKEN] as const);
  await page.goto(address);
}

/** A fake Stripe.js: the Checkout Elements SDK, ready at once; confirm() succeeds. */
function fakeStripe(): void {
  (window as unknown as Record<string, unknown>)['Stripe'] = function () {
    return {
      initCheckoutElementsSdk() {
        const element = (kind: string) => {
          const h: Record<string, (e: unknown) => void> = {};
          return {
            on(ev: string, fn: (e: unknown) => void) {
              h[ev] = fn;
            },
            mount(node: Node | null) {
              node?.appendChild?.(document.createElement('div'));
              setTimeout(() => {
                if (kind === 'payment') {
                  h['ready']?.({});
                  h['change']?.({ complete: true, value: { type: 'card' } });
                } else {
                  h['availablepaymentmethodschange']?.({ availablePaymentMethods: null });
                }
              }, 30);
            },
            destroy() {},
          };
        };
        return {
          on(_ev: string, fn: (e: unknown) => void) {
            setTimeout(() => fn({ canConfirm: true, total: { total: { amount: '€25.00' } } }), 20);
          },
          loadActions: async () => ({
            type: 'success',
            actions: { confirm: async () => ({ type: 'success' }), updateEmail: async () => ({ type: 'success' }) },
          }),
          createPaymentElement: () => element('payment'),
          createExpressCheckoutElement: () => element('express'),
          destroy() {},
        };
      },
    };
  };
}

/** The host page's own listener; a reload starts a new list. */
function recordEvents(): void {
  const w = window as unknown as Record<string, unknown>;
  w['__arenaEvents'] = [];
  for (const name of ['arena:order_paid', 'arena:order_failed', 'arena:order_restored', 'arena:recovery']) {
    document.addEventListener(name, (e) => (w['__arenaEvents'] as unknown[]).push([name, (e as CustomEvent).detail]), true);
  }
}
const events = (page: Page): Promise<[string, Record<string, unknown>][]> =>
  page.evaluate(() => (window as unknown as { __arenaEvents: [string, Record<string, unknown>][] }).__arenaEvents);

const widget = (page: Page) => page.locator('#widget-exit');
const plus = (page: Page) => widget(page).getByRole('button', { name: 'Increase quantity for Standard' });
const record = (page: Page): Promise<string | null> => page.evaluate((k) => sessionStorage.getItem(k), PAID_KEY);

/** Chooses a ticket and pays on the page; the platform answers `answer` from then on. */
async function pressPay(page: Page, p: Platform, answer: Record<string, unknown>): Promise<void> {
  await page.goto(DEMO);
  await plus(page).waitFor({ timeout: 15_000 });
  if ((await widget(page).locator('.mini-cart-btn').count()) === 0) await plus(page).click();
  await widget(page).locator('.mini-cart-btn').click();
  const sheet = widget(page).locator('.sheet');
  await sheet.locator('.cta-btn').click();
  await sheet.locator('input[type="email"]').fill(EMAIL);
  await sheet.locator('button[type="submit"]').click();
  const pay = page.getByTestId('payment-screen').getByTestId('pay-button');
  await expect(pay).toBeEnabled({ timeout: 15_000 });
  p.answer = answer;
  await pay.click();
}

/** The same, up to the confirmation. */
async function buy(page: Page, p: Platform, answer: Record<string, unknown> = paid()): Promise<void> {
  await pressPay(page, p, answer);
  await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
}

/** The picker, with nothing about an order around it. */
async function expectPicker(page: Page): Promise<void> {
  await expect(plus(page)).toBeVisible({ timeout: 15_000 });
  await expect(widget(page).locator('.order-status')).toHaveCount(0);
  await expect(widget(page).locator('.arena-tickets-error')).toHaveCount(0);
}

const without = ({ defaultBrowserType: _ignored, ...rest }: (typeof devices)[string]) => rest;

for (const [label, device] of [
  ['Pixel 5', without(devices['Pixel 5']!)],
  ['desktop', without(devices['Desktop Chrome']!)],
] as const) {
  test.describe(`a paid order and a reload (${label})`, () => {
    test.use(device);

    test.beforeEach(async ({ context }) => {
      await context.addInitScript(fakeStripe);
      await context.addInitScript(recordEvents);
    });

    test('the confirmation comes back, without a second purchase event; "Buy more tickets" opens the picker for good', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p);
      // The buyer has just typed the address: it is shown in full.
      await expect(widget(page).getByTestId('tickets-email')).toHaveText(`Tickets sent to ${EMAIL}`);
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_paid']);
      const saved = await record(page);
      expect(Object.keys(JSON.parse(saved!)).sort()).toEqual(['paid_at', 'sessions', 'token']);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), TOKEN_KEY)).toBeNull();
      expect(await page.evaluate(() => JSON.stringify({ ...localStorage, ...sessionStorage }))).not.toContain('example.com');

      for (let reload = 1; reload <= 2; reload++) {
        await page.reload();
        await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
        await expect(widget(page).getByTestId('order-ref')).toHaveText('4242');
        await expect(widget(page).getByTestId('pdf-link')).toHaveAttribute('href', new RegExp(`${TICKET.pdf_url}$`));
        await expect(widget(page).getByTestId('tickets-email')).toHaveText(`Tickets sent to ${MASKED}`);
        await expect(plus(page)).toHaveCount(0);
        expect(await events(page)).toEqual([['arena:order_restored', { checkoutToken: TOKEN, orderRef: '4242' }]]);
        // The hour still counts from the payment.
        expect(await record(page)).toBe(saved);
      }

      await widget(page).getByTestId('buy-more').click();
      await expectPicker(page);
      await page.reload();
      await expectPicker(page);
      expect(p.starts).toBe(1);
    });

    test('a record older than an hour: the picker, the order is not even read', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p);
      await page.evaluate(([k, t]) => sessionStorage.setItem(k, JSON.stringify({ token: t, paid_at: Date.now() - 3_600_001 })), [PAID_KEY, TOKEN] as const);
      const reads = p.reads;
      await page.reload();
      await expectPicker(page);
      expect(p.reads).toBe(reads);
      expect(await record(page)).toBeNull();
    });

    for (const [what, set] of [
      ['refunded', (p: Platform) => (p.answer = { status: 'refunded', order_number: 4242 })],
      ['cancelled', (p: Platform) => (p.answer = { status: 'cancelled' })],
      ['unknown to the platform (404)', (p: Platform) => (p.httpFailures = [404])],
      ['refused (401)', (p: Platform) => (p.httpFailures = [401])],
    ] as const) {
      test(`${what} after the payment: the picker, not a word about the order`, async ({ page }) => {
        const p = await mockPlatform(page);
        await buy(page, p);
        set(p);
        await page.reload();
        await expectPicker(page);
        expect(await events(page)).toEqual([]);
        expect(p.recovers).toBe(0);
        expect(await record(page)).toBeNull();
      });
    }

    test('parked for a manual check: a calm panel that turns into the confirmation by itself', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p);
      p.answer = { status: 'needs_help', order_number: 4242, late_payment: 'operator_review' };
      await page.reload();
      const panel = widget(page).getByTestId('order-under-review');
      await expect(panel).toBeVisible({ timeout: 15_000 });
      await expect(panel).toContainText('We are checking your order');
      await expect(panel.getByTestId('order-ref')).toHaveText('4242');
      await expect(widget(page).locator('.spinner')).toHaveCount(0);
      await expect(widget(page).locator('.order-status').getByRole('link')).toHaveCount(0);
      await expect(widget(page).locator('.order-status').getByRole('button')).toHaveText(['Buy more tickets']);
      p.answer = paid();
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_restored']);
    });

    test('parked right after "Pay": the panel without a reload, then the confirmation told once', async ({ page }) => {
      const p = await mockPlatform(page);
      await pressPay(page, p, { status: 'needs_help', order_number: 4242 });
      const panel = widget(page).getByTestId('order-under-review');
      await expect(panel).toBeVisible({ timeout: 10_000 });
      await expect(panel.getByTestId('order-ref')).toHaveText('4242');
      await expect(page.getByTestId('payment-screen')).toHaveCount(0);
      await expect(page.getByTestId('pay-button')).toHaveCount(0);
      await expect(widget(page).locator('.order-status').getByRole('button')).toHaveCount(0);
      // Not settled yet: a reload would find the order again.
      expect(await page.evaluate((k) => sessionStorage.getItem(k), TOKEN_KEY)).toBe(TOKEN);
      expect(await events(page)).toEqual([]);
      p.answer = paid();
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_paid']);
      expect(p.starts).toBe(1);
    });

    test('"You may also like" never offers the event of the order, before and after a reload', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p);
      for (const when of ['paid', 'reloaded']) {
        if (when === 'reloaded') await page.reload();
        const related = widget(page).getByTestId('ty-related');
        await expect(related, when).toBeVisible({ timeout: 15_000 });
        await expect(related.locator('li'), when).toHaveCount(1);
        await expect(related, when).toContainText('Another Night');
        // No page address is known: the links share this page.
        const shared = encodeURIComponent(new URL(DEMO, page.url()).href);
        await expect(widget(page).getByTestId('ty-share').getByRole('link').first(), when).toHaveAttribute('href', new RegExp(`u=${shared}$`));
      }
    });

    test('an order in progress that gets parked: the panel without a way to buy again', async ({ page }) => {
      const p = await mockPlatform(page);
      await page.goto(`${DEMO}?checkout_token=${TOKEN}`);
      await expect(widget(page).locator('.status-pending')).toBeVisible({ timeout: 10_000 });
      p.answer = { status: 'needs_help', order_number: 4242 };
      const panel = widget(page).getByTestId('order-under-review');
      await expect(panel).toBeVisible({ timeout: 10_000 });
      await expect(widget(page).locator('.order-status').getByRole('button')).toHaveCount(0);
      expect(await record(page)).toBeNull();
    });

    test('the date was cancelled after the payment: its screen once, then the picker', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p);
      p.answer = { status: 'needs_help', order_number: 4242, late_payment: 'organizer_decides' };
      await page.reload();
      await expect(widget(page).getByTestId('order-date-cancelled')).toBeVisible({ timeout: 15_000 });
      expect(await events(page)).toEqual([]);
      await page.reload();
      await expectPicker(page);
    });

    test('tickets that come later appear by themselves, the purchase is told once', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p, paid({ tickets: [], tickets_email: null }));
      await expect(widget(page).getByTestId('tickets-preparing')).toContainText('You do not need to pay again.');
      await expect(widget(page).getByTestId('tickets-email')).toHaveCount(0);
      p.httpFailures = [500];
      p.answer = paid({ tickets: [TICKET, { ticket_id: 'cancelled-ga' }] });
      await expect(widget(page).getByTestId('pdf-link')).toBeVisible({ timeout: 15_000 });
      await expect(widget(page).getByTestId('tickets-preparing')).toHaveCount(0);
      await expect(widget(page).getByTestId('tickets-email')).toBeVisible();
      // A cancelled ticket with nothing to show takes no empty box.
      await expect(widget(page).locator('.ticket-item')).toHaveCount(1);
      const reads = p.reads;
      await page.waitForTimeout(4_000);
      expect(p.reads).toBe(reads);
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_paid']);
    });

    test('another date in the same tab, and a new tab: the picker', async ({ page, context }) => {
      const p = await mockPlatform(context);
      await buy(page, p);
      const reads = p.reads;
      await page.goto(OTHER_DEMO);
      await expect(widget(page)).toHaveAttribute('session-id', OTHER_SESSION_ID);
      await expectPicker(page);
      const second = await context.newPage();
      await second.goto(DEMO);
      await expectPicker(second);
      expect(p.reads).toBe(reads);
      // The date that was paid is still there in the first tab.
      await page.goto(DEMO);
      await expect(widget(page).getByTestId('order-ref')).toHaveText('4242', { timeout: 15_000 });
    });

    test('the status cannot be read at first: "checking", then the confirmation', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p);
      p.httpFailures = [500, 500];
      await page.reload();
      await expect(widget(page).getByText('Checking your payment')).toBeVisible({ timeout: 15_000 });
      await expect(plus(page)).toHaveCount(0);
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_restored']);
    });

    test('tickets that take longer than two minutes: asked every 15 s, without an end', async ({ page }) => {
      await page.clock.install();
      const p = await mockPlatform(page);
      p.answer = paid({ tickets: [], tickets_email: null });
      await page.goto(`${DEMO}?checkout_token=${TOKEN}`);
      await expect(widget(page).getByTestId('tickets-preparing')).toBeVisible({ timeout: 15_000 });
      // From here on time moves only by hand.
      await page.clock.pauseAt((await page.evaluate(() => Date.now())) + 1_000);
      await page.waitForTimeout(200);
      const nextRead = async (ms: number): Promise<void> => {
        const seen = p.reads;
        await page.clock.runFor(ms);
        await expect.poll(() => p.reads).toBe(seen + 1);
        // The answer reaches the page before the next tick.
        await page.waitForTimeout(40);
      };
      // The first read opened the view; 40 more come every 3 s.
      while (p.reads < 41) await nextRead(3_000);
      for (let i = 0; i < 3; i++) {
        const seen = p.reads;
        await page.clock.runFor(12_000);
        await page.waitForTimeout(100);
        expect(p.reads).toBe(seen);
        await nextRead(3_000);
      }
      p.answer = paid();
      await page.clock.runFor(15_000);
      await expect(widget(page).getByTestId('pdf-link')).toBeVisible();
    });

    test('back from the bank: the purchase is told once, a reload of that address restores it, a refund ends it', async ({ page }) => {
      const p = await mockPlatform(page);
      p.answer = paid();
      await returnFromBank(page, `${DEMO}?a=1&checkout_token=${TOKEN}`, SESSION_ID);
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_paid']);
      await page.reload();
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect(await events(page)).toEqual([['arena:order_restored', { checkoutToken: TOKEN, orderRef: '4242' }]]);
      // Also when the hour is over: the address still names the order.
      await page.evaluate((k) => sessionStorage.setItem(k, sessionStorage.getItem(k)!.replace(/"paid_at":\d+/, '"paid_at":1')), PAID_KEY);
      await page.reload();
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_restored']);

      p.answer = { status: 'refunded', order_number: 4242 };
      for (let reload = 1; reload <= 2; reload++) {
        await page.reload();
        await expectPicker(page);
        expect(await events(page)).toEqual([]);
        expect(new URL(page.url()).search).toBe('?a=1');
      }
      expect(await record(page)).toBeNull();
    });

    test('a new tab with nothing stored: paid on this page, the confirmation survives a reload', async ({ page }) => {
      // The address names a payment: the screen first waits 20 s for the bank's answer.
      test.slow();
      const p = await mockPlatform(page);
      // The platform re-supplies the payment block of an unpaid order.
      await page.route(`**/v1/public/checkout/${TOKEN}?include=payment`, (route) => {
        if (p.answer['status'] !== 'pending') return route.fallback();
        return route.fulfill({
          status: 200,
          contentType: 'application/json',
          body: JSON.stringify({
            checkout_token: TOKEN, checkout_session_id: 'cs-1', items: [], tickets: [], status: 'pending', total: 2500, currency: 'EUR',
            payment: { provider: 'stripe', mode: 'elements', client_secret: 'cs_test_fake_secret', publishable_key: 'pk_test_fake' },
            payment_expires_at: new Date(Date.now() + 20 * 60 * 1000).toISOString(),
          }),
        });
      });
      await page.goto(`${DEMO}?checkout_token=${TOKEN}`);
      const pay = page.getByTestId('payment-screen').getByTestId('pay-button');
      await expect(pay).toBeEnabled({ timeout: 40_000 });
      expect(await page.evaluate((k) => sessionStorage.getItem(k), TOKEN_KEY)).toBeNull();
      expect(await events(page)).toEqual([]);
      p.answer = paid();
      await pay.click();
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_paid']);

      await page.reload();
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect(await events(page)).toEqual([['arena:order_restored', { checkoutToken: TOKEN, orderRef: '4242' }]]);

      await widget(page).getByTestId('buy-more').click();
      await expectPicker(page);
      await page.reload();
      await expectPicker(page);
      expect(p.starts).toBe(0);
    });

    test('back from the bank in a new tab: the shared copy names the owner', async ({ page }) => {
      const p = await mockPlatform(page);
      p.answer = paid();
      await page.addInitScript(
        ([k, v]) => {
          if (!sessionStorage.getItem('__seeded')) {
            sessionStorage.setItem('__seeded', '1');
            localStorage.setItem(k, v);
          }
        },
        [`arena_checkout_token:durable:${FEED_TOKEN}:${SESSION_ID}`, JSON.stringify({ token: TOKEN, saved_at: Date.now() })] as const,
      );
      await page.goto(`${DEMO}?checkout_token=${TOKEN}`);
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect(await record(page)).toContain(TOKEN);
    });

    test('two widgets on the page read the same address: only the owner remembers the order', async ({ page }) => {
      const p = await mockPlatform(page);
      p.answer = paid();
      await servePage(page, '/demo/paid-two.html', `event-id="${EVENT_ID}"`, `session-id="${OTHER_SESSION_ID}"`);
      await returnFromBank(page, `/demo/paid-two.html?checkout_token=${TOKEN}`, EVENT_ID);
      await expect(page.locator('arena-tickets').getByText('Payment successful!')).toHaveCount(2, { timeout: 15_000 });
      const keys = await page.evaluate(() => Object.keys(sessionStorage).filter((k) => k.startsWith('arena_paid_order')));
      expect(keys).toEqual([EVENT_PAID_KEY]);
      // The other date's own page has nothing to show.
      await page.goto(OTHER_DEMO);
      await expectPicker(page);
    });

    test('paid from the link of one date, the return lost it: that link confirms, another date sells', async ({ page }) => {
      const p = await mockPlatform(page);
      p.answer = paid();
      await servePage(page, '/demo/paid-event.html', `event-id="${EVENT_ID}"`);
      await servePage(page, '/demo/paid-s1.html', `event-id="${EVENT_ID}" session-id="${SESSION_ID}"`);
      await servePage(page, '/demo/paid-s2.html', `event-id="${EVENT_ID}" session-id="${OTHER_SESSION_ID}"`);
      await returnFromBank(page, `/demo/paid-event.html?checkout_token=${TOKEN}`, EVENT_ID);
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      await page.goto('/demo/paid-s2.html');
      await expectPicker(page);
      await page.goto('/demo/paid-s1.html');
      await expect(widget(page).getByTestId('order-ref')).toHaveText('4242', { timeout: 15_000 });
      expect((await events(page)).map(([name]) => name)).toEqual(['arena:order_restored']);
    });

    test('the date switched inside the page of another date: the confirmation stays', async ({ page }) => {
      const p = await mockPlatform(page);
      await buy(page, p, paid({ event: { event_id: EVENT_ID, session_id: OTHER_SESSION_ID, name: 'Exit Night' } }));
      await page.reload();
      await expect(widget(page).getByTestId('order-ref')).toHaveText('4242', { timeout: 15_000 });
    });

    test('opened by ?checkout_token: "Buy more tickets" takes only this token out of the address', async ({ page }) => {
      const p = await mockPlatform(page);
      p.answer = paid();
      await returnFromBank(page, `${DEMO}?a=1%202&checkout_token=${TOKEN}&b=x+y#top`, SESSION_ID);
      await expect(widget(page).getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect(await record(page)).toContain(TOKEN);
      await page.evaluate(() => history.replaceState({ host: 1 }, ''));
      await widget(page).getByTestId('buy-more').click();
      await expectPicker(page);
      expect(new URL(page.url()).search + new URL(page.url()).hash).toBe('?a=1%202&b=x+y#top');
      expect(await page.evaluate(() => history.state)).toEqual({ host: 1 });
      await page.reload();
      await expectPicker(page);
    });
  });
}
