/**
 * Ways out of a checkout that did not end in a payment — mock e2e.
 *
 *  1. A card decline on the on-page payment form (Checkout Elements answers
 *     `{code:'paymentFailed', paymentFailed:{declineCode}}`, no `type`) keeps
 *     the buyer on the form: no hosted-page fallback, a second card can pay.
 *  2. Back from the hosted payment page, or a return through its cancel arrow
 *     (same address as success), shows "not paid yet" with "Continue payment"
 *     and "Cancel and choose seats" instead of an endless spinner; a late
 *     webhook still turns the view into "paid".
 *  3. A closed tab: a new tab resumes the order only while it is pending; a
 *     paid (or old) entry is dropped silently and the picker loads.
 *
 * Every scenario runs on a Pixel 5 and on a desktop viewport. Stripe.js is a
 * fake `window.Stripe` (the loader uses an existing one); all /v1 calls are
 * mocked. Prerequisite: `npm run build`.
 */

import { test, expect, devices, type Page, type BrowserContext } from '@playwright/test';

const FEED_TOKEN = 'exit-feed-token';
const EVENT_ID = 'event-exit-001';
const SESSION_ID = 'exit-session-001';
const TIER_ID = 'tier-exit-standard';
const STORAGE_KEY = `arena_checkout_token:${SESSION_ID}`;
/** The closed-tab copy in localStorage: feed token AND scope. */
const DURABLE_KEY = `arena_checkout_token:durable:${FEED_TOKEN}:${SESSION_ID}`;
/** On the demo server's own port, so localStorage reads below see the widget's origin. */
const HOSTED = `http://localhost:${process.env['WIDGET_E2E_PORT'] ?? '4173'}/fake-hosted-pay`;
const DEMO = '/demo/checkout-exit.html';

function eventSummary(): Record<string, unknown> {
  const start = new Date(Date.now() + 7 * 24 * 3600 * 1000).toISOString();
  const end = new Date(Date.now() + 7 * 24 * 3600 * 1000 + 2 * 3600 * 1000).toISOString();
  return {
    id: EVENT_ID,
    org_id: 'org-exit',
    venue_id: 'venue-exit',
    name: 'Exit Night',
    description: null,
    status: 'published',
    start_at: start,
    end_at: end,
    visibility: 'public',
    image_url: null,
    created_at: start,
    updated_at: start,
  };
}

function eventDetail(): object {
  const summary = eventSummary();
  return {
    event: {
      ...summary,
      sessions: [
        {
          id: SESSION_ID,
          start_at: summary['start_at'],
          end_at: summary['end_at'],
          capacity_total: 50,
          status: 'published',
          admission_mode: 'general_admission',
          buyer_fields: [],
          service_fee_percent: '0.00',
          promo_codes_available: false,
          consent: { required: false },
          tiers: [
            {
              id: TIER_ID,
              name: 'Standard',
              pricing_mode: 'fixed',
              price_amount: 2500,
              currency: 'EUR',
              capacity: 50,
              available: 50,
              is_open: true,
              sort_order: 0,
            },
          ],
        },
      ],
    },
  };
}

interface Platform {
  /** Status the platform reports for each token (default pending). */
  status: Map<string, string>;
  statusCalls: string[];
  hostedCalls: number;
  cancelCalls: string[];
  /** The cancel answers 409 checkout.payment_in_progress. */
  cancelRefused: boolean;
  /** The cancel answers the same 409 because nobody could say whether the order is paid. */
  cancelUnreachable: boolean;
  /** The cancel answers "paid" (the order was paid after all). */
  cancelPaid: boolean;
  /** The cancel never reaches the platform (network error). */
  cancelOffline: boolean;
  /** A status read with ?include=payment re-supplies the embedded payment block. */
  resumePayment: boolean;
  starts: number;
  /** How the next status reads fail: an HTTP status, or 0 for a network error. */
  statusFailures: number[];
  /** What the cart costs now, minor units: another `expected_total` is 409 checkout.price_changed. */
  price: number;
  startBodies: { expected_total?: number; prepare?: boolean }[];
  startKeys: string[];
  /** checkout/start answers only once this is settled. */
  startGate: Promise<void> | null;
  /** What each recover call answers: an HTTP status, or the new token. */
  recoveries: (number | string)[];
}

/**
 * Mocks the platform. `start` decides what checkout/start answers: an
 * embedded payment block (`elements`) or a hosted page redirect (`hosted`).
 */
async function mockPlatform(target: Page | BrowserContext, start: 'elements' | 'hosted', token: string): Promise<Platform> {
  const p: Platform = {
    status: new Map(),
    statusCalls: [],
    hostedCalls: 0,
    cancelCalls: [],
    cancelRefused: false,
    cancelUnreachable: false,
    cancelPaid: false,
    cancelOffline: false,
    resumePayment: false,
    starts: 0,
    statusFailures: [],
    price: 2500,
    startBodies: [],
    startKeys: [],
    startGate: null,
    recoveries: [],
  };
  const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) });
  // Anything not mocked below answers 404 (fire-and-forget calls such as /paying).
  // (Not **/v1/**: the widget bundle itself is served from /dist/v1/.)
  await target.route('**/v1/public/**', (route) => route.fulfill(json({ error: { code: 'not_found', message: 'not found' } }, 404)));
  await target.route(`**/v1/public/feeds/${FEED_TOKEN}/events`, (route) => route.fulfill(json({ events: [eventSummary()] })));
  await target.route(`**/v1/public/feeds/${FEED_TOKEN}/events/${EVENT_ID}`, (route) => route.fulfill(json(eventDetail())));
  await target.route(`**/v1/public/feeds/${FEED_TOKEN}/checkout/start`, async (route) => {
    p.starts += 1;
    const price = p.price;
    const sent = route.request().postDataJSON() as Platform['startBodies'][number];
    p.startBodies.push(sent);
    p.startKeys.push(route.request().headers()['idempotency-key'] ?? '');
    if (p.startGate) await p.startGate;
    if (sent.expected_total !== undefined && sent.expected_total !== price) {
      return route.fulfill(
        json(
          {
            error: {
              code: 'checkout.price_changed',
              message: 'The price of this cart has changed.',
              details: { expected_total: sent.expected_total, actual_total: price, currency: 'EUR' },
            },
          },
          409,
        ),
      );
    }
    const expires = new Date(Date.now() + 30 * 60 * 1000).toISOString();
    if (start === 'elements') {
      return route.fulfill(
        json(
          {
            checkout_session: {},
            checkout_token: token,
            redirect_url: '',
            expires_at: expires,
            payment_expires_at: expires,
            payment: { provider: 'stripe', mode: 'elements', client_secret: 'cs_test_fake_secret', publishable_key: 'pk_test_fake' },
            pricing: { total: 2500, currency: 'EUR' },
          },
          201,
        ),
      );
    }
    return route.fulfill(json({ checkout_session: {}, checkout_token: token, redirect_url: `${HOSTED}?cs=${token}`, expires_at: expires }, 201));
  });
  await target.route(/\/v1\/public\/checkout\/([^/?]+)(\?.*)?$/, (route) => {
    const t = decodeURIComponent(new URL(route.request().url()).pathname.split('/').pop() ?? '');
    p.statusCalls.push(t);
    const failure = p.statusFailures.shift();
    if (failure === 0) return route.abort('internetdisconnected');
    if (failure !== undefined) return route.fulfill(json({ error: { code: 'unavailable', message: 'busy' } }, failure));
    const s = p.status.get(t) ?? 'pending';
    const withPayment = p.resumePayment && s === 'pending' && route.request().url().includes('include=payment');
    return route.fulfill(
      json({
        ...(withPayment
          ? {
              payment: { provider: 'stripe', mode: 'elements', client_secret: 'cs_test_fake_secret', publishable_key: 'pk_test_fake' },
              payment_expires_at: new Date(Date.now() + 20 * 60 * 1000).toISOString(),
              total: 2500,
              currency: 'EUR',
            }
          : {}),
        status: s,
        checkout_token: t,
        checkout_session_id: `cs-${t}`,
        items: [],
        tickets: [],
        expires_at: new Date(Date.now() + 20 * 60 * 1000).toISOString(),
        payment_url: s === 'pending' ? `${HOSTED}?cs=${t}` : null,
        order_number: s === 'paid' || s === 'needs_help' ? 4242 : null,
        ...(s === 'paid' && t === 'ck-held' ? {
          ticket_email_masked: 'b•••@example.com',
          tickets: [{ ticket_id: 'ticket', pdf_url: '/ticket.pdf' }],
        } : {}),
        ...(s === 'needs_help' ? { late_payment: 'organizer_decides' } : {}),
      }),
    );
  });
  await target.route(/\/v1\/public\/checkout\/[^/]+\/recover$/, (route) => {
    const r = p.recoveries.shift() ?? 409;
    return typeof r === 'string'
      ? route.fulfill(json({ checkout_token: r, expires_at: new Date(Date.now() + 20 * 60 * 1000).toISOString() }))
      : route.fulfill(json({ error: { code: 'unavailable', message: 'busy' } }, r));
  });
  await target.route(/\/v1\/public\/checkout\/[^/]+\/hosted$/, (route) => {
    p.hostedCalls += 1;
    return route.fulfill(json({ redirect_url: `${HOSTED}?fallback=1` }));
  });
  await target.route(/\/v1\/public\/checkout\/[^/]+\/cancel$/, (route) => {
    const t = decodeURIComponent(route.request().url().split('/').slice(-2)[0] ?? '');
    p.cancelCalls.push(t);
    if (p.cancelOffline) return route.abort('internetdisconnected');
    if (p.cancelPaid) {
      p.status.set(t, 'paid');
      return route.fulfill(json({ checkout_token: t, status: 'paid', cancelled: false }));
    }
    if (p.cancelUnreachable) {
      return route.fulfill(
        json(
          {
            error: {
              code: 'checkout.payment_in_progress',
              message: 'We are checking the payment for this order.',
              details: { reason: 'provider_unreachable' },
            },
          },
          409,
        ),
      );
    }
    if (p.cancelRefused) {
      // A Stripe hosted page that is still open: the server cannot expire it.
      return route.fulfill(
        json({ error: { code: 'checkout.payment_in_progress', message: 'A payment for this order is in progress.' } }, 409),
      );
    }
    p.status.set(t, 'cancelled');
    return route.fulfill(json({ checkout_token: t, status: 'cancelled', cancelled: true }));
  });
  // The hosted payment page itself.
  await target.route(`${HOSTED}**`, (route) =>
    route.fulfill({ status: 200, contentType: 'text/html', body: '<!doctype html><title>Hosted pay</title><h1>Fake hosted payment page</h1>' }),
  );
  return p;
}

/** A fake Stripe.js: the Checkout Elements SDK, ready at once; confirm() answers from a queue. */
function fakeStripe(): void {
  const w = window as unknown as Record<string, unknown>;
  w['__confirmResults'] = [];
  w['__confirmCalls'] = 0;
  w['Stripe'] = function () {
    return {
      initCheckoutElementsSdk() {
        const element = (kind: string) => {
          const h: Record<string, (e: unknown) => void> = {};
          return {
            on(ev: string, fn: (e: unknown) => void) {
              h[ev] = fn;
            },
            mount(node: Node | null) {
              const div = document.createElement('div');
              div.setAttribute('data-fake-stripe', kind);
              div.textContent = kind === 'payment' ? 'Fake card form' : '';
              node?.appendChild?.(div);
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
            actions: {
              confirm: async () => {
                w['__confirmCalls'] = (w['__confirmCalls'] as number) + 1;
                const q = w['__confirmResults'] as unknown[];
                return q.shift() ?? { type: 'success' };
              },
              updateEmail: async () => ({ type: 'success' }),
            },
          }),
          createPaymentElement: () => element('payment'),
          createExpressCheckoutElement: () => element('express'),
          destroy() {},
        };
      },
    };
  };
}

/** Collects the widget's host-page events. */
function recordEvents(): void {
  const w = window as unknown as Record<string, unknown>;
  w['__arenaEvents'] = [];
  for (const name of ['arena:order_paid', 'arena:order_failed']) {
    document.addEventListener(name, () => (w['__arenaEvents'] as string[]).push(name), true);
  }
}

async function choseOneTicketAndPay(page: Page): Promise<void> {
  await page.goto(DEMO);
  const widget = page.locator('#widget-exit');
  const plus = widget.getByRole('button', { name: 'Increase quantity for Standard' });
  await plus.waitFor({ timeout: 15_000 });
  // GA preselects one ticket; make sure there is at least one either way.
  if ((await widget.locator('.mini-cart-btn').count()) === 0) await plus.click();
  await widget.locator('.mini-cart-btn').click();
  const sheet = widget.locator('.sheet');
  await expect(sheet).toBeVisible();
  await sheet.locator('.cta-btn').click();
  await sheet.locator('input[type="email"]').fill('buyer@example.com');
  await sheet.locator('button[type="submit"]').click();
}

/**
 * The buyer started an embedded payment, then reloaded the page: the payment
 * screen comes back for the stored order, with no cart and no hold in this tab.
 */
async function reopenedPayment(page: Page, token: string): Promise<Platform> {
  await page.addInitScript(fakeStripe);
  const p = await mockPlatform(page, 'elements', token);
  p.resumePayment = true;
  await choseOneTicketAndPay(page);
  await expect(page.getByTestId('payment-screen')).toBeVisible({ timeout: 15_000 });
  await page.reload();
  await expect(page.getByTestId('payment-back')).toBeVisible({ timeout: 15_000 });
  return p;
}

/** What the buyer reads when nobody could say whether the order is paid. */
const CHECKING =
  'Checking your payment… If you have paid, do not pay again: your tickets will come by e-mail. Try again a little later.';

const pixel5 = (() => {
  const { defaultBrowserType: _ignored, ...rest } = devices['Pixel 5'];
  return rest;
})();
const desktop = (() => {
  const { defaultBrowserType: _ignored, ...rest } = devices['Desktop Chrome'];
  return rest;
})();

for (const [label, device] of [
  ['Pixel 5', pixel5],
  ['desktop', desktop],
] as const) {
  test.describe(`checkout exits (${label})`, () => {
    test.use(device);

    test('a card decline keeps the buyer on the form, and another card can pay', async ({ page }) => {
      await page.addInitScript(fakeStripe);
      const p = await mockPlatform(page, 'elements', 'ck-decline');
      await page.addInitScript(() => {
        (window as unknown as { __confirmResults: unknown[] }).__confirmResults.push({
          type: 'error',
          error: { code: 'paymentFailed', message: 'Your card has insufficient funds.', paymentFailed: { declineCode: 'insufficient_funds' } },
        });
      });
      await choseOneTicketAndPay(page);

      const screen = page.getByTestId('payment-screen');
      await expect(screen).toBeVisible({ timeout: 15_000 });
      const pay = screen.getByTestId('pay-button');
      await expect(pay).toBeEnabled();
      await pay.click();

      const decline = screen.getByTestId('payment-decline');
      await expect(decline).toBeVisible();
      await expect(decline).toHaveAttribute('data-group', 'no_funds');
      await expect(decline).toContainText('Not enough funds on the card.');
      expect(p.hostedCalls).toBe(0);
      expect(page.url()).toContain(DEMO);

      // Another card: Stripe accepts, the platform reports paid.
      p.status.set('ck-decline', 'paid');
      await expect(pay).toBeEnabled();
      await pay.click();
      await expect(page.locator('#widget-exit').getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      expect(p.hostedCalls).toBe(0);
      expect(await page.evaluate(() => (window as unknown as { __confirmCalls: number }).__confirmCalls)).toBe(2);
    });

    test('Back from the hosted page shows "not paid yet"; cancel brings the picker back', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-back');
      await choseOneTicketAndPay(page);
      await page.waitForURL(/fake-hosted-pay/);
      await page.goBack();

      const widget = page.locator('#widget-exit');
      const unpaid = widget.getByTestId('order-unpaid');
      // At once, not after the return wait: the address has no checkout_token.
      await expect(unpaid).toBeVisible({ timeout: 5_000 });
      await expect(unpaid).toContainText('Your order is not paid yet');
      await expect(widget.locator('.spinner')).toHaveCount(0);
      await expect(unpaid.getByTestId('continue-payment')).toHaveAttribute('href', `${HOSTED}?cs=ck-back`);
      await expect(unpaid.getByTestId('continue-payment')).toHaveText('Continue payment');

      await unpaid.getByTestId('choose-other-seats').click();
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(p.cancelCalls).toEqual(['ck-back']);
      const stored = await page.evaluate(([s, d]) => [sessionStorage.getItem(s), localStorage.getItem(d)], [STORAGE_KEY, DURABLE_KEY] as const);
      expect(stored).toEqual([null, null]);
    });

    test('a cancel refused with 409 (payment page still open) stays on "not paid yet" and says why', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-busy');
      p.cancelRefused = true;
      await choseOneTicketAndPay(page);
      await page.waitForURL(/fake-hosted-pay/);
      await page.goBack();

      const widget = page.locator('#widget-exit');
      const unpaid = widget.getByTestId('order-unpaid');
      await expect(unpaid).toBeVisible({ timeout: 5_000 });
      await unpaid.getByTestId('choose-other-seats').click();
      await expect(unpaid.getByRole('alert')).toHaveText(
        'The payment page of this order is still open. Finish the payment there, or wait until it closes and try again.',
      );
      // Still the way on and the way out; no spinner, no picker; the token is kept.
      await expect(unpaid.getByTestId('continue-payment')).toBeVisible();
      await expect(unpaid.getByTestId('choose-other-seats')).toBeEnabled();
      await expect(widget.locator('.spinner')).toHaveCount(0);
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      expect(p.cancelCalls).toEqual(['ck-busy']);
      const kept = await page.evaluate(([s, d]) => [sessionStorage.getItem(s), localStorage.getItem(d)], [STORAGE_KEY, DURABLE_KEY] as const);
      expect(kept[0]).toBe('ck-busy');
      expect(kept[1]).toContain('ck-busy');

      // Once the payment page has closed, the same button lets the buyer out.
      p.cancelRefused = false;
      await unpaid.getByTestId('choose-other-seats').click();
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(p.cancelCalls).toEqual(['ck-busy', 'ck-busy']);
    });

    test('a cancel nobody could answer keeps the order: "checking", no new order, the button works later', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-silent');
      p.cancelUnreachable = true;
      await choseOneTicketAndPay(page);
      await page.waitForURL(/fake-hosted-pay/);
      await page.goBack();

      const widget = page.locator('#widget-exit');
      const unpaid = widget.getByTestId('order-unpaid');
      await expect(unpaid).toBeVisible({ timeout: 5_000 });
      const leave = unpaid.getByTestId('choose-other-seats');
      for (let press = 1; press <= 2; press++) {
        await leave.click();
        await expect.poll(() => p.cancelCalls.length).toBe(press);
        await expect(unpaid.getByRole('alert')).toHaveText(CHECKING);
        await expect(leave).toBeEnabled();
      }
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      expect(p.starts).toBe(1);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-silent');

      // The provider answers again: nobody paid.
      p.cancelUnreachable = false;
      await leave.click();
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
    });

    test('Back from a reopened payment nobody could answer about keeps the order: "checking"', async ({ page }) => {
      const p = await reopenedPayment(page, 'ck-pay-silent');
      p.cancelUnreachable = true;
      await page.getByTestId('payment-back').click();
      await expect(page.getByTestId('payment-back-error')).toHaveText(CHECKING);
      await expect(page.getByTestId('payment-screen')).toBeVisible();
      await expect(page.locator('#widget-exit').getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-pay-silent');
    });

    test('Back from a reopened payment (no hold): the picker only after "cancelled"; another tab\'s order stays stored', async ({ page }) => {
      const p = await reopenedPayment(page, 'ck-pay-back');
      // Another tab of the page has stored its own order since.
      const otherTab = JSON.stringify({ token: 'ck-other-tab', saved_at: Date.now() });
      await page.evaluate(([k, v]) => localStorage.setItem(k, v), [DURABLE_KEY, otherTab] as const);

      await page.getByTestId('payment-back').click();
      const widget = page.locator('#widget-exit');
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(p.cancelCalls).toEqual(['ck-pay-back']);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBeNull();
      expect(await page.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toBe(otherTab);
    });

    test('Back from a reopened payment clears the shared copy when it is this order\'s', async ({ page }) => {
      await reopenedPayment(page, 'ck-pay-own');
      expect(await page.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toContain('ck-pay-own');
      await page.getByTestId('payment-back').click();
      await expect(page.locator('#widget-exit').getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(await page.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toBeNull();
    });

    test('Back from a reopened payment answered "paid" shows the status, never the picker', async ({ page }) => {
      const p = await reopenedPayment(page, 'ck-pay-paid');
      p.cancelPaid = true;
      await page.getByTestId('payment-back').click();
      const widget = page.locator('#widget-exit');
      await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 15_000 });
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      expect(p.cancelCalls).toEqual(['ck-pay-paid']);
    });

    test('Back from a reopened payment refused with 409 keeps the order and says why', async ({ page }) => {
      const p = await reopenedPayment(page, 'ck-pay-busy');
      p.cancelRefused = true;
      await page.getByTestId('payment-back').click();
      await expect(page.getByTestId('payment-back-error')).toHaveText(
        'The payment page of this order is still open. Finish the payment there, or wait until it closes and try again.',
      );
      await expect(page.getByTestId('payment-screen')).toBeVisible();
      await expect(page.locator('#widget-exit').getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      expect(p.cancelCalls).toEqual(['ck-pay-busy']);
      const kept = await page.evaluate(([s, d]) => [sessionStorage.getItem(s), localStorage.getItem(d)], [STORAGE_KEY, DURABLE_KEY] as const);
      expect(kept[0]).toBe('ck-pay-busy');
      expect(kept[1]).toContain('ck-pay-busy');
    });

    test('Back from a reopened payment on a network error keeps the order and says so', async ({ page }) => {
      const p = await reopenedPayment(page, 'ck-pay-offline');
      p.cancelOffline = true;
      await page.getByTestId('payment-back').click();
      await expect(page.getByTestId('payment-back-error')).toHaveText('Something went wrong. Please try again.');
      await expect(page.getByTestId('payment-screen')).toBeVisible();
      await expect(page.locator('#widget-exit').getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      expect(p.cancelCalls).toEqual(['ck-pay-offline']);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-pay-offline');

      // The platform is reachable again: the same Back now lets the buyer out.
      p.cancelOffline = false;
      await page.getByTestId('payment-back').click();
      await expect(page.locator('#widget-exit').getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
    });

    test('a return through the cancel arrow turns into "not paid yet", and a late payment still shows paid', async ({ page }) => {
      await page.addInitScript(recordEvents);
      const p = await mockPlatform(page, 'hosted', 'ck-return');
      await page.goto(`${DEMO}?checkout_token=ck-return`);
      const widget = page.locator('#widget-exit');
      // First the wait for the webhook…
      await expect(widget.locator('.status-pending')).toBeVisible({ timeout: 10_000 });
      await expect(widget.getByTestId('order-unpaid')).toHaveCount(0);
      // …then, still pending after about 8 s, the way on and the way out.
      const unpaid = widget.getByTestId('order-unpaid');
      await expect(unpaid).toBeVisible({ timeout: 12_000 });
      await expect(unpaid.getByTestId('choose-other-seats')).toBeVisible();

      // The webhook arrives late: the polling turns the view into "paid".
      p.status.set('ck-return', 'paid');
      await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
      expect(p.cancelCalls).toEqual([]);
      // Announced once, whatever reads the status afterwards.
      await page.waitForTimeout(4_000);
      const events = await page.evaluate(() => (window as unknown as { __arenaEvents: string[] }).__arenaEvents);
      expect(events.filter((e) => e === 'arena:order_paid')).toHaveLength(1);
    });

    test('a return from the bank whose status cannot be read: "checking", then paid by itself', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-lost');
      p.status.set('ck-lost', 'paid');
      p.statusFailures = [0, 503, 429];
      await page.goto(`${DEMO}?checkout_token=ck-lost`);
      const widget = page.locator('#widget-exit');
      await expect(widget.getByText('Checking your payment')).toBeVisible({ timeout: 15_000 });
      await expect(widget.getByText('Checking your payment')).toContainText('your tickets will come by e-mail');
      // No way to a second purchase, and no word of a failure.
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toHaveCount(0);
      await expect(widget.locator('.arena-tickets-error')).toHaveCount(0);
      await expect(widget.getByTestId('check-again')).toBeVisible({ timeout: 10_000 });
      await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
      expect(p.statusCalls).toEqual(['ck-lost', 'ck-lost', 'ck-lost', 'ck-lost']);
      expect(p.starts).toBe(0);
    });

    test('paid after the date was cancelled: a final screen, nothing to pay or retry, no more reads', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-gone');
      await page.addInitScript(recordEvents);
      await page.goto(`${DEMO}?checkout_token=ck-gone`);
      const widget = page.locator('#widget-exit');
      await expect.poll(() => p.statusCalls.length).toBeGreaterThan(0);
      p.status.set('ck-gone', 'needs_help');
      const final = widget.getByTestId('order-date-cancelled');
      await expect(final).toBeVisible({ timeout: 20_000 });
      await expect(final).toContainText('Payment received, but the date was cancelled');
      await expect(final).toContainText('The organizer will contact you');
      await expect(final.getByTestId('order-ref')).toHaveText('4242');
      await expect(final).not.toContainText(/refund/i);
      await expect(widget.locator('.order-status').locator('button, a')).toHaveCount(0);
      const reads = p.statusCalls.length;
      await page.waitForTimeout(8_000);
      expect(p.statusCalls.length).toBe(reads);
      expect(await page.evaluate(() => (window as unknown as Record<string, unknown>)['__arenaEvents'])).toEqual([]);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBeNull();
    });

    test('"Check again" asks at once', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-again');
      p.status.set('ck-again', 'paid');
      // The fourth read would come 4 s after the third failure, the fifth 8 s later.
      p.statusFailures = [503, 503, 503, 503];
      await page.goto(`${DEMO}?checkout_token=ck-again`);
      const widget = page.locator('#widget-exit');
      await expect.poll(() => p.statusCalls.length, { timeout: 15_000 }).toBe(4);
      await widget.getByTestId('check-again').click();
      await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 3000 });
      expect(p.statusCalls).toHaveLength(5);
    });

    test('an expired token whose recovery gets no answer is asked again, not forgotten', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-401');
      p.statusFailures = [401, 401];
      p.recoveries = [503, 'ck-401-new'];
      p.status.set('ck-401-new', 'paid');
      await page.goto(`${DEMO}?checkout_token=ck-401`);
      const widget = page.locator('#widget-exit');
      await expect(widget.getByText('Checking your payment')).toBeVisible({ timeout: 15_000 });
      await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
      expect(p.statusCalls).toEqual(['ck-401', 'ck-401', 'ck-401-new']);
    });

    test('paid on the page, reloaded, the status stays unread: no way to pay a second time', async ({ page }) => {
      await page.addInitScript(fakeStripe);
      await page.clock.install();
      const p = await mockPlatform(page, 'elements', 'ck-stuck');
      await choseOneTicketAndPay(page);
      const pay = page.getByTestId('payment-screen').getByTestId('pay-button');
      await expect(pay).toBeEnabled({ timeout: 15_000 });
      // Stripe takes the money; from here on the platform answers nothing but 500.
      p.statusFailures = Array<number>(200).fill(500);
      await pay.click();
      await expect.poll(() => page.evaluate(() => (window as unknown as { __confirmCalls: number }).__confirmCalls)).toBe(1);
      await page.reload();

      const widget = page.locator('#widget-exit');
      await expect(widget.getByText('do not pay again')).toBeVisible({ timeout: 15_000 });
      for (let i = 0; i < 12; i++) {
        const seen = p.statusCalls.length;
        await page.clock.runFor(15_000);
        await expect.poll(() => p.statusCalls.length).toBeGreaterThan(seen);
        await page.waitForTimeout(100);
      }
      // Three minutes later: the warning, "Check again", and nothing else to press.
      await expect(widget.getByText('do not pay again')).toBeVisible();
      await expect(widget.getByRole('button')).toHaveCount(1);
      await expect(widget.getByRole('button')).toHaveText('Check again');
      await expect(widget.getByRole('link')).toHaveCount(0);
      expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-stuck');
      expect(p.starts).toBe(1);
      expect(p.cancelCalls).toEqual([]);
      // The platform is back: the order the buyer paid.
      p.statusFailures = [];
      p.status.set('ck-stuck', 'paid');
      await widget.getByRole('button').click();
      await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
    });

    for (const [cancel, outcome] of [
      ['cancelled', 'then the new order starts'],
      ['expired', 'it had expired: the new order starts'],
      ['offline', 'no answer: the new order starts all the same'],
      ['refused', 'its page is still open: the new order starts all the same'],
      ['unreachable', 'nobody could say whether it is paid: no new order until somebody can'],
      ['paid', 'it is paid: its status, no new order'],
    ] as const) {
      test(`an order found at another total is cancelled before another buyer's order (${outcome})`, async ({ page }) => {
        const p = await mockPlatform(page, 'hosted', 'ck-new');
        const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) });
        const log: string[] = [];
        page.on('request', (r) => {
          if (/\/checkout\/(start|[^/]+\/cancel)$/.test(r.url())) log.push(r.url().endsWith('start') ? 'start' : 'cancel');
        });
        // The mailing tick earns a reward the platform cannot price at first.
        await page.route(`**/v1/public/feeds/${FEED_TOKEN}/events/${EVENT_ID}`, (route) => {
          const detail = eventDetail() as { event: { sessions: Record<string, unknown>[] } };
          detail.event.sessions[0]!['marketing_optin'] = { enabled: true, org_name: 'Org', discount: { type: 'percent', value: 10 } };
          return route.fulfill(json(detail));
        });
        let quotes = 0;
        await page.route('**/checkout/quote', (route) => {
          quotes += 1;
          return quotes === 1
            ? route.fulfill(json({ error: { code: 'unavailable', message: 'busy' } }, 503))
            : route.fulfill(
                json({ pricing: { subtotal: 2500, discount: 250, platform_fee: 0, total: 2250, currency: 'EUR' }, marketing_discount_applied: true }),
              );
        });
        // The first answer is lost; the repeated start finds that order, at 23.00.
        const keys: string[] = [];
        await page.route('**/checkout/start', (route) => {
          const key = route.request().headers()['idempotency-key'] ?? '';
          keys.push(key);
          if (keys.length === 1) return route.abort('internetdisconnected');
          if (key !== keys[0]) return route.fallback();
          return route.fulfill(
            json({ checkout_session: {}, checkout_token: 'ck-held', redirect_url: `${HOSTED}?cs=ck-held`, expires_at: new Date(Date.now() + 1_800_000).toISOString(), pricing: { total: 2300, currency: 'EUR' } }, 201),
          );
        });
        p.price = 2250;
        p.cancelOffline = cancel === 'offline';
        p.cancelPaid = cancel === 'paid';
        p.cancelRefused = cancel === 'refused';
        p.cancelUnreachable = cancel === 'unreachable';
        if (cancel === 'expired') {
          await page.route('**/checkout/ck-held/cancel', (route) =>
            route.fulfill(json({ checkout_token: 'ck-held', status: 'expired', cancelled: false })),
          );
        }

        await page.goto(DEMO);
        const widget = page.locator('#widget-exit');
        const sheet = widget.locator('.sheet');
        const plus = widget.getByRole('button', { name: 'Increase quantity for Standard' });
        await plus.waitFor({ timeout: 15_000 });
        if ((await widget.locator('.mini-cart-btn').count()) === 0) await plus.click();
        await widget.locator('.mini-cart-btn').click();
        await sheet.locator('.cta-btn').click();
        await sheet.locator('input[type="email"]').fill('buyer@example.com');
        const tick = sheet.getByTestId('marketing-optin-box');
        await tick.check();
        await expect.poll(() => quotes).toBe(1);
        const pay = sheet.locator('button[type="submit"]');
        await pay.click();
        await expect.poll(() => keys.length).toBe(1);
        await expect(pay).toBeEnabled();
        // Priced now: 22.50 on the button.
        await tick.uncheck();
        await tick.check();
        await expect(pay).toContainText('€22.50');
        await pay.click();
        await expect(sheet.getByTestId('price-changed')).toContainText('€23.00');
        expect(keys[1]).toBe(keys[0]);
        expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-held');

        p.price = 2300;
        await sheet.locator('input[type="email"]').fill('other@example.com');
        await pay.click();
        if (cancel === 'unreachable') {
          await expect(sheet.getByText(CHECKING)).toBeVisible();
          await expect(pay).toBeEnabled();
          expect(log).toEqual(['start', 'start', 'cancel']);
          expect(await page.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-held');
          // The same press later: nobody paid the first order, the new one starts.
          p.cancelUnreachable = false;
          await pay.click();
          await page.waitForURL(/fake-hosted-pay\?cs=ck-new/);
          expect(log).toEqual(['start', 'start', 'cancel', 'cancel', 'start']);
        } else if (cancel === 'paid') {
          await expect(widget.getByText('Payment successful!')).toBeVisible({ timeout: 10_000 });
          // The replay reported a price change, so no successful start supplied a full address.
          await expect(widget.getByTestId('tickets-sent')).toContainText('b•••@example.com');
          await expect(widget.getByTestId('tickets-sent')).not.toContainText('other@example.com');
          expect(log).toEqual(['start', 'start', 'cancel']);
        } else {
          await page.waitForURL(/fake-hosted-pay\?cs=ck-new/);
          expect(log).toEqual(['start', 'start', 'cancel', 'start']);
          expect(keys[2]).not.toBe(keys[0]);
        }
        expect(new URL(page.url()).search).not.toContain('ck-held');
      });
    }

    for (const prepared of [false, true]) {
      test(`a price refusal for a cart the buyer has changed leaves the new cart's total alone${prepared ? ' (prepared order)' : ''}`, async ({ page }) => {
        await page.addInitScript(fakeStripe);
        const p = await mockPlatform(page, 'elements', 'ck-left');
        p.price = 2700;
        let answer = (): void => {};
        p.startGate = new Promise((r) => (answer = r));
        const widget = page.locator('#widget-exit');
        const sheet = widget.locator('.sheet');
        const plus = widget.getByRole('button', { name: 'Increase quantity for Standard' });
        if (prepared) {
          await page.goto(DEMO);
          await page.evaluate(() => document.querySelector('arena-tickets')?.setAttribute('preload-payment', 'checkout'));
          await plus.waitFor({ timeout: 15_000 });
          if ((await widget.locator('.mini-cart-btn').count()) === 0) await plus.click();
          await widget.locator('.mini-cart-btn').click();
        } else {
          await choseOneTicketAndPay(page);
          await sheet.locator('.back-btn').click();
        }
        await expect.poll(() => p.starts).toBe(1);
        await sheet.locator('.back-btn').click();
        await plus.click();
        await expect(widget.locator('.mini-cart-btn')).toContainText('€50.00');
        p.price = 5000;
        answer();
        await page.waitForTimeout(500);
        await expect(widget.locator('.mini-cart-btn')).toContainText('€50.00');
        await widget.locator('.mini-cart-btn').click();
        await expect(sheet.locator('.total-value')).toContainText('€50.00');
        await expect(sheet.getByTestId('price-changed')).toHaveCount(0);
      });
    }

    for (const prepared of [false, true]) {
      test(`a changed price is shown first and paid only by the next "Pay"${prepared ? ' (prepared order)' : ''}`, async ({ page }) => {
        await page.addInitScript(fakeStripe);
        if (prepared) {
          await page.addInitScript(() => {
            document.addEventListener('DOMContentLoaded', () =>
              document.querySelector('arena-tickets')?.setAttribute('preload-payment', 'checkout'),
            );
          });
        }
        const p = await mockPlatform(page, 'elements', 'ck-price');
        p.price = 2700;
        await choseOneTicketAndPay(page);
        const sheet = page.locator('#widget-exit').locator('.sheet');
        if (!prepared) {
          await expect(sheet.getByTestId('price-changed')).toContainText('€27.00');
          await expect(sheet.locator('button[type="submit"]')).toContainText('€27.00');
          await expect(page.getByTestId('payment-screen')).toHaveCount(0);
          await page.waitForTimeout(500);
          expect(p.startBodies.map((b) => b.expected_total)).toEqual([2500]);
          await sheet.locator('button[type="submit"]').click();
        } else {
          // The refusal of the prepared start came before "Pay": the button already named the new total.
          expect(p.startBodies[0]).toMatchObject({ prepare: true, expected_total: 2500 });
        }
        await expect(page.getByTestId('payment-screen')).toBeVisible({ timeout: 15_000 });
        expect(p.startBodies.map((b) => b.expected_total)).toEqual([2500, 2700]);
        expect(p.startKeys[1]).not.toBe(p.startKeys[0]);
      });
    }

    test('a closed tab: a new tab resumes a pending order', async ({ context }) => {
      await mockPlatform(context, 'hosted', 'ck-tab');
      const first = await context.newPage();
      await choseOneTicketAndPay(first);
      await first.waitForURL(/fake-hosted-pay/);
      const durableBefore = await first.evaluate((k) => localStorage.getItem(k), DURABLE_KEY);
      expect(durableBefore).toContain('ck-tab');
      await first.close();

      const second = await context.newPage();
      await second.goto(DEMO);
      const unpaid = second.locator('#widget-exit').getByTestId('order-unpaid');
      await expect(unpaid).toBeVisible({ timeout: 10_000 });
      await expect(unpaid.getByTestId('continue-payment')).toHaveAttribute('href', `${HOSTED}?cs=ck-tab`);
      // The new tab keeps its own copy now; the durable one keeps its first saved_at.
      expect(await second.evaluate((k) => sessionStorage.getItem(k), STORAGE_KEY)).toBe('ck-tab');
      expect(await second.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toBe(durableBefore);
    });

    test('a closed tab whose status cannot be read is kept for later, the picker loads', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-flaky');
      await page.route(/\/v1\/public\/checkout\/ck-flaky(\?.*)?$/, (route) => {
        p.statusCalls.push('ck-flaky');
        return route.fulfill({ status: 503, contentType: 'application/json', body: '{"error":{"code":"unavailable","message":"x"}}' });
      });
      const entry = JSON.stringify({ token: 'ck-flaky', saved_at: Date.now() });
      await page.addInitScript(
        ([k, v]) => {
          if (!sessionStorage.getItem('__seeded')) {
            sessionStorage.setItem('__seeded', '1');
            localStorage.setItem(k, v);
          }
        },
        [DURABLE_KEY, entry] as const,
      );
      await page.goto(DEMO);
      const widget = page.locator('#widget-exit');
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(p.statusCalls).toEqual(['ck-flaky']);
      await expect(widget.getByTestId('order-unpaid')).toHaveCount(0);
      expect(await page.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toBe(entry);
    });

    test('a closed tab whose order is no longer pending: dropped silently, the picker loads', async ({ page }) => {
      await page.addInitScript(recordEvents);
      const p = await mockPlatform(page, 'hosted', 'ck-done');
      p.status.set('ck-done', 'paid');
      await page.addInitScript(
        ([k, v]) => {
          if (!sessionStorage.getItem('__seeded')) {
            sessionStorage.setItem('__seeded', '1');
            localStorage.setItem(k, v);
          }
        },
        [DURABLE_KEY, JSON.stringify({ token: 'ck-done', saved_at: Date.now() })] as const,
      );
      await page.goto(DEMO);
      const widget = page.locator('#widget-exit');
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(p.statusCalls).toEqual(['ck-done']);
      await expect(widget.getByText('Payment successful!')).toHaveCount(0);
      await expect(widget.getByTestId('order-unpaid')).toHaveCount(0);
      expect(await page.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toBeNull();
      expect(await page.evaluate(() => (window as unknown as { __arenaEvents: string[] }).__arenaEvents)).toEqual([]);
    });

    test('a closed tab older than the time limit is not resumed', async ({ page }) => {
      const p = await mockPlatform(page, 'hosted', 'ck-old');
      await page.addInitScript(
        ([k, v]) => {
          if (!sessionStorage.getItem('__seeded')) {
            sessionStorage.setItem('__seeded', '1');
            localStorage.setItem(k, v);
          }
        },
        [DURABLE_KEY, JSON.stringify({ token: 'ck-old', saved_at: Date.now() - 2 * 3600 * 1000 })] as const,
      );
      await page.goto(DEMO);
      const widget = page.locator('#widget-exit');
      await expect(widget.getByRole('button', { name: 'Increase quantity for Standard' })).toBeVisible({ timeout: 15_000 });
      expect(p.statusCalls).toEqual([]);
      expect(await page.evaluate((k) => localStorage.getItem(k), DURABLE_KEY)).toBeNull();
    });
  });
}
