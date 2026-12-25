/** The total the sheet shows, sends and replaces after 409 checkout.price_changed (lib/priceChange.ts). */

import { afterEach, describe, expect, it, vi } from 'vitest';
import { render } from 'svelte/server';
import widgetSource from '../ArenaTickets.svelte?raw';
import CartSheet from '../components/CartSheet.svelte';
import { ApiError, postCheckoutStart } from '../api.js';
import { buildGaLine } from './cart.js';
import { ERROR_I18N } from './errorI18n.js';
import { keepPriceFix, priceFixFrom, shownAmounts } from './priceChange.js';
import { formatAmount, type PromoQuote } from './promo.js';
import { createStartAttempts } from './startAttempt.js';

const line = (qty: number, price: number, currency = 'EUR') => buildGaLine('', 't1', 'Standard', qty, price, currency);
const changed = (details: Record<string, unknown>, code = 'checkout.price_changed') =>
  new ApiError('x', { status: 409, code, details });
const quote: PromoQuote = { code: 'A', cartKey: 'K', subtotal: 5000, discount: 500, fee: 225, total: 4725, currency: 'EUR' };

afterEach(() => vi.unstubAllGlobals());

describe('the total the sheet shows', () => {
  it('list prices and the service fee floored to a whole minor unit, as the platform does', () => {
    // 3 x 3.33 = 9.99, 5 % = 49.95 minor units: 49.
    expect(shownAmounts([line(3, 333)], '5.00', null, 'K', null)).toMatchObject({ subtotal: 999, fee: 49, total: 1048 });
    // A currency without cents keeps its own units.
    expect(shownAmounts([line(2, 1500, 'JPY')], null, null, 'K', null)).toMatchObject({ total: 3000, currency: 'JPY' });
  });
  it('a quote of this very cart as it came, and never another cart\'s', () => {
    expect(shownAmounts([line(2, 2500)], '5.00', quote, 'K', null)).toMatchObject({ discount: 500, fee: 225, total: 4725 });
    expect(shownAmounts([line(2, 2500)], '5.00', quote, 'OTHER', null)).toMatchObject({ discount: 0, total: 5250 });
  });
  it('goods in the cart: the combined total', () => {
    const shop = { subtotal: 5000, discount: 500, platform_fee: 225, total: 6725, currency: 'EUR' };
    expect(shownAmounts([line(2, 2500)], '5.00', quote, 'K', shop)).toMatchObject({ total: 6725, fee: 225, discounted: true });
  });
  it('after a price change only the new total', () => {
    expect(shownAmounts([line(2, 2500)], '5.00', quote, 'K', null, { total: 5500, currency: 'EUR' })).toEqual({
      subtotal: 5500, discount: 0, fee: 0, total: 5500, currency: 'EUR', discounted: false,
    });
  });
});

describe('409 checkout.price_changed', () => {
  it('names the platform\'s total for the sheet it refused', () => {
    expect(priceFixFrom(changed({ expected_total: 5250, actual_total: 5500, currency: 'EUR' }), 'P')).toEqual({ key: 'P', total: 5500, currency: 'EUR' });
    expect(priceFixFrom(changed({ actual_total: 0, currency: 'EUR' }), 'P')?.total).toBe(0);
  });
  it('is nothing without a usable total, and for any other error', () => {
    expect(priceFixFrom(changed({ currency: 'EUR' }), 'P')).toBeNull();
    expect(priceFixFrom(changed({ actual_total: 55.5, currency: 'EUR' }), 'P')).toBeNull();
    expect(priceFixFrom(changed({ actual_total: 5500 }), 'P')).toBeNull();
    expect(priceFixFrom(changed({ actual_total: 5500, currency: 'EUR' }, 'checkout.other'), 'P')).toBeNull();
    expect(priceFixFrom(new TypeError('offline'), 'P')).toBeNull();
  });
  it('the next "Pay" carries the new total under a new key, after a lost answer too', async () => {
    const sent: { key: string; total: number }[] = [];
    vi.stubGlobal('fetch', vi.fn(async (_url: string, init: RequestInit) => {
      sent.push({
        key: (init.headers as Record<string, string>)['Idempotency-Key']!,
        total: (JSON.parse(init.body as string) as { expected_total: number }).expected_total,
      });
      return new Response('{}', { status: 500 });
    }));
    const attempts = createStartAttempts();
    for (const expected_total of [5250, 5250, 5500]) {
      await postCheckoutStart('ft', { session_id: 's', holder_email: 'a@b.cz', expected_total }, '', attempts).catch(() => {});
    }
    expect(sent.map((s) => s.total)).toEqual([5250, 5250, 5500]);
    expect(sent[1]!.key).toBe(sent[0]!.key);
    expect(sent[2]!.key).not.toBe(sent[0]!.key);
  });
});

describe('an answer for a cart the buyer has left', () => {
  const fix = (key: string, total: number) => ({ key, total, currency: 'EUR' });
  it('never replaces the current cart\'s total', () => {
    expect(keepPriceFix(fix('now', 5500), fix('old', 2700), 'now')).toEqual(fix('now', 5500));
    expect(keepPriceFix(fix('now', 5500), fix('now', 5700), 'now')).toEqual(fix('now', 5700));
    expect(keepPriceFix(fix('older', 1), fix('old', 2700), 'now')).toEqual(fix('old', 2700));
    expect(keepPriceFix(fix('now', 5500), null, 'now')).toEqual(fix('now', 5500));
  });
});

describe('the sheet after a price change', () => {
  const html = (locale: string, priceFix: { total: number; currency: string } | null, oneStep = true) =>
    render(CartSheet, {
      props: {
        cart: { checkoutToken: null, expiresAt: null, lines: [line(2, 2500)] },
        oneStep, buyerFields: [], serviceFeePercent: '5.00', cartKey: 'K', locale, priceFix,
        onClose: () => {}, onRemoveLine: () => {}, onCheckout: () => {},
      },
    }).body;

  it('shows the new total, the notice and the button with it', () => {
    expect(html('en', null)).toContain(formatAmount(5250, 'EUR'));
    const after = html('en', { total: 5500, currency: 'EUR' });
    expect(after).toContain('The price has changed.');
    expect(after).not.toContain(formatAmount(5250, 'EUR'));
    // Notice, total row and pay button.
    expect(after.split('€55').length - 1).toBe(3);
  });

  it('says it on the cart step of the two-step sheet too, once, under the total', () => {
    const cart = html('en', { total: 5500, currency: 'EUR' }, false);
    expect(cart.split('data-testid="price-changed"').length - 1).toBe(1);
    expect(cart.indexOf('price-changed')).toBeGreaterThan(cart.indexOf('total-value'));
    expect(html('en', null, false)).not.toContain('price-changed');
    expect(html('en', { total: 5500, currency: 'EUR' }).split('data-testid="price-changed"').length - 1).toBe(1);
  });

  it('has the notice in every language, with the amount', () => {
    for (const [lang, w] of Object.entries(ERROR_I18N)) {
      expect(w.price_changed, lang).toContain('{total}');
      expect(html(lang, { total: 5500, currency: 'EUR' }), lang).toContain(w.price_changed.split('{total}')[0]);
    }
  });
});

describe('ArenaTickets.svelte', () => {
  const src = widgetSource.replace(/\r\n/g, '\n');

  it('sends the total at "Pay" and with a prepared order', () => {
    expect(src).toContain('const agreedTotal = expectedTotal;');
    expect(src).toContain('payload.expected_total = agreedTotal;');
    expect(src).toContain('payload.expected_total = expectedTotal;');
  });

  it('a price change starts nothing by itself', () => {
    const branch = src.slice(src.indexOf('} else if (newPrice) {'), src.indexOf('isPromoErrorCode(err.code)) {'));
    expect(branch).toContain('priceFix = keepPriceFix(priceFix, newPrice, priceKey);');
    expect(branch).not.toMatch(/handleCheckout|postCheckout/);
  });
});
